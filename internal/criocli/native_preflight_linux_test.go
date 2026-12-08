package criocli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.podman.io/image/v5/signature"
	"go.podman.io/image/v5/types"
	"go.podman.io/storage/pkg/configfile"
	"golang.org/x/sys/unix"

	"github.com/cri-o/cri-o/pkg/config"
)

func TestPreflightPolicyMissingAndRestrictiveLegacyConfigs(t *testing.T) {
	t.Setenv("CONTAINERS_POLICY_JSON", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	legacy := &types.SystemContext{RootForImplicitAbsolutePaths: t.TempDir()}
	target := &config.Config{ImageConfig: config.ImageConfig{
		SignaturePolicyPath: filepath.Join(t.TempDir(), "native.json"),
		SignaturePolicyDir:  t.TempDir(),
	}}

	if err := os.WriteFile(
		target.SignaturePolicyPath,
		[]byte(`{"default":[{"type":"insecureAcceptAnything"}]}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	if err := comparePreflightPolicies(legacy, "", target, true); err != nil {
		t.Fatalf("no installed legacy policy should permit fresh configuration: %v", err)
	}

	if err := comparePreflightPolicies(legacy, "", target, false); !errors.Is(
		err, configfile.ErrConfigFileNotFound,
	) {
		t.Fatalf(
			"expected a missing legacy policy to be rejected when a legacy store exists, got %v",
			err,
		)
	}

	legacy.SignaturePolicyPath = filepath.Join(t.TempDir(), "legacy.json")
	if err := comparePreflightPolicies(legacy, "", target, true); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected the explicitly configured missing policy to be rejected, got %v", err)
	}

	if err := os.WriteFile(
		legacy.SignaturePolicyPath,
		[]byte(`{"default":[{"type":"reject"}]}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	if err := comparePreflightPolicies(
		legacy,
		"",
		target,
		true,
	); err == nil ||
		!strings.Contains(err.Error(), "policies differ") {
		t.Fatalf("expected weaker native default policy to be rejected, got %v", err)
	}
}

func TestPreflightChecksNamespacesAddedOnNative(t *testing.T) {
	t.Parallel()

	legacy, target := t.TempDir(), t.TempDir()

	reject := []byte(`{"default":[{"type":"reject"}]}`)

	policy, err := signature.NewPolicyFromBytes(reject)
	if err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(target, "workload.json")
	if err := os.WriteFile(
		file,
		[]byte(`{"default":[{"type":"insecureAcceptAnything"}]}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	if err := compareNamespacePolicies(
		legacy,
		target,
		policy,
	); err == nil ||
		!strings.Contains(err.Error(), "workload.json") {
		t.Fatalf("expected a namespace policy mismatch, got %v", err)
	}

	if err := os.WriteFile(file, reject, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := compareNamespacePolicies(legacy, target, policy); err != nil {
		t.Fatalf("explicit namespace policy matches the inherited policy: %v", err)
	}
}

func TestPreflightChecksRegistryScopesAddedOnNative(t *testing.T) {
	t.Parallel()

	const (
		common   = "[[registry]]\nprefix = \"*.example.test\"\nblocked = true\n"
		override = "[[registry]]\nlocation = \"override.example.test\"\n"
	)

	legacy := &types.SystemContext{
		SystemRegistriesConfPath:    filepath.Join(t.TempDir(), "registries.conf"),
		SystemRegistriesConfDirPath: t.TempDir(),
		UserShortNameAliasConfPath:  filepath.Join(t.TempDir(), "short-name-aliases.conf"),
	}
	target := &config.Config{ImageConfig: config.ImageConfig{
		RegistriesConf:    filepath.Join(t.TempDir(), "registries.conf"),
		RegistriesConfDir: t.TempDir(),
	}}

	if err := os.WriteFile(legacy.SystemRegistriesConfPath, []byte(common), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(target.RegistriesConf, []byte(common+override), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := comparePreflightRegistries(
		legacy,
		target,
	); err == nil ||
		!strings.Contains(err.Error(), "override.example.test") {
		t.Fatalf("expected a registry scope mismatch, got %v", err)
	}

	if err := os.WriteFile(target.RegistriesConf, []byte(common), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := comparePreflightRegistries(legacy, target); err != nil {
		t.Fatalf("identical registry scopes should pass preflight: %v", err)
	}

	target.SystemContext = &types.SystemContext{
		SystemRegistriesConfPath: filepath.Join(t.TempDir(), "effective-registries.conf"),
	}
	if err := os.WriteFile(
		target.SystemContext.SystemRegistriesConfPath,
		[]byte(common+override),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	if err := comparePreflightRegistries(
		legacy,
		target,
	); err == nil ||
		!strings.Contains(err.Error(), "override.example.test") {
		t.Fatalf("expected the effective native registry configuration to be checked, got %v", err)
	}
}

func TestPreflightRejectsWildcardHiddenByExactProbeHosts(t *testing.T) {
	t.Parallel()

	const (
		exact    = "[[registry]]\nlocation = \"crio-preflight.example.test\"\n[[registry]]\nlocation = \"crio-preflight-0.example.test\"\n"
		wildcard = "[[registry]]\nprefix = \"*.example.test\"\nblocked = true\n"
	)

	legacy := &types.SystemContext{
		SystemRegistriesConfPath:    filepath.Join(t.TempDir(), "registries.conf"),
		SystemRegistriesConfDirPath: t.TempDir(),
		UserShortNameAliasConfPath:  filepath.Join(t.TempDir(), "aliases.conf"),
	}
	target := &config.Config{ImageConfig: config.ImageConfig{
		RegistriesConf:    filepath.Join(t.TempDir(), "registries.conf"),
		RegistriesConfDir: t.TempDir(),
	}}
	writePreflightConfig(t, legacy.SystemRegistriesConfPath, exact)
	writePreflightConfig(t, target.RegistriesConf, exact+wildcard)

	if err := comparePreflightRegistries(
		legacy,
		target,
	); err == nil ||
		!strings.Contains(err.Error(), "*.example.test") {
		t.Fatalf("expected wildcard mismatch, got %v", err)
	}
}

func TestPreflightRejectsFIFOInNamespacePolicyDirectory(t *testing.T) {
	t.Parallel()

	source, target := t.TempDir(), t.TempDir()
	if err := unix.Mkfifo(filepath.Join(target, "example.json"), 0o600); err != nil {
		t.Fatal(err)
	}

	fallback, err := signature.NewPolicyFromBytes([]byte(`{"default":[{"type":"reject"}]}`))
	if err != nil {
		t.Fatal(err)
	}

	if err := compareNamespacePolicies(
		source,
		target,
		fallback,
	); err == nil ||
		!strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected FIFO to be rejected, got %v", err)
	}
}

func TestPreflightMatchesLegacyRegistryReferenceScope(t *testing.T) {
	t.Parallel()

	legacy := &types.SystemContext{
		SystemRegistriesConfPath:    filepath.Join(t.TempDir(), "registries.conf"),
		SystemRegistriesConfDirPath: t.TempDir(),
		UserShortNameAliasConfPath:  filepath.Join(t.TempDir(), "short-name-aliases.conf"),
	}
	target := &config.Config{ImageConfig: config.ImageConfig{
		RegistriesConf:    filepath.Join(t.TempDir(), "registries.conf"),
		RegistriesConfDir: t.TempDir(),
	}}

	if err := os.WriteFile(legacy.SystemRegistriesConfPath, []byte(`
		[[registry]]
		prefix = "source.test/team/image:release"
		location = "source.test/team/image:release"
		blocked = true
	`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(target.RegistriesConf, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := comparePreflightRegistries(legacy, target); err != nil {
		t.Fatalf("legacy pulls ignore registry rules scoped to a tag: %v", err)
	}
}

func TestPreflightPreservesExplicitShortNameSearch(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name        string
		legacy      string
		target      string
		errorSubstr string
	}{
		{name: "both unset"},
		{
			name:   "explicitly disabled on both",
			legacy: "unqualified-search-registries = []",
			target: "unqualified-search-registries = []",
		},
		{
			name:        "native must retain explicitly disabled search",
			legacy:      "unqualified-search-registries = []",
			errorSubstr: "legacy configuration disables unqualified image search",
		},
		{
			name:   "Docker Hub remains the default",
			legacy: "unqualified-search-registries = ['docker.io']",
		},
		{
			name:        "native disabled search breaks Docker Hub references",
			legacy:      "unqualified-search-registries = ['docker.io']",
			target:      "unqualified-search-registries = []",
			errorSubstr: "changes short-name resolution",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			legacy := &types.SystemContext{
				SystemRegistriesConfPath:    filepath.Join(t.TempDir(), "registries.conf"),
				SystemRegistriesConfDirPath: t.TempDir(),
				UserShortNameAliasConfPath:  filepath.Join(t.TempDir(), "short-name-aliases.conf"),
			}
			target := &config.Config{ImageConfig: config.ImageConfig{
				RegistriesConf:    filepath.Join(t.TempDir(), "registries.conf"),
				RegistriesConfDir: t.TempDir(),
			}}

			if err := os.WriteFile(
				legacy.SystemRegistriesConfPath,
				[]byte(tt.legacy),
				0o600,
			); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(target.RegistriesConf, []byte(tt.target), 0o600); err != nil {
				t.Fatal(err)
			}

			err := comparePreflightRegistries(legacy, target)
			if tt.errorSubstr == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.errorSubstr) {
				t.Fatalf("expected %q, got %v", tt.errorSubstr, err)
			}
		})
	}
}

func TestPreflightPreservesEffectiveShortNameAliases(t *testing.T) {
	const (
		searchDocker   = "unqualified-search-registries = ['docker.io']\n"
		disabledSearch = "unqualified-search-registries = []\n"
		customAlias    = "[aliases]\nnginx = 'registry.example.test/custom/nginx'\n"
		dockerAlias    = "[aliases]\nnginx = 'docker.io/library/nginx'\n"
		resetAlias     = "[aliases]\nnginx = ''\n"
	)

	for _, tt := range []struct {
		name, search, main, dropIn, machine, override, target, wantError string
	}{
		{name: "active main alias", main: customAlias, wantError: "legacy alias \"nginx\" in"},
		{name: "active drop-in alias", dropIn: customAlias, wantError: "10-aliases.conf"},
		{name: "drop-in resets a main alias", main: customAlias, dropIn: resetAlias},
		{name: "legacy-only override environment alias", override: customAlias, wantError: "override.conf"},
		{name: "machine alias takes precedence", main: dockerAlias, machine: customAlias, wantError: "short-name-aliases.conf"},
		{name: "machine alias reset masks a drop-in alias", dropIn: customAlias, machine: resetAlias},
		{name: "Docker Hub fallback is equivalent", search: searchDocker, main: dockerAlias},
		{name: "forwarding to the same host changes the repository", main: "[aliases]\nnginx = 'docker.io/team/nginx'", wantError: "docker.io/team/nginx"},
		{name: "matching disabled search still loses the alias", search: disabledSearch, main: dockerAlias, target: disabledSearch, wantError: "legacy alias \"nginx\""},
		{name: "malformed machine config fails closed", machine: "[aliases]\nnginx = 12", wantError: "effective legacy short-name aliases"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			legacy := &types.SystemContext{
				RootForImplicitAbsolutePaths: t.TempDir(),
				SystemRegistriesConfPath:     filepath.Join(t.TempDir(), "registries.conf"),
				SystemRegistriesConfDirPath:  t.TempDir(),
				UserShortNameAliasConfPath:   filepath.Join(t.TempDir(), "short-name-aliases.conf"),
			}
			target := &config.Config{ImageConfig: config.ImageConfig{
				RegistriesConf:    filepath.Join(t.TempDir(), "registries.conf"),
				RegistriesConfDir: t.TempDir(),
			}}

			writePreflightConfig(t, legacy.SystemRegistriesConfPath, tt.search+tt.main)
			writePreflightConfig(t, target.RegistriesConf, tt.target)

			if tt.dropIn != "" {
				path := filepath.Join(legacy.SystemRegistriesConfDirPath, "10-aliases.conf")
				writePreflightConfig(t, path, tt.dropIn)
			}

			if tt.machine != "" {
				writePreflightConfig(t, legacy.UserShortNameAliasConfPath, tt.machine)
			}

			if tt.override != "" {
				override := filepath.Join(t.TempDir(), "override.conf")
				writePreflightConfig(t, override, tt.override)
				t.Setenv("CONTAINERS_REGISTRIES_CONF_OVERRIDE", override)

				legacy.SystemRegistriesConfDirPath = ""
			}

			err := comparePreflightRegistries(legacy, target)
			if tt.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("expected %q, got %v", tt.wantError, err)
			}
		})
	}
}

func writePreflightConfig(t *testing.T, path, data string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPreflightPreservesNestedImageFilesystem(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	//nolint:usetesting // The source must use a separate mount from the usual test directory.
	imageFS, err := os.MkdirTemp("/dev/shm", "crio-preflight-")
	if err != nil {
		t.Skipf("no writable /dev/shm: %v", err)
	}

	t.Cleanup(func() {
		if err := os.RemoveAll(imageFS); err != nil {
			t.Error(err)
		}
	})

	assertDistinctPreflightFilesystems(t, base, imageFS)

	legacyRoot := filepath.Join(imageFS, "nested", "legacy-images")
	if err := os.MkdirAll(legacyRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	legacyLink := filepath.Join(base, "legacy-images-link")
	if err := os.Symlink(legacyRoot, legacyLink); err != nil {
		t.Fatal(err)
	}

	for _, legacy := range []config.RootConfig{
		{Root: legacyRoot, RunRoot: filepath.Join(base, "legacy-runroot")},
		{Root: filepath.Join(base, "legacy-graphroot"), ImageStore: legacyRoot},
		{Root: filepath.Join(base, "legacy-graphroot"), ImageStore: legacyLink},
	} {
		source := &config.Config{RootConfig: legacy}
		target := &config.Config{
			NativeStore: config.NativeStoreConfig{
				Root:    filepath.Join(base, "native-root"),
				RunRoot: filepath.Join(base, "native-runroot"),
			},
		}

		if err := comparePreflightRoots(source, target); err == nil ||
			!strings.Contains(err.Error(), "would move images off their current filesystem") {
			t.Fatalf(
				"expected a filesystem mismatch for legacy paths %q and %q, got %v",
				legacy.Root,
				legacy.ImageStore,
				err,
			)
		}

		target.NativeStore.ImageStore = filepath.Join(imageFS, "not-created", "native-images")
		if err := comparePreflightRoots(source, target); err != nil {
			t.Fatalf("same filesystem should pass preflight: %v", err)
		}
	}
}

func assertDistinctPreflightFilesystems(t *testing.T, first, second string) {
	t.Helper()

	firstDevice, err := nearestFilesystemDevice(first)
	if err != nil {
		t.Fatal(err)
	}

	secondDevice, err := nearestFilesystemDevice(second)
	if err != nil {
		t.Fatal(err)
	}

	if firstDevice == secondDevice {
		t.Skip("the temporary directories both use the same filesystem")
	}
}

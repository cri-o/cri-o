package criocli

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	distributionReference "github.com/distribution/reference"
	digest "github.com/opencontainers/go-digest"
	"github.com/urfave/cli/v2"
	"go.podman.io/image/v5/docker/reference"
	"go.podman.io/image/v5/pkg/sysregistriesv2"
	"go.podman.io/image/v5/signature"
	"go.podman.io/image/v5/types"
	"go.podman.io/storage"
	"go.podman.io/storage/pkg/configfile"
	"go.podman.io/storage/pkg/unshare"
	"golang.org/x/sys/unix"

	"github.com/cri-o/cri-o/internal/storage/native"
	"github.com/cri-o/cri-o/pkg/config"
)

func nativePreflight(c *cli.Context, cfg *config.Config) error {
	if c.Bool("quick") || c.Bool("repair") || c.Bool("force") || c.Bool("wipe") || c.IsSet("age") {
		return errors.New("backend preflight cannot be combined with storage check options")
	}

	backend, err := cfg.ResolveImageBackend()
	if err != nil {
		return err
	}

	if backend != config.ImageBackendLegacy {
		return errors.New("run the native preflight with the source legacy configuration")
	}

	if err := ResolveLegacyPreflightStorage(cfg); err != nil {
		return err
	}

	warnings, err := CheckNativePreflight(cfg, cfg)
	if err != nil {
		return fmt.Errorf("native backend preflight: %w", err)
	}

	if err := native.ProbeWritableOverlay(
		cfg.NativeStore.Root, cfg.NativeStore.ImageStore,
	); err != nil {
		return fmt.Errorf("native backend preflight: %w", err)
	}

	for _, warning := range warnings {
		if _, err := fmt.Fprintln(c.App.Writer, warning); err != nil {
			return err
		}
	}

	_, err = fmt.Fprintln(
		c.App.Writer,
		"Native backend preflight passed for the supplied configuration. Startup checks the recorded source configuration before switching.",
	)

	return err
}

// CheckNativePreflight compares the legacy and native configurations before teardown.
func CheckNativePreflight(source, target *config.Config) ([]string, error) {
	if err := native.ValidateHost(target.SELinux); err != nil {
		return nil, err
	}

	legacy := *source.SystemContext
	legacy.SignaturePolicyPath = source.SignaturePolicyPath

	if err := comparePreflightPolicies(
		&legacy, source.SignaturePolicyDir, target, legacyStoreAbsent(source),
	); err != nil {
		return nil, err
	}

	if err := comparePreflightRegistries(&legacy, target); err != nil {
		return nil, err
	}

	if err := comparePreflightCertificates(&legacy, target.SystemContext); err != nil {
		return nil, err
	}

	if err := comparePreflightRoots(source, target); err != nil {
		return nil, err
	}

	for _, option := range source.StorageOptions {
		key, value, _ := strings.Cut(option, "=")
		if slices.Contains([]string{"overlay.size", "overlay.inodes", "size", "inodes"}, key) &&
			value != "" && value != "0" {
			return nil, fmt.Errorf("legacy storage quota %s is unsupported by native storage", key)
		}
	}

	options, err := storage.DefaultStoreOptions()
	if err != nil && !legacyStoreAbsent(source) {
		return nil, err
	}

	if options.PullOptions["enable_partial_images"] == "true" {
		return []string{
			"Legacy partial image pulls are enabled. Native storage pulls the complete image.",
		}, nil
	}

	return nil, nil
}

// ResolveLegacyPreflightStorage resolves the same paths and options as the
// legacy daemon without opening storage. Explicit absent paths establish
// that an unreadable legacy storage.conf cannot conceal a source store.
func ResolveLegacyPreflightStorage(cfg *config.Config) error {
	if err := cfg.ApplyStorageDefaults(); err != nil && !legacyStoreAbsent(cfg) {
		return fmt.Errorf("resolve legacy storage paths: %w", err)
	}

	return nil
}

func legacyStoreAbsent(cfg *config.Config) bool {
	paths := []string{cfg.Root, cfg.RunRoot}
	if cfg.ImageStore != "" {
		paths = append(paths, cfg.ImageStore)
	}

	for _, path := range paths {
		if !filepath.IsAbs(path) {
			return false
		}

		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}

	return true
}

func comparePreflightPolicies(
	legacy *types.SystemContext,
	legacyDir string,
	cfg *config.Config,
	legacyStoreAbsent bool,
) error {
	oldPolicy, err := readLegacyPreflightPolicy(legacy)
	if err != nil && (!legacyStoreAbsent || !errors.Is(err, configfile.ErrConfigFileNotFound)) {
		return fmt.Errorf("read legacy policy: %w", err)
	}

	path := cfg.SignaturePolicyPath
	if path == "" {
		path = native.DefaultPolicyPath
	}

	if _, err := native.LoadPolicy(path); err != nil {
		return err
	}

	newPolicy, err := readPreflightPolicy(path)
	if err != nil {
		return fmt.Errorf("read native policy: %w", err)
	}

	if oldPolicy != nil && !sameDockerPolicy(oldPolicy, newPolicy) {
		return errors.New("effective legacy and native Docker signature policies differ")
	}

	if err := checkPreflightPolicyRequirements(newPolicy); err != nil {
		return err
	}

	if err := compareNamespacePolicies(legacyDir, cfg.SignaturePolicyDir, newPolicy); err != nil {
		return err
	}

	entries, err := os.ReadDir(cfg.SignaturePolicyDir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}

		file := filepath.Join(cfg.SignaturePolicyDir, entry.Name())
		if _, err := native.LoadPolicy(file); err != nil {
			return err
		}

		policy, err := readPreflightPolicy(file)
		if err != nil {
			return err
		}

		if err := checkPreflightPolicyRequirements(policy); err != nil {
			return fmt.Errorf("namespace policy %s: %w", entry.Name(), err)
		}
	}

	return nil
}

func readLegacyPreflightPolicy(sys *types.SystemContext) (*signature.Policy, error) {
	if sys.SignaturePolicyPath != "" {
		return readPreflightPolicy(sys.SignaturePolicyPath)
	}

	const env = "CONTAINERS_POLICY_JSON"

	paths, err := configfile.GetSearchPaths(&configfile.File{
		Name: "policy", Extension: "json", EnvironmentName: env,
		DoNotLoadDropInFiles: true, RootForImplicitAbsolutePaths: sys.RootForImplicitAbsolutePaths,
	})
	if err != nil {
		return nil, err
	}

	for _, path := range paths.MainFiles {
		if path == "" {
			continue
		}

		policy, err := readPreflightPolicy(path)
		if !errors.Is(err, os.ErrNotExist) || os.Getenv(env) != "" {
			return policy, err
		}
	}

	return nil, configfile.ErrConfigFileNotFound
}

func readPreflightPolicy(path string) (*signature.Policy, error) {
	data, err := native.ReadRegularFile(path)
	if err != nil {
		return nil, err
	}

	return signature.NewPolicyFromBytes(data)
}

func checkPreflightPolicyRequirements(policy *signature.Policy) error {
	scopes := map[string]signature.PolicyRequirements{"default": policy.Default}
	for scope, requirements := range policy.Transports["docker"] {
		scopes["docker:"+scope] = requirements
	}

	for scope, requirements := range scopes {
		data, err := json.Marshal(requirements)
		if err != nil {
			return err
		}

		var kinds []struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(data, &kinds); err != nil {
			return err
		}

		for _, kind := range kinds {
			if kind.Type == "signedBy" || kind.Type == "signedBaseLayer" {
				return fmt.Errorf(
					"signature policy scope %s requires unsupported %s",
					scope,
					kind.Type,
				)
			}
		}
	}

	return nil
}

func sameDockerPolicy(a, b *signature.Policy) bool {
	if !reflect.DeepEqual(a.Default, b.Default) {
		return false
	}

	old, current := a.Transports["docker"], b.Transports["docker"]

	return len(old) == 0 && len(current) == 0 || reflect.DeepEqual(old, current)
}

func compareNamespacePolicies(legacyDir, newDir string, defaultPolicy *signature.Policy) error {
	if filepath.Clean(legacyDir) == filepath.Clean(newDir) {
		return nil
	}

	names := make(map[string]struct{})

	for _, dir := range []string{legacyDir, newDir} {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}

		for _, entry := range entries {
			if !entry.IsDir() && filepath.Ext(entry.Name()) == ".json" {
				names[entry.Name()] = struct{}{}
			}
		}
	}

	for name := range names {
		source, err := namespacePolicyOrDefault(legacyDir, name, defaultPolicy)
		if err != nil {
			return err
		}

		target, err := namespacePolicyOrDefault(newDir, name, defaultPolicy)
		if err != nil {
			return err
		}

		if !sameDockerPolicy(source, target) {
			return fmt.Errorf(
				"effective legacy and native policy differs for namespace %s",
				name,
			)
		}
	}

	return nil
}

func namespacePolicyOrDefault(
	dir, name string,
	fallback *signature.Policy,
) (*signature.Policy, error) {
	if dir == "" {
		return fallback, nil
	}

	policy, err := readPreflightPolicy(filepath.Join(dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return fallback, nil
	}

	return policy, err
}

func comparePreflightRegistries(legacy *types.SystemContext, cfg *config.Config) error {
	registries, err := sysregistriesv2.GetRegistries(legacy)
	if err != nil {
		return fmt.Errorf("read effective legacy registry rules: %w", err)
	}

	search, err := sysregistriesv2.UnqualifiedSearchRegistries(legacy)
	if err != nil {
		return err
	}

	if len(search) != 0 && !slices.Equal(search, []string{"docker.io"}) {
		return errors.New("legacy short-name search registries must be removed before switching")
	}

	helpers, err := sysregistriesv2.CredentialHelpers(legacy)
	if err != nil {
		return err
	}

	if len(helpers) > 0 && !slices.Equal(helpers, []string{"containers-auth.json"}) {
		return errors.New(
			"legacy registries.conf credential-helpers must be removed before switching",
		)
	}

	path, dir := cfg.RegistriesConf, cfg.RegistriesConfDir
	if cfg.SystemContext != nil {
		if override := cfg.SystemContext.SystemRegistriesConfPath; override != "" {
			path = override
		}

		if override := cfg.SystemContext.SystemRegistriesConfDirPath; override != "" {
			dir = override
		}
	}

	target, err := native.LoadRegistryConfig(path, dir)
	if err != nil {
		return err
	}

	shortNameErr := target.CheckUnqualifiedName()
	switch {
	case search != nil && len(search) == 0 && shortNameErr == nil:
		return errors.New(
			"legacy configuration disables unqualified image search, but native allows it",
		)
	case len(search) > 0 && shortNameErr != nil:
		return fmt.Errorf(
			"native registry configuration changes short-name resolution: %w",
			shortNameErr,
		)
	}

	if err := comparePreflightAliases(legacy, shortNameErr); err != nil {
		return err
	}

	prefixes := target.Prefixes()
	for i := range registries {
		prefixes = append(prefixes, registries[i].Prefix)
	}

	slices.Sort(prefixes)

	for _, prefix := range slices.Compact(prefixes) {
		probe := prefix
		if suffix, wildcard := strings.CutPrefix(prefix, "*."); wildcard {
			for i := 0; ; i++ {
				probe = "crio-preflight-" + strconv.Itoa(i) + "." + suffix

				if !slices.ContainsFunc(prefixes, func(scope string) bool {
					host, _, _ := strings.Cut(scope, "/")

					return host == probe
				}) {
					break
				}
			}
		}

		for _, input := range preflightRegistryReferences(probe) {
			if err := compareRegistrySources(legacy, target, input); err != nil {
				return fmt.Errorf("registry preflight for prefix %s: %w", prefix, err)
			}
		}
	}

	return nil
}

func comparePreflightAliases(legacy *types.SystemContext, shortNameErr error) error {
	aliases, err := sysregistriesv2.EffectiveShortNameAliases(legacy)
	if err != nil {
		return fmt.Errorf("read effective legacy short-name aliases: %w", err)
	}

	for _, name := range slices.Sorted(maps.Keys(aliases)) {
		alias := aliases[name]

		fallback, err := reference.ParseNormalizedNamed("docker.io/" + name)
		if shortNameErr != nil || err != nil || fallback.Name() != alias.Reference.Name() {
			return fmt.Errorf(
				"native registry configuration changes short-name resolution for legacy alias %q in %s (resolves to %s)",
				name,
				alias.ConfigOrigin,
				alias.Reference.Name(),
			)
		}
	}

	return nil
}

func preflightRegistryReferences(prefix string) []string {
	last := prefix[strings.LastIndexByte(prefix, '/')+1:]
	if strings.ContainsRune(prefix, '/') && strings.ContainsAny(last, ":@") {
		return []string{prefix}
	}

	digestSuffix := "@" + digest.FromString("crio-preflight").String()

	child := prefix + "/crio-preflight"
	if !strings.ContainsRune(prefix, '/') {
		return []string{child + ":latest", child + digestSuffix}
	}

	return []string{
		prefix + ":latest",
		prefix + digestSuffix,
		child + ":latest",
		child + digestSuffix,
	}
}

func compareRegistrySources(
	legacyConfig *types.SystemContext,
	target *native.RegistryConfig,
	image string,
) error {
	ref, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return err
	}

	rule, err := sysregistriesv2.FindRegistry(legacyConfig, ref.Name())
	if err != nil {
		return err
	}

	sources, targetErr := target.Sources(ref.String())

	legacy := []sysregistriesv2.PullSource{{Reference: ref}}
	if rule != nil {
		legacy, err = rule.PullSourcesFromReference(ref)
		if err != nil {
			// A namespace-to-host rewrite can only resolve descendants.
			// The separate descendant probe checks the actual endpoints.
			legacyInvalid := errors.Is(err, reference.ErrReferenceInvalidFormat) ||
				errors.Is(err, reference.ErrNameNotCanonical)

			targetInvalid := errors.Is(
				targetErr,
				distributionReference.ErrReferenceInvalidFormat,
			) ||
				errors.Is(targetErr, distributionReference.ErrNameNotCanonical)
			if legacyInvalid && targetInvalid {
				return nil
			}

			return err
		}

		if rule.Blocked && len(legacy) > 0 {
			legacy = legacy[:len(legacy)-1] // PullSourcesFromReference puts the primary last.
		}
	}

	if errors.Is(targetErr, native.ErrRegistryBlocked) && len(legacy) == 0 {
		return nil
	}

	if targetErr != nil {
		return targetErr
	}

	if len(sources) != len(legacy) {
		return fmt.Errorf(
			"native registry rules change the eligible endpoints for %s",
			image,
		)
	}

	for i, source := range sources {
		if source.Reference != legacy[i].Reference.String() ||
			source.Insecure != legacy[i].Endpoint.Insecure {
			return fmt.Errorf(
				"native registry rules change endpoint or TLS settings for %s",
				image,
			)
		}
	}

	return nil
}

func comparePreflightCertificates(legacy, target *types.SystemContext) error {
	const (
		crioCertRoot   = "/etc/crio/certs.d"
		dockerCertRoot = "/etc/docker/certs.d"
	)

	if legacy.DockerCertPath != "" && target != nil &&
		legacy.DockerCertPath == target.DockerCertPath {
		return nil
	}

	var legacyRoots []string
	if legacy.DockerPerHostCertDirPath != "" {
		legacyRoots = []string{legacy.DockerPerHostCertDirPath}
	} else {
		paths, err := configfile.GetSearchPaths(&configfile.File{
			Name:                           "certs",
			Extension:                      "d",
			DoNotUseExtensionForConfigName: true,
			UserId:                         unshare.GetRootlessUID(),
			RootForImplicitAbsolutePaths:   legacy.RootForImplicitAbsolutePaths,
		})
		if err != nil {
			return err
		}

		legacyRoots = append(legacyRoots, paths.DropInDirectories...)
		legacyRoots = append(
			legacyRoots,
			filepath.Join(legacy.RootForImplicitAbsolutePaths, dockerCertRoot),
		)
	}

	seen := make(map[string]bool)

	for _, root := range legacyRoots {
		hosts, err := os.ReadDir(root)
		if os.IsNotExist(err) || os.IsPermission(err) {
			continue
		}

		if err != nil {
			return err
		}

		for _, host := range hosts {
			name := host.Name()
			if seen[name] {
				continue
			}

			oldPath := filepath.Join(root, name)

			entries, err := os.ReadDir(oldPath)
			if os.IsNotExist(err) || os.IsPermission(err) || errors.Is(err, unix.ENOTDIR) {
				continue
			}

			if err != nil {
				return err
			}

			seen[name] = true

			candidates := []string{
				filepath.Join(crioCertRoot, name), filepath.Join(dockerCertRoot, name),
			}
			if target != nil && target.DockerPerHostCertDirPath != "" {
				candidates = []string{filepath.Join(target.DockerPerHostCertDirPath, name)}
			}

			newPath := ""

			for _, candidate := range candidates {
				if _, err := os.Stat(candidate); !os.IsNotExist(err) {
					newPath = candidate

					break
				}
			}

			for _, entry := range entries {
				file := entry.Name()

				extension := filepath.Ext(file)
				if extension != ".crt" && extension != ".cert" && extension != ".key" {
					continue
				}

				oldData, err := native.ReadRegularFile(filepath.Join(oldPath, file))
				if err != nil {
					return err
				}

				var newData []byte
				if newPath != "" {
					newData, err = native.ReadRegularFile(filepath.Join(newPath, file))
				}

				if newPath == "" || err != nil || !slices.Equal(oldData, newData) {
					return fmt.Errorf(
						"legacy registry certificate or key %s has no identical native counterpart",
						filepath.Join(name, file),
					)
				}
			}
		}
	}

	return nil
}

func comparePreflightRoots(source, target *config.Config) error {
	newPaths := []string{target.NativeStore.Root, target.NativeStore.RunRoot}
	if target.NativeStore.ImageStore != "" {
		newPaths = append(newPaths, target.NativeStore.ImageStore)
	}

	for _, path := range newPaths {
		if !filepath.IsAbs(path) || filepath.Clean(path) == "/" {
			return fmt.Errorf("invalid native storage path %q", path)
		}

		for _, old := range []string{source.Root, source.ImageStore, source.RunRoot} {
			if old != "" && (pathsOverlap(old, path) || pathsOverlap(path, old)) {
				return fmt.Errorf("native path %s overlaps legacy storage path %s", path, old)
			}
		}
	}

	state := resolvePreflightPath(target.NativeStore.Root)

	run := resolvePreflightPath(target.NativeStore.RunRoot)
	if err := native.ValidateSplitRoots(state, run); err != nil {
		return err
	}

	if target.NativeStore.ImageStore != "" {
		images := resolvePreflightPath(target.NativeStore.ImageStore)
		if err := native.ValidateSplitRoots(state, images); err != nil {
			return err
		}

		if err := native.ValidateSplitRoots(images, run); err != nil {
			return err
		}
	}

	oldImageRoot := source.ImageStore
	if oldImageRoot == "" {
		oldImageRoot = source.Root
	}

	if oldImageRoot == "" {
		return nil
	}

	oldImageRoot, err := filepath.Abs(oldImageRoot)
	if err != nil {
		return err
	}

	oldImageRoot, err = filepath.EvalSymlinks(oldImageRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return err
	}

	var root unix.Stat_t

	if err := unix.Stat(oldImageRoot, &root); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return err
	}

	dedicated, err := hasFilesystemBoundary(oldImageRoot, root.Dev)
	if err != nil {
		return err
	}

	if dedicated {
		newImageRoot := target.NativeStore.ImageStore
		if newImageRoot == "" {
			newImageRoot = target.NativeStore.Root
		}

		device, err := nearestFilesystemDevice(newImageRoot)
		if err != nil {
			return err
		}

		if device != root.Dev {
			return fmt.Errorf(
				"native image storage %s would move images off their current filesystem",
				newImageRoot,
			)
		}
	}

	return nil
}

func hasFilesystemBoundary(path string, device uint64) (bool, error) {
	for path != "/" {
		path = filepath.Dir(path)

		var stat unix.Stat_t
		if err := unix.Stat(path, &stat); err != nil {
			return false, err
		}

		if stat.Dev != device {
			return true, nil
		}
	}

	return false, nil
}

func pathsOverlap(parent, child string) bool {
	rel, err := filepath.Rel(resolvePreflightPath(parent), resolvePreflightPath(child))

	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

func resolvePreflightPath(path string) string {
	path = filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}

	parent := filepath.Dir(path)
	if parent == path {
		return path
	}

	return filepath.Join(resolvePreflightPath(parent), filepath.Base(path))
}

func nearestFilesystemDevice(path string) (uint64, error) {
	for {
		var stat unix.Stat_t
		if err := unix.Stat(path, &stat); err == nil {
			return stat.Dev, nil
		} else if !errors.Is(err, os.ErrNotExist) || path == "/" {
			return 0, err
		}

		path = filepath.Dir(path)
	}
}

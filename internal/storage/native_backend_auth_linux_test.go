package storage

import (
	"os"
	"path/filepath"
	"testing"

	"go.podman.io/image/v5/types"
	"oras.land/oras-go/v2/registry/remote/auth"
)

func TestNativeRegistryFindsDefaultAuthFiles(t *testing.T) {
	runtimeDir, configDir, dockerDir := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("DOCKER_CONFIG", dockerDir)

	registry := mustNativeReference(t, "native-auth-fixture.example/team/app:latest")
	runtimePath := filepath.Join(runtimeDir, "containers", "auth.json")
	configPath := filepath.Join(configDir, "containers", "auth.json")
	dockerPath := filepath.Join(dockerDir, "config.json")

	writeNativeAuthFixture(
		t,
		runtimePath,
		`{"auths":{"native-auth-fixture.example":{"username":"runtime"}}}`,
	)
	writeNativeAuthFixture(
		t,
		configPath,
		`{"auths":{"native-auth-fixture.example/team":{"username":"config"}}}`,
	)
	writeNativeAuthFixture(
		t,
		dockerPath,
		`{"auths":{"https://native-auth-fixture.example/v1/":{"username":"docker"}}}`,
	)

	for _, step := range []struct {
		path, user string
	}{
		{runtimePath, "runtime"},
		{configPath, "config"},
		{dockerPath, "docker"},
	} {
		credential, err := nativeRegistryCredentials(t.Context(), registry, registry, nil)
		if err != nil || credential.Username != step.user {
			t.Fatalf("default credential lookup did not use %q: %v", step.path, err)
		}

		if err := os.Remove(step.path); err != nil {
			t.Fatal(err)
		}
	}

	legacyPath := filepath.Join(t.TempDir(), ".dockercfg")
	writeNativeAuthFixture(
		t, legacyPath, `{"https://native-auth-fixture.example/v1/":{"auth":"bGVnYWN5OnRva2Vu"}}`,
	)

	credential, err := nativeRegistryCredentials(
		t.Context(),
		registry,
		registry,
		&types.SystemContext{
			LegacyFormatAuthFilePath: legacyPath,
		},
	)
	if err != nil || credential.Username != "legacy" {
		t.Fatalf("legacy auth lookup failed: %v", err)
	}

	writeNativeAuthFixture(
		t,
		configPath,
		`{"auths":{"native-auth-fixture.example":{"username":"unexpected"}}}`,
	)

	credential, err = nativeRegistryCredentials(
		t.Context(),
		registry,
		registry,
		&types.SystemContext{
			AuthFilePath: filepath.Join(t.TempDir(), "missing.json"),
		},
	)
	if err != nil || credential != auth.EmptyCredential {
		t.Fatalf("an explicit auth path fell back to defaults: %v", err)
	}
}

func TestNativeRegistryUsesAuthFileCredentialHelper(t *testing.T) {
	path := t.TempDir()
	t.Setenv("PATH", path+string(os.PathListSeparator)+os.Getenv("PATH"))

	const helper = `#!/bin/sh
[ "$1" = get ] || exit 1
IFS= read -r registry
[ "$registry" = helper.example ] || exit 1
printf '%s\n' '{"Username":"<token>","Secret":"example-refresh-token"}'
`

	if err := os.WriteFile(
		filepath.Join(path, "docker-credential-native-fixture"),
		[]byte(helper),
		0o700,
	); err != nil {
		t.Fatal(err)
	}

	authFile := filepath.Join(t.TempDir(), "auth.json")
	writeNativeAuthFixture(t, authFile, `{"credHelpers":{"helper.example":"native-fixture"}}`)

	logical := mustNativeReference(t, "origin.example/team/app:latest")
	endpoint := mustNativeReference(t, "helper.example/rewritten/app:latest")

	credential, err := nativeRegistryCredentials(
		t.Context(), logical, endpoint, &types.SystemContext{AuthFilePath: authFile},
	)
	if err != nil || credential.RefreshToken != "example-refresh-token" {
		t.Fatalf("endpoint credential helper failed: %v", err)
	}
}

func writeNativeAuthFixture(t *testing.T, path, data string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

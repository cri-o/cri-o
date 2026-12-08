package server

import (
	"testing"

	imageTypes "go.podman.io/image/v5/types"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"
)

func TestSecurityProfileCredentialsPreserveLegacyAndScopeNativeTokens(t *testing.T) {
	t.Parallel()

	const (
		repository = "registry.example.com/profile"
		pinned     = repository + "@sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	)

	credentials := &types.AuthConfig{
		Username:      "profile",
		Password:      "password",
		IdentityToken: "identity",
		RegistryToken: "registry-token",
		ServerAddress: "https://registry.example.com",
	}

	legacyCtx := new(imageTypes.SystemContext)
	if err := setSecurityProfileCredentials(legacyCtx, pinned, credentials, false); err != nil {
		t.Fatal(err)
	}

	if legacyCtx.DockerAuthConfig == nil ||
		legacyCtx.DockerAuthConfig.Username != credentials.GetUsername() ||
		legacyCtx.DockerAuthConfig.Password != credentials.GetPassword() ||
		legacyCtx.DockerAuthConfig.IdentityToken != "" || legacyCtx.DockerBearerRegistryToken != "" {
		t.Fatal("legacy security profile authentication did not preserve its basic-only behavior")
	}

	nativeCtx := new(imageTypes.SystemContext)
	if err := setSecurityProfileCredentials(nativeCtx, pinned, credentials, true); err != nil {
		t.Fatal(err)
	}

	if nativeCtx.DockerAuthConfig == nil ||
		nativeCtx.DockerAuthConfig.IdentityToken != credentials.GetIdentityToken() ||
		nativeCtx.DockerBearerRegistryToken != credentials.GetRegistryToken() {
		t.Fatal("native security profile authentication did not pass through both token types")
	}

	identityOnly := &types.AuthConfig{
		IdentityToken: "identity",
		ServerAddress: credentials.GetServerAddress(),
	}
	identityCtx := new(imageTypes.SystemContext)

	if err := setSecurityProfileCredentials(identityCtx, pinned, identityOnly, true); err != nil {
		t.Fatal(err)
	}

	if identityCtx.DockerAuthConfig == nil ||
		identityCtx.DockerAuthConfig.IdentityToken != identityOnly.GetIdentityToken() {
		t.Fatal("native profile authentication discarded the identity token without a username")
	}

	mismatch := &types.AuthConfig{
		ServerAddress: "https://mirror.example.com",
		IdentityToken: "different-registry",
		RegistryToken: "different-registry",
	}

	mismatchedCtx := new(imageTypes.SystemContext)
	if err := setSecurityProfileCredentials(mismatchedCtx, pinned, mismatch, true); err == nil {
		t.Fatal("native security profile accepted credentials scoped to a different registry")
	}

	if mismatchedCtx.DockerAuthConfig != nil || mismatchedCtx.DockerBearerRegistryToken != "" {
		t.Fatal("mismatched credentials were retained in the system context")
	}
}

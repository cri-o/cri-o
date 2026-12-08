package securityprofile

import (
	"strings"
	"testing"

	digest "github.com/opencontainers/go-digest"
	"go.podman.io/image/v5/docker/reference"
	imagetypes "go.podman.io/image/v5/types"
)

func TestProfilePullKeySeparatesBearerCredentials(t *testing.T) {
	t.Parallel()

	ref, err := reference.ParseNamed(
		"example.test/profile@" + digest.FromString("manifest").String(),
	)
	if err != nil {
		t.Fatal(err)
	}

	const firstToken, secondToken = "first bearer token", "second bearer token"

	first := pullKey(
		ref,
		SeccompConfigMediaType,
		"",
		&imagetypes.SystemContext{DockerBearerRegistryToken: firstToken},
		nil,
	)
	second := pullKey(
		ref,
		SeccompConfigMediaType,
		"",
		&imagetypes.SystemContext{DockerBearerRegistryToken: secondToken},
		nil,
	)

	if first == second {
		t.Fatal("pulls with different bearer credentials share the same key")
	}

	if strings.Contains(first, firstToken) || strings.Contains(second, secondToken) {
		t.Fatal("profile pull key contains a clear-text bearer token")
	}
}

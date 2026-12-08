package securityprofile_test

import (
	"context"
	"errors"
	"testing"

	digest "github.com/opencontainers/go-digest"
	imagetypes "go.podman.io/image/v5/types"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/securityprofile"
)

func TestNativeProfileAuthIsConsumedOnlyForRemotePull(t *testing.T) {
	t.Parallel()

	backend := &nativeProfileAuthBackend{}
	store := securityprofile.New(t.Context(), &securityprofile.Options{
		Backend: backend,
		MaxSize: maxSize,
	})
	ref := repository + "@" + digest.FromString("manifest").String()

	prepared, cleaned, discarded := 0, 0, 0
	credentials := &securityprofile.Auth{
		Prepare: func(sys *imagetypes.SystemContext) (func(), error) {
			prepared++
			sys.DockerAuthConfig = &imagetypes.DockerAuthConfig{Username: "one-shot"}

			return func() { cleaned++ }, nil
		},
		Discard: func() { discarded++ },
	}

	cached, err := store.Pull(
		t.Context(), ref, types.SecurityProfileKind_Seccomp, nil, credentials,
	)
	if cached || err != nil {
		t.Fatalf("remote pull returned cached %t, %v", cached, err)
	}

	if prepared != 1 || cleaned != 1 || discarded != 0 {
		t.Fatalf("remote pull prepared %d, cleaned %d, discarded %d", prepared, cleaned, discarded)
	}

	cached, err = store.Pull(
		t.Context(), ref, types.SecurityProfileKind_Seccomp, nil, credentials,
	)
	if !cached || err != nil {
		t.Fatalf("cached pull returned cached %t, %v", cached, err)
	}

	if prepared != 1 || cleaned != 1 || discarded != 1 {
		t.Fatalf("cached pull prepared %d, cleaned %d, discarded %d", prepared, cleaned, discarded)
	}
}

type nativeProfileAuthBackend struct {
	securityprofile.Backend

	fetched bool
}

func (*nativeProfileAuthBackend) ListNativeSecurityProfiles(
	context.Context,
) ([]*types.SecurityProfileInfo, error) {
	return nil, nil
}

func (b *nativeProfileAuthBackend) CachedNativeSecurityProfile(
	_ context.Context,
	_, _, _ string,
	_, _ int64,
	sys *imagetypes.SystemContext,
) (_ []byte, cached bool, _ error) {
	if sys.DockerAuthConfig != nil {
		return nil, false, errors.New("one-shot credentials escaped the remote pull")
	}

	if !b.fetched {
		return nil, false, nil
	}

	return []byte(denyChmod), true, nil
}

func (b *nativeProfileAuthBackend) PullNativeSecurityProfile(
	_ context.Context,
	_, _, _ string,
	_, _ int64,
	sys *imagetypes.SystemContext,
) ([]byte, error) {
	if sys.DockerAuthConfig == nil || sys.DockerAuthConfig.Username != "one-shot" {
		return nil, errors.New("remote pull did not get its prepared credentials")
	}

	b.fetched = true

	return []byte(denyChmod), nil
}

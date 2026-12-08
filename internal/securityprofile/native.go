package securityprofile

import (
	"context"
	"errors"
	"fmt"
	"math"

	digest "github.com/opencontainers/go-digest"
	rspec "github.com/opencontainers/runtime-spec/specs-go"
	"go.podman.io/image/v5/docker/reference"
	imagetypes "go.podman.io/image/v5/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	types "k8s.io/cri-api/pkg/apis/runtime/v1"
	crierrors "k8s.io/cri-api/pkg/errors"

	"github.com/cri-o/cri-o/internal/log"
	"github.com/cri-o/cri-o/server/metrics"
)

// Backend supplies native artifact storage while Store retains the CRI
// validation, pull coalescing, credentials, and profile merge semantics.
type Backend interface {
	CachedNativeSecurityProfile(
		ctx context.Context,
		ref, requested, mediaType string,
		maxSize, maxManifestSize int64,
		sys *imagetypes.SystemContext,
	) ([]byte, bool, error)
	PullNativeSecurityProfile(
		ctx context.Context,
		ref, requested, mediaType string,
		maxSize, maxManifestSize int64,
		sys *imagetypes.SystemContext,
	) ([]byte, error)
	PullNativeSeccompAnnotation(
		ctx context.Context,
		ref string,
		maxSize, maxManifestSize int64,
		sys *imagetypes.SystemContext,
	) ([]byte, error)
	ReadNativeSecurityProfile(
		ctx context.Context,
		ref, mediaType string,
		maxSize, maxManifestSize int64,
		sys *imagetypes.SystemContext,
	) ([]byte, bool, error)
	ListNativeSecurityProfiles(context.Context) ([]*types.SecurityProfileInfo, error)
	RemoveNativeSecurityProfile(context.Context, digest.Digest) error
}

// AnnotationPuller returns the native pull callback for seccomp annotations
// of this sandbox or container, if native storage is active.
func (p *Profiles) AnnotationPuller() func(context.Context, string) ([]byte, error) {
	backend := p.store.opts.Backend
	if backend == nil {
		return nil
	}

	return func(ctx context.Context, ref string) ([]byte, error) {
		sys, err := p.store.opts.SystemContext(p.namespace)
		if err != nil {
			return nil, err
		}

		const maxAnnotationSize = 1 << 20

		return backend.PullNativeSeccompAnnotation(
			ctx,
			ref,
			maxAnnotationSize,
			maxManifestSize,
			sys,
		)
	}
}

func (s *Store) pullWithBackend(
	ctx context.Context,
	ref reference.Canonical,
	requested, mediaType string,
	sys *imagetypes.SystemContext,
	auth *Auth,
	pulled *bool,
) (bool, error) {
	if ref.Digest().Algorithm() != digest.SHA256 {
		return false, invalidRequestf("security profile reference %q must use SHA-256", requested)
	}

	data, cached, err := s.opts.Backend.CachedNativeSecurityProfile(
		ctx, ref.String(), requested, mediaType, s.opts.MaxSize, maxManifestSize, sys,
	)
	if err != nil {
		return false, classifyPullError(err)
	}

	if cached {
		s.updateNativeProfileMetrics(ctx)

		_, err := parseSeccomp(data)

		return true, err
	}

	*pulled = true

	// Use the policy path as a coalescing key. Before serving the shared
	// result below, independently enforce the policy currently on disk.
	e, joined, err := s.sharedPull(
		ctx,
		ref,
		requested,
		mediaType,
		sys.SignaturePolicyPath,
		sys,
		auth,
	)
	if joined {
		auth.discard()
	}

	if err != nil {
		return false, classifyPullError(err)
	}

	if e.err != nil {
		return false, e.err
	}

	_, ready, err := s.opts.Backend.CachedNativeSecurityProfile(
		ctx, ref.String(), requested, mediaType, s.opts.MaxSize, maxManifestSize, sys,
	)
	if err != nil {
		return false, classifyPullError(err)
	}

	if !ready {
		return false, fmt.Errorf(
			"%w: security profile %s was not verified under the current policy",
			crierrors.ErrSignatureValidationFailed, ref,
		)
	}

	return false, nil
}

func (s *Store) fetchWithBackend(
	ctx context.Context,
	ref, requested, mediaType string,
	sys *imagetypes.SystemContext,
) (*entry, error) {
	pullCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pullTimeout)
	defer cancel()

	log.Infof(pullCtx, "Pulling security profile %s from the registry", ref)

	b, err := s.opts.Backend.PullNativeSecurityProfile(
		pullCtx, ref, requested, mediaType, s.opts.MaxSize, maxManifestSize, sys,
	)
	if err != nil {
		return nil, err
	}

	s.updateNativeProfileMetrics(pullCtx)

	profile, err := parseSeccomp(b)

	return &entry{profile: profile, err: err}, nil
}

func (s *Store) updateNativeProfileMetrics(ctx context.Context) {
	s.metricsMu.Lock()
	defer s.metricsMu.Unlock()

	profiles, err := s.opts.Backend.ListNativeSecurityProfiles(ctx)
	if err != nil {
		log.Warnf(ctx, "Unable to update security profile storage metrics: %v", err)

		return
	}

	var size uint64

	for _, profile := range profiles {
		size += min(profile.GetSize(), math.MaxInt64-size)
	}

	metrics.Instance().MetricSecurityProfilesStoredSet(len(profiles), int64(size))
}

func (s *Store) seccompWithBackend(
	ctx context.Context,
	ref, namespace string,
) (*rspec.LinuxSeccomp, error) {
	sys, err := s.opts.SystemContext(namespace)
	if err != nil {
		return nil, err
	}

	data, found, err := s.opts.Backend.ReadNativeSecurityProfile(
		ctx, ref, SeccompConfigMediaType, s.opts.MaxSize, maxManifestSize, sys,
	)
	switch {
	case errors.Is(err, crierrors.ErrSignatureValidationFailed):
		return nil, status.Errorf(
			codes.FailedPrecondition,
			"security profile %s was not verified under the signature policy of namespace %q",
			ref, namespace,
		)
	case err != nil:
		return nil, err
	case !found:
		return nil, fmt.Errorf("security profile %s has not been pulled", ref)
	default:
		return parseSeccomp(data)
	}
}

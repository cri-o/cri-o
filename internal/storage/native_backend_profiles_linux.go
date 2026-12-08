package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"

	digest "github.com/opencontainers/go-digest"
	"go.podman.io/image/v5/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	runtime "k8s.io/cri-api/pkg/apis/runtime/v1"
	crierrors "k8s.io/cri-api/pkg/errors"
	"oras.land/oras-go/v2/registry/remote/errcode"

	"github.com/cri-o/cri-o/internal/storage/native"
)

func (s *nativeImages) CachedNativeSecurityProfile(
	ctx context.Context,
	ref, requested, mediaType string,
	maxSize, maxManifestSize int64,
	sys *types.SystemContext,
) (_ []byte, cached bool, _ error) {
	policy, err := s.loadPolicy(sys)
	if err != nil {
		return nil, false, err
	}

	artifact, err := s.store.CachedArtifact(ctx, ref, policy, nativeProfileOptions(
		requested, mediaType, maxSize, maxManifestSize,
	))
	if errors.Is(err, native.ErrArtifactUnknown) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, nativeProfileError(err)
	}

	data, err := s.store.ReadArtifactLayer(ctx, artifact, 0, maxSize)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}

	return data, err == nil, nativeProfileError(err)
}

func (s *nativeImages) PullNativeSecurityProfile(
	ctx context.Context,
	ref, requested, mediaType string,
	maxSize, maxManifestSize int64,
	sys *types.SystemContext,
) ([]byte, error) {
	return s.pullProfileArtifact(ctx, ref, sys, nativeProfileOptions(
		requested, mediaType, maxSize, maxManifestSize,
	))
}

func (s *nativeImages) PullNativeSeccompAnnotation(
	ctx context.Context,
	ref string,
	maxSize, maxManifestSize int64,
	sys *types.SystemContext,
) ([]byte, error) {
	return s.pullProfileArtifact(ctx, ref, sys, native.ArtifactOptions{
		Owner:           native.ArtifactGeneral,
		MaxSize:         maxSize,
		MaxManifestSize: maxManifestSize,
		MaxLayerBytes:   maxSize,
	})
}

func (s *nativeImages) pullProfileArtifact(
	ctx context.Context,
	ref string,
	sys *types.SystemContext,
	options native.ArtifactOptions,
) ([]byte, error) {
	policy, err := s.loadPolicy(sys)
	if err != nil {
		return nil, err
	}

	name, err := s.imageRegistryReference(ctx, sys, ref)
	if err != nil {
		return nil, err
	}

	sources, err := s.registrySources(ctx, name, sys)
	if err != nil {
		return nil, err
	}

	artifact, err := tryNativeRegistrySources(ctx, sources,
		func(source *native.RegistrySource) (*native.Artifact, error) {
			asset, err := withNativeRegistryEndpoint(
				ctx,
				&s.registryClients,
				name,
				source,
				sys,
				policy,
				func(logical, physical string, pullOptions *native.PullOptions, _ bool) (*native.Artifact, error) {
					artifact, _, err := s.store.PullArtifactFrom(
						ctx, logical, physical, pullOptions, options,
					)

					return artifact, err
				},
			)

			return asset, nativeProfileError(err)
		})
	if err != nil {
		return nil, nativeProfileError(err)
	}

	layer := 0
	if options.Owner == native.ArtifactGeneral {
		layer = -1

		for i := range artifact.Manifest.Layers {
			if native.ArtifactLayerName(artifact.Manifest.Layers[i].Annotations) != "" {
				layer = i

				break
			}
		}

		if layer < 0 {
			return nil, nativeProfileError(
				fmt.Errorf("%w: artifact has no named layer", native.ErrInvalidArtifact),
			)
		}
	}

	data, err := s.store.ReadArtifactLayer(ctx, artifact, layer, options.MaxSize)

	return data, nativeProfileError(err)
}

func (s *nativeImages) ReadNativeSecurityProfile(
	ctx context.Context,
	ref, mediaType string,
	maxSize, maxManifestSize int64,
	sys *types.SystemContext,
) (_ []byte, found bool, _ error) {
	artifact, err := s.store.ArtifactStatus(ctx, ref, native.ArtifactSecurityProfile)
	if errors.Is(err, native.ErrArtifactUnknown) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, nativeProfileError(err)
	}

	if err := artifact.Validate(
		nativeProfileOptions("", mediaType, maxSize, maxManifestSize),
	); err != nil {
		return nil, false, nativeProfileError(err)
	}

	policy, err := s.loadPolicy(sys)
	if err != nil {
		return nil, false, err
	}

	if err := s.store.VerifyArtifactRecord(ctx, policy, ref, artifact); err != nil {
		return nil, false, nativeProfileError(err)
	}

	data, err := s.store.ReadArtifactLayer(ctx, artifact, 0, maxSize)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}

	return data, err == nil, nativeProfileError(err)
}

func (s *nativeImages) ListNativeSecurityProfiles(
	ctx context.Context,
) ([]*runtime.SecurityProfileInfo, error) {
	artifacts, err := s.store.ListArtifacts(ctx, native.ArtifactSecurityProfile)
	if err != nil {
		return nil, err
	}

	profiles := make([]*runtime.SecurityProfileInfo, 0, len(artifacts))
	for _, artifact := range artifacts {
		if len(artifact.Manifest.Layers) != 1 {
			return nil, fmt.Errorf("%w: profile %s must have one layer",
				crierrors.ErrSecurityProfileInvalid, artifact.Descriptor.Digest,
			)
		}

		profiles = append(profiles, &runtime.SecurityProfileInfo{
			Digest: artifact.Descriptor.Digest.String(),
			Refs:   sortedUnique(artifact.References),
			Size:   uint64(artifact.Descriptor.Size) + uint64(artifact.Manifest.Layers[0].Size),
		})
	}

	return profiles, nil
}

func (s *nativeImages) RemoveNativeSecurityProfile(ctx context.Context, id digest.Digest) error {
	err := s.store.RemoveArtifact(ctx, id.String(), native.ArtifactSecurityProfile)
	if errors.Is(err, native.ErrArtifactUnknown) {
		return nil
	}

	return err
}

func nativeProfileOptions(
	requested, mediaType string,
	maxSize, maxManifestSize int64,
) native.ArtifactOptions {
	return native.ArtifactOptions{
		Owner:             native.ArtifactSecurityProfile,
		ExpectedMediaType: mediaType,
		MaxSize:           maxSize,
		MaxManifestSize:   maxManifestSize,
		RequestedRef:      requested,
	}
}

func nativeProfileError(err error) error {
	var response *errcode.ErrorResponse

	switch {
	case errors.Is(err, native.ErrInvalidArtifact), errors.Is(err, native.ErrArtifactIsImage):
		return fmt.Errorf("%w: %w", crierrors.ErrSecurityProfileInvalid, err)
	case errors.Is(err, native.ErrPolicyDenied):
		return nativePolicyError(err)
	case errors.As(err, &response):
		switch {
		case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
			return status.Error(codes.Unauthenticated, err.Error())
		case response.StatusCode >= http.StatusInternalServerError:
			return fmt.Errorf("%w: %w", crierrors.ErrRegistryUnavailable, err)
		}
	}

	return err
}

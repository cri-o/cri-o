package storage

import (
	"context"
	"errors"
	"fmt"

	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"go.podman.io/common/pkg/libartifact"
	"go.podman.io/image/v5/docker/reference"
	"go.podman.io/image/v5/manifest"
	"go.podman.io/image/v5/types"

	"github.com/cri-o/cri-o/internal/ociartifact"
	"github.com/cri-o/cri-o/internal/storage/native"
)

type nativeArtifacts struct {
	images *nativeImages
}

func (s *nativeRootfs) ArtifactStore() *ociartifact.Store {
	return ociartifact.NewWithBackend(&nativeArtifacts{images: s.images})
}

func (s *nativeArtifacts) List(ctx context.Context) ([]*ociartifact.Artifact, error) {
	assets, err := s.images.store.ListArtifacts(ctx, native.ArtifactGeneral)
	if err != nil {
		return nil, err
	}

	artifacts := make([]*ociartifact.Artifact, 0, len(assets))
	for _, asset := range assets {
		artifacts = append(artifacts, s.adapt(asset))
	}

	return artifacts, nil
}

func (s *nativeArtifacts) Status(ctx context.Context, ref string) (*ociartifact.Artifact, error) {
	asset, err := s.find(ctx, ref)
	if err != nil {
		return nil, err
	}

	return s.adapt(asset), nil
}

func (s *nativeArtifacts) Remove(ctx context.Context, ref string) error {
	err := s.images.store.RemoveArtifact(ctx, s.reference(ctx, nil, ref), native.ArtifactGeneral)
	if errors.Is(err, native.ErrArtifactUnknown) {
		return fmt.Errorf("%s: %w", ref, ociartifact.ErrNotFound)
	}

	return err
}

func (s *nativeArtifacts) reference(
	ctx context.Context,
	sys *types.SystemContext,
	ref string,
) string {
	if digest.Digest(ref).Validate() == nil ||
		digest.NewDigestFromEncoded(digest.SHA256, ref).Validate() == nil {
		return ref
	}

	if name, err := s.images.imageRegistryReference(ctx, sys, ref); err == nil {
		return name.StringForOutOfProcessConsumptionOnly()
	}

	return ref
}

func (s *nativeArtifacts) find(ctx context.Context, ref string) (*native.Artifact, error) {
	asset, err := s.images.store.ArtifactStatus(
		ctx,
		s.reference(ctx, nil, ref),
		native.ArtifactGeneral,
	)
	if errors.Is(err, native.ErrArtifactUnknown) {
		return nil, fmt.Errorf("%s: %w", ref, ociartifact.ErrNotFound)
	}

	return asset, err
}

func (s *nativeArtifacts) adapt(asset *native.Artifact) *ociartifact.Artifact {
	pinned := asset.Pinned
	for _, ref := range asset.References {
		pinned = pinned || FilterPinnedImage(ref, s.images.PinnedImageRegexps())
	}

	return ociartifact.NewStoredArtifact(&libartifact.Artifact{
		Name:     asset.Descriptor.Annotations[oci.AnnotationRefName],
		Digest:   asset.Descriptor.Digest,
		Manifest: &manifest.OCI1{Manifest: *asset.Manifest},
	}, asset.References, pinned)
}

func (s *nativeRootfs) MountNativeArtifact(
	ctx context.Context,
	sys *types.SystemContext,
	containerID, ref, policyRef string,
) (*ociartifact.Artifact, []ociartifact.MountPath, error) {
	artifacts := &nativeArtifacts{images: s.images}

	asset, err := artifacts.find(ctx, ref)
	if err != nil {
		return nil, nil, err
	}

	policy, err := s.images.loadPolicy(sys)
	if err != nil {
		return nil, nil, err
	}

	policyRef, err = s.images.artifactPolicyReference(ctx, sys, asset, ref, policyRef)
	if err != nil {
		return nil, nil, err
	}

	if err := s.store.VerifyArtifactRecord(ctx, policy, policyRef, asset); err != nil {
		return nil, nil, nativePolicyError(err)
	}

	if err := s.store.LeaseArtifact(containerID, asset); err != nil {
		return nil, nil, err
	}

	mounts, err := s.store.ArtifactMountPaths(ctx, containerID, asset)
	if err != nil {
		return nil, nil, err
	}

	paths := make([]ociartifact.MountPath, 0, len(mounts))
	for _, mount := range mounts {
		paths = append(paths, ociartifact.MountPath{SourcePath: mount.SourcePath, Name: mount.Name})
	}

	return artifacts.adapt(asset), paths, nil
}

func (s *nativeImages) artifactPolicyReference(
	ctx context.Context,
	sys *types.SystemContext,
	asset *native.Artifact,
	ref, policyRef string,
) (string, error) {
	if policyRef == "" {
		policyRef = ref
	}

	if policyRef == ref &&
		(ref == asset.Descriptor.Digest.String() || ref == asset.Descriptor.Digest.Encoded()) {
		return "", nil
	}

	policyName, err := s.imageRegistryReference(ctx, sys, policyRef)
	if err != nil {
		return "", err
	}

	if exact, ok := policyName.Raw().(reference.Canonical); ok &&
		exact.Digest() != asset.Descriptor.Digest {
		return "", fmt.Errorf(
			"artifact digest %s does not match policy reference %q",
			asset.Descriptor.Digest,
			policyRef,
		)
	}

	if ref != asset.Descriptor.Digest.String() && ref != asset.Descriptor.Digest.Encoded() {
		name, err := s.imageRegistryReference(ctx, sys, ref)
		if err != nil {
			return "", err
		}

		if name.Raw().Name() != policyName.Raw().Name() {
			return "", fmt.Errorf(
				"artifact %q and policy reference %q belong to different repositories",
				ref,
				policyRef,
			)
		}
	}

	for _, alias := range asset.References {
		name, err := nativeRegistryReference(alias)
		if err == nil && name.Raw().Name() == policyName.Raw().Name() {
			return policyName.StringForOutOfProcessConsumptionOnly(), nil
		}
	}

	return "", fmt.Errorf("artifact %q has no reference in the repository for %q", ref, policyRef)
}

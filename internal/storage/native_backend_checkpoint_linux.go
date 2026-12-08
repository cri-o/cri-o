package storage

import (
	"context"
	"errors"

	archive "github.com/moby/go-archive"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"go.podman.io/image/v5/docker/reference"
	"go.podman.io/image/v5/types"

	"github.com/cri-o/cri-o/internal/annotations"
	"github.com/cri-o/cri-o/internal/storage/native"
)

func (s *nativeRootfs) RootfsChanges(id string) ([]archive.Change, error) {
	return s.store.RootfsChanges(id)
}

func (s *nativeRootfs) CreateCheckpointStaging() (string, error) {
	return s.store.CreateCheckpointStaging()
}

func (s *nativeRootfs) CheckpointImageReference(id string) (string, error) {
	record, err := s.store.Container(id)
	if err != nil {
		return "", err
	}

	alias, err := nativeRegistryReference(record.Image.Annotations[oci.AnnotationRefName])
	if err != nil {
		return "", err
	}

	exact, err := reference.WithDigest(reference.TrimNamed(alias.Raw()), record.Image.Digest)
	if err != nil {
		return "", err
	}

	return exact.String(), nil
}

func (s *nativeRootfs) MountCheckpointImage(
	ctx context.Context,
	sys *types.SystemContext,
	ref, policyRef string,
	id StorageImageID,
) (path string, release func() error, err error) {
	image, policyRef, err := s.images.imageForUse(ctx, sys, ref, policyRef, id, "", "")
	if err != nil {
		return "", nil, err
	}

	if image.Manifest.Annotations[annotations.CheckpointAnnotationName] == "" {
		return "", nil, errors.New("native checkpoint input is not a checkpoint image")
	}

	path, release, err = s.store.MountCheckpointImage(image)
	if update, ok := errors.AsType[*native.ImageEvidenceChangedError](err); ok {
		if err := s.images.verifyImage(ctx, sys, policyRef, update.Image); err != nil {
			return "", nil, err
		}

		return s.store.MountCheckpointImage(update.Image)
	}

	return path, release, err
}

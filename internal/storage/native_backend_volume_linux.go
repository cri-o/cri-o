package storage

import (
	"context"
	"errors"

	digest "github.com/opencontainers/go-digest"
	"go.podman.io/image/v5/types"
	cstorage "go.podman.io/storage"

	"github.com/cri-o/cri-o/internal/storage/native"
)

func (s *nativeRootfs) MountNativeImageVolume(
	ctx context.Context,
	sys *types.SystemContext,
	containerID, imageRef, policyRef string,
	imageID StorageImageID,
	manifest digest.Digest,
	mountLabel string,
) (string, error) {
	image, policyRef, err := s.images.imageForUse(
		ctx,
		sys,
		imageRef,
		policyRef,
		imageID,
		manifest,
		"",
	)
	if err != nil {
		return "", err
	}

	path, err := s.store.MountImageVolume(ctx, containerID, image, mountLabel)
	if update, ok := errors.AsType[*native.ImageEvidenceChangedError](err); ok {
		if err := s.images.verifyImage(ctx, sys, policyRef, update.Image); err != nil {
			return "", err
		}

		return s.store.MountImageVolume(ctx, containerID, update.Image, mountLabel)
	}

	return path, err
}

func (s *nativeRootfs) CreateImageVolume(
	_, _, containerID string,
	imageID StorageImageID,
	idMappings *cstorage.IDMappingOptions,
	mountLabel string,
) (string, error) {
	if _, err := s.nativeMappings(idMappings); err != nil {
		return "", err
	}

	return s.MountNativeImageVolume(
		s.images.ctx,
		nil,
		containerID,
		imageID.IDStringForOutOfProcessConsumptionOnly(),
		"",
		imageID,
		"",
		mountLabel,
	)
}

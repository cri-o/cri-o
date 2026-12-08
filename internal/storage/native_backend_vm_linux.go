package storage

import (
	"context"
	"errors"
	"fmt"

	"go.podman.io/image/v5/types"
)

// nativeRuntimeImages is a scoped view over the single native store. Its
// comparable fields let pull coalescing distinguish sandboxes.
type nativeRuntimeImages struct {
	*nativeImages

	sandboxID string
}

// ImageServerForRuntimePull returns the native metadata-only view for a
// runtime-managed sandbox. Legacy image services retain their existing route.
func ImageServerForRuntimePull(service ImageServer, sandboxID string) ImageServer {
	images, ok := service.(*nativeImages)
	if !ok {
		return service
	}

	return nativeRuntimeImages{nativeImages: images, sandboxID: sandboxID}
}

func (s nativeRuntimeImages) PullImage(
	ctx context.Context,
	name RegistryImageReference,
	options *ImageCopyOptions,
) (RegistryImageReference, error) {
	if s.sandboxID == "" {
		return RegistryImageReference{}, errors.New("native VM image pull requires a sandbox")
	}

	return s.pullImageForSandbox(ctx, name, options, s.sandboxID)
}

func (s nativeRuntimeImages) ListImages(_ *types.SystemContext) ([]ImageResult, error) {
	images, err := s.store.ListSandboxImages(s.ctx, s.sandboxID)
	if err != nil {
		return nil, err
	}

	return s.resultsForImages(images)
}

func (s nativeRuntimeImages) ImageStatusByName(
	_ *types.SystemContext,
	name RegistryImageReference,
) (*ImageResult, error) {
	return s.sandboxStatus(name.StringForOutOfProcessConsumptionOnly())
}

func (s nativeRuntimeImages) ImageStatusByID(
	_ *types.SystemContext,
	id StorageImageID,
) (*ImageResult, error) {
	return s.sandboxStatus(id.IDStringForOutOfProcessConsumptionOnly())
}

func (s nativeRuntimeImages) sandboxStatus(ref string) (*ImageResult, error) {
	image, err := s.store.ImageStatusForSandbox(s.ctx, s.sandboxID, ref)
	if err != nil {
		return nil, nativeImageError(err)
	}

	return s.resultForImage(image)
}

func (s nativeRuntimeImages) HeuristicallyTryResolvingStringAsIDPrefix(
	input string,
) *StorageImageID {
	id, err := s.ResolveImageIDPrefix(input)
	if err != nil {
		return nil
	}

	return id
}

func (s nativeRuntimeImages) ResolveImageIDPrefix(input string) (*StorageImageID, error) {
	return s.imageIDForPrefix(input, s.sandboxID)
}

func (s nativeRuntimeImages) DeleteImage(_ *types.SystemContext, id StorageImageID) error {
	return s.store.RemoveSandboxImage(
		s.ctx,
		s.sandboxID,
		id.IDStringForOutOfProcessConsumptionOnly(),
	)
}

func (s nativeRuntimeImages) UntagImage(_ *types.SystemContext, name RegistryImageReference) error {
	return s.store.RemoveSandboxImage(
		s.ctx,
		s.sandboxID,
		name.StringForOutOfProcessConsumptionOnly(),
	)
}

func (s nativeRuntimeImages) IsRunningImageAllowed(
	ctx context.Context,
	sys *types.SystemContext,
	name RegistryImageReference,
	id StorageImageID,
) error {
	ref := name.StringForOutOfProcessConsumptionOnly()

	image, err := s.store.ImageStatusForSandbox(ctx, s.sandboxID, ref)
	if err != nil {
		return nativeImageError(err)
	}

	if image.ID().Encoded() != id.IDStringForOutOfProcessConsumptionOnly() {
		return fmt.Errorf("image %q no longer refers to %s", ref, id)
	}

	return s.verifyImage(ctx, sys, ref, image)
}

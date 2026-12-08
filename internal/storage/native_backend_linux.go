package storage

import (
	"context"
	"errors"
	"slices"

	"github.com/cri-o/cri-o/internal/log"
	"github.com/cri-o/cri-o/internal/storage/native"
	"github.com/cri-o/cri-o/pkg/config"
)

// NewNativeServices opens the daemon's native store and creates the CRI image
// and runtime services that share it.
func NewNativeServices(ctx context.Context, cfg *config.Config) (*NativeServices, error) {
	return newNativeServices(ctx, cfg, false)
}

// NewNativeMigrationServices confirms the writable overlay on the locked
// target store before a backend change can remove legacy container state.
func NewNativeMigrationServices(ctx context.Context, cfg *config.Config) (*NativeServices, error) {
	return newNativeServices(ctx, cfg, true)
}

func newNativeServices(
	ctx context.Context,
	cfg *config.Config,
	checkOverlay bool,
) (*NativeServices, error) {
	if err := native.ValidateHost(cfg.SELinux); err != nil {
		return nil, err
	}

	images := &nativeImages{
		ctx:               ctx,
		policyPath:        cfg.SignaturePolicyPath,
		maxParallelLayers: cfg.MaxParallelLayerDownloads,
	}
	if _, err := images.loadPolicy(nil); err != nil {
		return nil, err
	}

	images.registryPath, images.registryDropIns = images.registryPaths(cfg.SystemContext)

	if _, err := images.registries.Load(
		ctx,
		images.registryPath,
		images.registryDropIns,
	); err != nil {
		return nil, err
	}

	paths := cfg.NativeStore

	store, err := native.OpenRuntimeWithAdditional(
		paths.Root,
		paths.RunRoot,
		paths.ImageStore,
		paths.AdditionalStores,
	)
	if err != nil {
		return nil, err
	}

	if checkOverlay {
		if err := store.ProbeWritableOverlay(); err != nil {
			return nil, errors.Join(err, store.Close())
		}
	}

	if err := store.ConfigureArtifactStores(cfg.AdditionalArtifactStores); err != nil {
		return nil, errors.Join(err, store.Close())
	}

	images.store = store

	images.UpdatePinnedImagesList(append(slices.Clone(cfg.PinnedImages), cfg.PauseImage))

	rootfs := &nativeRootfs{images: images, store: store}
	if err := store.ProbeIDMappedRootfs(); err != nil {
		log.Debugf(ctx, "ID-mapped native overlay unavailable: %v", err)
	} else {
		rootfs.idmapped = true
	}

	return &NativeServices{Images: images, Rootfs: rootfs}, nil
}

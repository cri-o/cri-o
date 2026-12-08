//go:build !linux

package storage

import (
	"context"
	"errors"

	"go.podman.io/image/v5/types"

	"github.com/cri-o/cri-o/pkg/config"
)

func ReloadNativeRegistryConfig(
	context.Context,
	ImageServer,
	*types.SystemContext,
) error {
	return nil
}

func NativeRegistryReloadError(ImageServer, *types.SystemContext) string { return "" }

func NativePolicyReloadError(ImageServer, *types.SystemContext) string { return "" }

func NewNativeServices(context.Context, *config.Config) (*NativeServices, error) {
	return nil, errors.New("native storage is only supported on Linux")
}

func NativeImageForUse(
	context.Context,
	ImageServer,
	string,
	string,
	StorageImageID,
) (*ImageResult, error) {
	return nil, errors.New("native storage is only supported on Linux")
}

func ImageServerForRuntimePull(service ImageServer, _ string) ImageServer { return service }

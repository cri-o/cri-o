package lib

import (
	"context"
	"os"
	"path/filepath"

	"github.com/cri-o/cri-o/internal/storage"
)

func (c *ContainerServer) NativeRootfs() storage.NativeRootfs {
	if c == nil {
		return nil
	}

	return c.nativeRootfs
}

func (c *ContainerServer) StorageRoot() string {
	if c.nativeRootfs != nil {
		return c.config.NativeStore.Root
	}

	return c.store.GraphRoot()
}

func (c *ContainerServer) CollectStartupGarbage() error {
	if c.nativeRootfs != nil {
		// Native storage collects unreferenced data while opening the store.
		return nil
	}

	return c.store.GarbageCollect()
}

// StoredContainers returns the persistent records used for daemon restore.
func (c *ContainerServer) StoredContainers() ([]storage.StoredContainer, error) {
	if c.nativeRootfs != nil {
		return c.nativeRootfs.Records()
	}

	containers, err := c.store.Containers()

	records := make([]storage.StoredContainer, 0, len(containers))
	for i := range containers {
		ctr := &containers[i]
		records = append(
			records,
			storage.StoredContainer{ID: ctr.ID, Names: ctr.Names, ImageID: ctr.ImageID},
		)
	}

	return records, err
}

func (c *ContainerServer) DeleteStoredContainer(ctx context.Context, id, name string) error {
	if c.nativeRootfs != nil {
		return c.nativeRootfs.DeleteContainer(ctx, id)
	}

	if name == "" {
		name = id
	}

	return c.store.DeleteContainer(name)
}

func (c *ContainerServer) storedContainerSpec(id string) ([]byte, error) {
	const spec = "config.json"

	if c.nativeRootfs != nil {
		dir, err := c.nativeRootfs.GetWorkDir(id)
		if err != nil {
			return nil, err
		}

		return os.ReadFile(filepath.Join(dir, spec))
	}

	return c.store.FromContainerDirectory(id, spec)
}

func (c *ContainerServer) storedContainerDir(id string) (string, error) {
	if c.nativeRootfs != nil {
		return c.nativeRootfs.GetWorkDir(id)
	}

	return c.store.ContainerDirectory(id)
}

func (c *ContainerServer) storedContainerRunDir(id string) (string, error) {
	if c.nativeRootfs != nil {
		return c.nativeRootfs.GetRunDir(id)
	}

	return c.store.ContainerRunDirectory(id)
}

func (c *ContainerServer) WritableLayerUsage(id string) (bytes, inodes uint64, err error) {
	if c.nativeRootfs != nil {
		return c.nativeRootfs.WritableLayerUsage(id)
	}

	return storage.LegacyWritableLayerUsage(c.store, id)
}

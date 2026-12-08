package storage

import (
	"fmt"

	cstorage "go.podman.io/storage"
)

func LegacyWritableLayerUsage(store cstorage.Store, id string) (bytes, inodes uint64, _ error) {
	driver, err := store.GraphDriver()
	if err != nil {
		return 0, 0, fmt.Errorf(
			"unable to get graph driver for disk usage for container %s: %w",
			id,
			err,
		)
	}

	container, err := store.Container(id)
	if err != nil {
		return 0, 0, fmt.Errorf(
			"unable to get storage container for disk usage for container %s: %w",
			id,
			err,
		)
	}

	usage, err := driver.ReadWriteDiskUsage(container.LayerID)
	if err != nil {
		return 0, 0, fmt.Errorf("unable to get disk usage for container %s: %w", id, err)
	}

	return uint64(usage.Size), uint64(usage.InodeCount), nil
}

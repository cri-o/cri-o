package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	json "github.com/json-iterator/go"
	"github.com/sirupsen/logrus"
	"go.podman.io/storage"

	"github.com/cri-o/cri-o/internal/log"
)

// ImageVolumeMountOptions returns the options used to mount image volumes.
func ImageVolumeMountOptions() []string {
	return []string{"ro", "nodev", "nosuid", "noexec"}
}

// imageVolumeName returns the name of the image volume with the provided index
// for a container. The consecutive names are the only link from a container to
// its image volumes, which allows finding them without tracking any state.
func imageVolumeName(containerID string, index int) string {
	return fmt.Sprintf("%s-image-volume-%d", containerID, index)
}

// imageVolumes returns the image volumes of a container in creation order.
func (r *runtimeService) imageVolumes(containerID string) ([]*storage.Container, error) {
	store := r.storageImageServer.GetStore()
	volumes := []*storage.Container{}

	for {
		volume, err := store.Container(imageVolumeName(containerID, len(volumes)))
		if errors.Is(err, storage.ErrContainerUnknown) {
			return volumes, nil
		}

		if err != nil {
			return nil, err
		}

		volumes = append(volumes, volume)
	}
}

func (r *runtimeService) CreateImageVolume(
	podName, podID, containerID string,
	imageID StorageImageID,
	idMappingsOptions *storage.IDMappingOptions,
	mountLabel string,
) (mountPoint string, retErr error) {
	if podName == "" || podID == "" {
		return "", ErrInvalidPodName
	}

	if containerID == "" {
		return "", ErrInvalidContainerID
	}

	volumes, err := r.imageVolumes(containerID)
	if err != nil {
		return "", fmt.Errorf("get image volumes of container %s: %w", containerID, err)
	}

	name := imageVolumeName(containerID, len(volumes))

	mdata, err := json.Marshal(&RuntimeContainerMetadata{
		PodName:       podName,
		PodID:         podID,
		ImageID:       imageID.IDStringForOutOfProcessConsumptionOnly(),
		ContainerName: name,
		MetadataName:  name,
		MountLabel:    mountLabel,
		CreatedAt:     time.Now().Unix(),
		ImageVolumeOf: containerID,
	})
	if err != nil {
		return "", err
	}

	coptions := storage.ContainerOptions{
		// The mount label of the container gets applied on mount, so there
		// is no need to allocate another one for the layer.
		LabelOpts: []string{"disable"},
		// Explicit options replace the mount options of the storage
		// configuration, which is fine for a read-only mount.
		MountOpts: ImageVolumeMountOptions(),
		Volatile:  true,
	}
	if idMappingsOptions != nil {
		coptions.IDMappingOptions = *idMappingsOptions
	}

	store := r.storageImageServer.GetStore()

	volume, err := store.CreateContainer(
		"",
		[]string{name},
		imageID.privateID,
		"",
		string(mdata),
		&coptions,
	)
	if err != nil {
		return "", fmt.Errorf("create image volume %s: %w", name, err)
	}

	defer func() {
		if retErr != nil {
			if err := r.deleteContainer(r.ctx, volume); err != nil {
				logrus.Warnf("Failed to delete partially-created image volume %q: %v", name, err)
			}
		}
	}()

	mountPoint, err = store.Mount(volume.ID, mountLabel)
	if err != nil {
		return "", fmt.Errorf("mount image volume %s: %w", name, err)
	}

	logrus.Debugf("Mounted image volume %q at %q", name, mountPoint)

	return mountPoint, nil
}

// unmountImageVolumes unmounts all image volumes of a container. Failures are
// not fatal because deleting the container unmounts the image volumes as well.
func (r *runtimeService) unmountImageVolumes(ctx context.Context, containerID string) {
	volumes, err := r.imageVolumes(containerID)
	if err != nil {
		log.Warnf(ctx, "Failed to get image volumes of container %s: %v", containerID, err)

		return
	}

	for _, volume := range volumes {
		if _, err := r.storageImageServer.GetStore().Unmount(volume.ID, true); err != nil {
			log.Warnf(ctx, "Failed to unmount image volume %s: %v", volume.ID, err)

			continue
		}

		log.Debugf(ctx, "Unmounted image volume %s", volume.ID)
	}
}

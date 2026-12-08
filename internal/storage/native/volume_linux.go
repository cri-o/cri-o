package native

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
)

const volumesDirectory = "volumes"

type imageVolume struct {
	Image       oci.Descriptor `json:"image"`
	ImageID     digest.Digest  `json:"imageID"`
	ImageOrigin string         `json:"imageOrigin,omitempty"`
	MountLabel  string         `json:"mountLabel,omitempty"`
}

// MountImageVolume mounts the inspected image in the container's state
// directory. Its durable lease is published before the mount becomes visible.
func (s *Store) MountImageVolume(
	ctx context.Context,
	id string,
	image *Image,
	mountLabel string,
) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return "", err
	}

	if image != nil && image.MetadataOnly() {
		return "", errors.New("metadata-only VM images cannot serve as volumes")
	}

	record, err := s.container(id)
	if err != nil {
		return "", err
	}

	published, err := s.publishedImage(image)
	if err != nil {
		return "", err
	}

	for i := range record.Volumes {
		volume := &record.Volumes[i]
		if volume.Image.Digest != published.Descriptor.Digest {
			continue
		}

		if volume.MountLabel != mountLabel {
			return "", fmt.Errorf(
				"native image volume %s has a different mount label",
				volume.Image.Digest,
			)
		}

		mountedImage, err := s.loadImageAt(volume.ImageOrigin, &volume.Image)
		if err != nil {
			return "", err
		}

		return s.mountVolume(id, mountedImage, mountLabel, record.Mappings)
	}

	prior := record.Volumes
	record.Volumes = append(record.Volumes, imageVolume{
		Image:       published.Descriptor,
		ImageID:     published.ID(),
		ImageOrigin: published.origin,
		MountLabel:  mountLabel,
	})

	path := filepath.Join(containersDirectory, id, containerMetadata)
	if err := writeJSON(s.state.root, path, record); err != nil {
		return "", err
	}

	mountPoint, err := s.mountVolume(id, published, mountLabel, record.Mappings)
	if err != nil {
		mountPath, pathErr := s.volumePath(id, published.Descriptor.Digest)
		if pathErr != nil {
			return "", errors.Join(err, pathErr)
		}

		if unmountErr := unmountOverlay(mountPath); unmountErr != nil {
			return "", errors.Join(err, unmountErr)
		}

		record.Volumes = prior

		return "", errors.Join(err, writeJSON(s.state.root, path, record))
	}

	return mountPoint, nil
}

func (s *Store) mountContainerVolumes(record *Container) ([]string, error) {
	var newMounts []string

	for i := range record.Volumes {
		volume := &record.Volumes[i]

		image, err := s.loadImageAt(volume.ImageOrigin, &volume.Image)
		if err != nil {
			return newMounts, err
		}

		path, err := s.volumePath(record.ID, volume.Image.Digest)
		if err != nil {
			return newMounts, err
		}

		mounted, err := mountedOverlay(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return newMounts, err
		}

		if !mounted {
			newMounts = append(newMounts, path)
		}

		if _, err := s.mountVolume(
			record.ID,
			image,
			volume.MountLabel,
			record.Mappings,
		); err != nil {
			return newMounts, err
		}
	}

	return newMounts, nil
}

func (s *Store) mountVolume(
	id string,
	image *Image,
	mountLabel string,
	mappings *IDMappings,
) (string, error) {
	path, err := s.volumePath(id, image.Descriptor.Digest)
	if err != nil {
		return "", err
	}

	relative := filepath.Join(
		containersDirectory,
		id,
		volumesDirectory,
		image.Descriptor.Digest.Encoded(),
	)
	if err := s.state.root.MkdirAll(relative, 0o755); err != nil {
		return "", err
	}

	mounted, err := mountedOverlay(path)
	if err != nil {
		return "", err
	}

	if mounted {
		var stat unix.Statfs_t
		if err := unix.Statfs(path, &stat); err != nil {
			return "", err
		}

		const required = unix.ST_RDONLY | unix.ST_NOSUID | unix.ST_NODEV | unix.ST_NOEXEC
		if stat.Flags&required != required {
			return "", fmt.Errorf("unexpected mount flags on native volume %s", path)
		}

		return path, nil
	}

	lowers, err := s.lowerDirs(image)
	if err != nil {
		return "", err
	}

	if len(lowers) == 0 {
		lowers = []string{filepath.Join(s.containerPath(id), lowerDirectory)}
	}

	if len(lowers) == 1 {
		// Lower-only OverlayFS requires at least two lower directories.
		empty := filepath.Join(containersDirectory, id, volumesDirectory, ".lower")
		if err := s.state.root.MkdirAll(empty, 0o755); err != nil {
			return "", err
		}

		lowers = append(lowers, filepath.Join(s.state.root.Name(), empty))
	}

	if err := s.mountMappedOverlay(path, lowers, mountLabel, "", mappings); err != nil {
		return "", fmt.Errorf("mount native image volume for %s: %w", id, err)
	}

	return path, nil
}

func (s *Store) volumePath(id string, image digest.Digest) (string, error) {
	if err := validateDigest(image); err != nil {
		return "", err
	}

	return filepath.Join(s.containerPath(id), volumesDirectory, image.Encoded()), nil
}

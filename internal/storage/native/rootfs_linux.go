package native

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"

	"github.com/moby/sys/mountinfo"
	digest "github.com/opencontainers/go-digest"
	"github.com/sirupsen/logrus"
	"golang.org/x/sys/unix"
)

const (
	diffDirectory   = "diff"
	workDirectory   = "work"
	mergedDirectory = "merged"
	lowerDirectory  = "lower"
)

// MountContainer makes the root filesystem available at containers/ID/merged.
func (s *Store) MountContainer(id, mountLabel string) (_ string, retErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	record, err := s.container(id)
	if err != nil {
		return "", err
	}

	newMounts, err := s.mountContainerVolumes(record)

	defer func() {
		if retErr != nil {
			for _, newMount := range slices.Backward(newMounts) {
				retErr = errors.Join(retErr, unmountOverlay(newMount))
			}
		}
	}()

	if err != nil {
		return "", err
	}

	dir := s.containerPath(id)
	merged := filepath.Join(dir, mergedDirectory)

	mounted, err := mountedOverlay(merged)
	if err != nil {
		return "", err
	}

	if mounted {
		return merged, nil
	}

	image, err := s.loadImageAt(record.ImageOrigin, &record.Image)
	if err != nil {
		return "", err
	}

	lowers, err := s.lowerDirs(image)
	if err != nil {
		return "", err
	}

	if len(lowers) == 0 {
		lowers = []string{filepath.Join(dir, lowerDirectory)}
	}

	if err := s.mountMappedOverlay(merged, lowers, mountLabel, dir, record.Mappings); err != nil {
		return "", fmt.Errorf("mount native rootfs for %s: %w", id, err)
	}

	return merged, nil
}

func (s *Store) containerPath(id string) string {
	return filepath.Join(s.state.root.Name(), containersDirectory, id)
}

func mountedOverlay(path string) (bool, error) {
	mounted, err := mountinfo.Mounted(path)
	if err != nil || !mounted {
		return mounted, err
	}

	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return false, err
	}

	if stat.Type != unix.OVERLAYFS_SUPER_MAGIC {
		return false, fmt.Errorf("unexpected filesystem mounted at %s", path)
	}

	return true, nil
}

// UnmountSandboxShm removes the known tmpfs of a stopped sandbox whose
// OCI configuration could not be restored.
func (s *Store) UnmountSandboxShm(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := validContainerID(id); err != nil {
		return err
	}

	if s.run == nil {
		return nil
	}

	base, err := filepath.EvalSymlinks(s.run.Name())
	if err != nil {
		return err
	}

	return UnmountSandboxShmMount(filepath.Join(base, containersDirectory, id, "shm"))
}

// UnmountSandboxShmMount unmounts only the expected tmpfs at a sandbox's shm path.
func UnmountSandboxShmMount(path string) error {
	mounts, err := mountinfo.GetMounts(mountinfo.PrefixFilter(path))
	if err != nil || len(mounts) == 0 {
		return err
	}

	if len(mounts) != 1 || mounts[0].Mountpoint != path || mounts[0].FSType != "tmpfs" {
		return fmt.Errorf("unexpected mount at native sandbox shared memory path %s", path)
	}

	if err := unix.Unmount(path, 0); err != nil {
		return fmt.Errorf("unmount native sandbox shared memory: %w", err)
	}

	return nil
}

func (s *Store) lowerDirs(image *Image) ([]string, error) {
	if image.MetadataOnly() {
		return nil, nil
	}

	root, err := s.imageRoot(image.origin)
	if err != nil {
		return nil, err
	}

	lowers := make([]string, len(image.Config.RootFS.DiffIDs))

	var parent digest.Digest

	for i, diffID := range image.Config.RootFS.DiffIDs {
		if err := validateDigest(diffID); err != nil {
			return nil, err
		}

		chain := nextChain(parent, diffID)
		layerDir := filepath.Join(layersDirectory, chain.Encoded())

		if err := checkLayerIn(root, layerDir, diffID, parent); err != nil {
			return nil, fmt.Errorf("check lowerdir %s: %w", chain, err)
		}

		lowers[len(lowers)-i-1] = filepath.Join(root.Name(), layerDir, diffDirectory)
		parent = chain
	}

	return lowers, nil
}

func mountOverlay(targetPath string, lowers []string, mountLabel, writableDir string) error {
	fd, err := unix.Fsopen("overlay", unix.FSOPEN_CLOEXEC)
	if errors.Is(err, unix.ENOSYS) {
		return mountOverlayLegacy(targetPath, lowers, mountLabel, writableDir)
	}

	if err != nil {
		return err
	}

	defer unix.Close(fd)

	if err := configureLowerDirs(fd, lowers); err != nil {
		if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) ||
			errors.Is(err, unix.ENAMETOOLONG) {
			return mountOverlayLegacy(targetPath, lowers, mountLabel, writableDir)
		}

		return fmt.Errorf("configure overlay lowerdir: %w", err)
	}

	attrs := unix.MOUNT_ATTR_RDONLY | unix.MOUNT_ATTR_NOSUID |
		unix.MOUNT_ATTR_NODEV | unix.MOUNT_ATTR_NOEXEC

	if writableDir != "" {
		attrs = unix.MOUNT_ATTR_NODEV

		if err := unix.FsconfigSetString(
			fd,
			"upperdir",
			filepath.Join(writableDir, diffDirectory),
		); err != nil {
			return fmt.Errorf("configure overlay upperdir: %w", err)
		}

		if err := unix.FsconfigSetString(
			fd,
			"workdir",
			filepath.Join(writableDir, workDirectory),
		); err != nil {
			return fmt.Errorf("configure overlay workdir: %w", err)
		}
	}

	if mountLabel != "" {
		if err := unix.FsconfigSetString(fd, "context", mountLabel); err != nil {
			return fmt.Errorf("configure overlay mount label: %w", err)
		}
	}

	if err := unix.FsconfigCreate(fd); err != nil {
		return fmt.Errorf("create overlay filesystem: %w", err)
	}

	mount, err := unix.Fsmount(fd, unix.FSMOUNT_CLOEXEC, attrs)
	if err != nil {
		return err
	}
	defer unix.Close(mount)

	target, err := unix.Open(
		targetPath,
		unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC,
		0,
	)
	if err != nil {
		return err
	}
	defer unix.Close(target)

	return unix.MoveMount(
		mount,
		"",
		target,
		"",
		unix.MOVE_MOUNT_F_EMPTY_PATH|unix.MOVE_MOUNT_T_EMPTY_PATH,
	)
}

func configureLowerDirs(fd int, lowers []string) error {
	for _, lower := range lowers {
		if err := unix.FsconfigSetString(fd, "lowerdir+", lower); err != nil {
			return err
		}
	}

	return nil
}

// UnmountContainer releases the overlay mount and keeps its writable state.
func (s *Store) UnmountContainer(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	record, err := s.container(id)
	if err != nil {
		return err
	}

	return s.unmountContainer(record)
}

func unmountOverlay(path string) error {
	mounted, err := mountedOverlay(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil || !mounted {
		return err
	}

	return unix.Unmount(path, 0)
}

func (s *Store) unmountContainer(record *Container) error {
	for i := range record.Volumes {
		mountPath, err := s.volumePath(record.ID, record.Volumes[i].Image.Digest)
		if err != nil {
			return err
		}

		if err := unmountOverlay(mountPath); err != nil {
			return err
		}
	}

	return unmountOverlay(filepath.Join(s.containerPath(record.ID), mergedDirectory))
}

// DeleteContainer drops the overlay and releases the stored image reference.
func (s *Store) DeleteContainer(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := validContainerID(id); err != nil {
		return err
	}

	path := filepath.Join(containersDirectory, id)
	pending := filepath.Join(containersDirectory, deletingContainer+id)

	record, err := s.container(id)
	if err != nil {
		if !errors.Is(err, ErrContainerUnknown) {
			return err
		}

		if _, statErr := s.state.root.Lstat(pending); statErr != nil {
			if errors.Is(statErr, fs.ErrNotExist) {
				return err
			}

			return statErr
		}
	} else if err := s.stageContainerDeletion(record, path, pending); err != nil {
		return err
	}

	dir, err := s.state.root.Open(containersDirectory)
	if err != nil {
		return err
	}

	// The record must stay unpublished after a crash before its image
	// can be reclaimed as a result of removing the reference.
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return err
	}

	if err := s.state.root.RemoveAll(pending); err != nil {
		return err
	}

	if err := s.collectGarbage(); err != nil {
		// Deletion is durable. A later collection can retry retained objects.
		logrus.WithError(err).
			WithField("container", id).
			Warn("Collecting native storage after container removal")
	}

	return nil
}

func (s *Store) stageContainerDeletion(record *Container, path, pending string) error {
	if err := s.unmountContainer(record); err != nil {
		return err
	}

	if s.run != nil {
		if err := s.run.RemoveAll(path); err != nil {
			return err
		}
	}

	return s.state.root.Rename(path, pending)
}

// WritableLayerUsage reports the disk blocks and distinct inodes of the upper directory.
func (s *Store) WritableLayerUsage(id string) (bytes, inodes uint64, _ error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if _, err := s.container(id); err != nil {
		return 0, 0, err
	}

	return diskUsage(filepath.Join(s.state.root.Name(), containersDirectory, id, diffDirectory))
}

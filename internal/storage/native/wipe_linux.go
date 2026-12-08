package native

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/moby/sys/mountinfo"
	"golang.org/x/sys/unix"
)

func (s *Store) lockWipeRunRoot(path string) (*rootLock, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) == "/" {
		return nil, fmt.Errorf("invalid native runroot %q", path)
	}

	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}

	for _, root := range []*os.Root{s.state.root, s.root} {
		if err := separateRoots(root.Name(), path); err != nil {
			return nil, err
		}
	}

	return lockRoot(path, true)
}

func (s *Store) verifyWipeContainers(run *rootLock) error {
	roots := []*os.Root{s.state.root}

	var runRoot *os.Root
	if run != nil {
		runRoot = run.root
		roots = append(roots, runRoot)
	}

	containers := make(map[string]bool)

	for _, root := range roots {
		entries, err := fs.ReadDir(root.FS(), containersDirectory)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return err
		}

		for _, entry := range entries {
			if entry.IsDir() && validContainerID(entry.Name()) == nil {
				containers[entry.Name()] = true
			}
		}
	}

	for id := range containers {
		if err := checkContainerStopped(id, s.state.root, runRoot); err != nil {
			return fmt.Errorf("cannot wipe native container %s: %w", id, err)
		}
	}

	return nil
}

func mountsBelow(root *os.Root, path string) ([]*mountinfo.Info, error) {
	base, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return nil, err
	}

	return mountinfo.GetMounts(mountinfo.PrefixFilter(filepath.Join(base, path)))
}

func rejectMountsBelow(root *os.Root, path string) error {
	mounts, err := mountsBelow(root, path)
	if err != nil {
		return err
	}

	if len(mounts) != 0 {
		return fmt.Errorf("unexpected mount in native storage at %s", mounts[0].Mountpoint)
	}

	return nil
}

func (s *Store) wipeContainers(run *rootLock) error {
	mounts, err := containerWipeMounts(s.state.root, false)
	if err != nil {
		return err
	}

	if run != nil {
		runMounts, err := containerWipeMounts(run.root, true)
		if err != nil {
			return err
		}

		mounts = append(mounts, runMounts...)
	}

	for _, mount := range mounts {
		if err := unix.Unmount(mount, 0); err != nil && !errors.Is(err, unix.EINVAL) {
			return fmt.Errorf("unmount native container path %s: %w", mount, err)
		}
	}

	if run != nil {
		if err := run.root.RemoveAll(containersDirectory); err != nil {
			return err
		}
	}

	if err := s.state.root.RemoveAll(containersDirectory); err != nil {
		return err
	}

	return unix.Syncfs(int(s.state.file.Fd()))
}

func containerWipeMounts(root *os.Root, volatile bool) ([]string, error) {
	base, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return nil, err
	}

	base = filepath.Join(base, containersDirectory)

	mounts, err := mountinfo.GetMounts(mountinfo.PrefixFilter(base))
	if err != nil {
		return nil, err
	}

	result := make([]string, 0, len(mounts))
	for _, mount := range mounts {
		relative, err := filepath.Rel(base, mount.Mountpoint)
		if err != nil {
			return nil, err
		}

		parts := strings.Split(relative, string(filepath.Separator))

		if !isContainerWipeMount(parts, mount.FSType, volatile) {
			return nil, fmt.Errorf("cannot wipe unexpected mount at %s", mount.Mountpoint)
		}

		result = append(result, mount.Mountpoint)
	}

	return result, nil
}

func isContainerWipeMount(parts []string, filesystem string, volatile bool) bool {
	if !volatile && len(parts) == 2 && parts[1] == mergedDirectory &&
		isCreatingContainerOverlay(parts[0], filesystem) {
		return true
	}

	if validContainerID(parts[0]) != nil {
		return false
	}

	if volatile {
		return filesystem == "tmpfs" && len(parts) == 2 && parts[1] == "shm"
	}

	return filesystem == "overlay" && (len(parts) == 2 && parts[1] == mergedDirectory ||
		len(parts) == 3 && parts[1] == volumesDirectory && validContainerID(parts[2]) == nil)
}

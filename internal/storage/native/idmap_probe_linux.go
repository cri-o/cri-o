package native

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/moby/sys/user"
	"golang.org/x/sys/unix"
)

// ProbeIDMappedRootfs checks ID mapping and copy-up on the configured image
// and state filesystems before the runtime advertises user namespace support.
func (s *Store) ProbeIDMappedRootfs() (retErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	const (
		probeFile = "owner"
		rootID    = 100000
	)

	mappings := &IDMappings{
		UID: []user.IDMap{{ID: 0, ParentID: rootID, Count: 65536}},
		GID: []user.IDMap{{ID: 0, ParentID: rootID, Count: 65536}},
	}

	image, err := s.createStaging()
	if err != nil {
		return err
	}

	defer func() { retErr = errors.Join(retErr, closeStaging(image)) }()

	if err := image.Mkdir(lowerDirectory, 0o755); err != nil {
		return err
	}

	if err := image.WriteFile(
		filepath.Join(lowerDirectory, probeFile),
		[]byte("lower"),
		0o644,
	); err != nil {
		return err
	}

	probe, err := os.MkdirTemp(
		filepath.Join(s.state.root.Name(), containersDirectory),
		creatingContainer,
	)
	if err != nil {
		return err
	}

	defer func() {
		path := filepath.Join(containersDirectory, filepath.Base(probe))
		retErr = errors.Join(retErr, s.removeContainerStaging(path))
	}()

	state, err := os.OpenRoot(probe)
	if err != nil {
		return err
	}
	defer state.Close()

	for _, directory := range []string{diffDirectory, workDirectory, mergedDirectory} {
		if err := state.Mkdir(directory, 0o755); err != nil {
			return err
		}
	}

	if err := chownWritableDirs(state, mappings); err != nil {
		return err
	}

	target := filepath.Join(probe, mergedDirectory)
	if err := s.mountMappedOverlay(
		target,
		[]string{filepath.Join(image.Name(), lowerDirectory)},
		"",
		probe,
		mappings,
	); err != nil {
		return err
	}

	source := filepath.Join(target, probeFile)
	if err := checkOwner(source, rootID); err != nil {
		return err
	}

	if err := os.WriteFile(source, []byte("copy-up"), 0o644); err != nil {
		return err
	}

	if err := checkOwner(filepath.Join(probe, diffDirectory, probeFile), rootID); err != nil {
		return err
	}

	return s.probeAdditionalIDMap(mappings)
}

func (s *Store) probeAdditionalIDMap(mappings *IDMappings) (retErr error) {
	if len(s.additional) == 0 {
		return nil
	}

	ns, err := openUserNamespace(mappings)
	if err != nil {
		return err
	}
	defer ns.Close()

	staging, err := os.MkdirTemp(filepath.Join(s.root.Name(), stagingDirectory), mappedMountPrefix)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, clearMappedMounts(staging)) }()

	target := filepath.Join(staging, "lower")
	if err := os.Mkdir(target, 0o700); err != nil {
		return err
	}

	devices := make(map[uint64]bool)

	for _, store := range s.additional {
		base := filepath.Join(store.root.Name(), layersDirectory)

		entries, err := os.ReadDir(base)
		if err != nil {
			return err
		}

		paths := make([]string, 0, len(entries)+1)
		for _, entry := range entries {
			if entry.IsDir() {
				paths = append(paths, filepath.Join(base, entry.Name(), diffDirectory))
			}
		}

		if len(paths) == 0 {
			paths = append(paths, base)
		}

		for _, path := range paths {
			var stat unix.Stat_t
			if err := unix.Lstat(path, &stat); err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}

				return err
			}

			if stat.Mode&unix.S_IFMT != unix.S_IFDIR || devices[stat.Dev] {
				continue
			}

			if err := mapLowerDir(path, target, ns); err != nil {
				return fmt.Errorf("probe ID mapping for additional image store %s: %w", path, err)
			}

			if err := unix.Unmount(target, 0); err != nil {
				return err
			}

			devices[stat.Dev] = true
		}
	}

	return nil
}

func checkOwner(path string, id uint32) error {
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil {
		return err
	}

	if stat.Uid != id || stat.Gid != id {
		return fmt.Errorf("ID-mapped overlay file %s has ownership %d:%d, expected %d:%d",
			path, stat.Uid, stat.Gid, id, id)
	}

	return nil
}

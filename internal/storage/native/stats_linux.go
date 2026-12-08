package native

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// FilesystemUsage reports usage attributable to a store on the identified filesystem.
type FilesystemUsage struct {
	Path   string
	Bytes  uint64
	Inodes uint64
}

// FilesystemUsage returns image and writable-layer usage. A shared filesystem
// reports the same combined usage for images and containers.
func (s *Store) FilesystemUsage() (imageFS, containerFS FilesystemUsage, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	layers, err := s.immutableLayerUsage()
	if err != nil {
		return FilesystemUsage{}, FilesystemUsage{}, err
	}

	records, err := s.containers()
	if err != nil {
		return FilesystemUsage{}, FilesystemUsage{}, err
	}

	// Walking only the upperdirs excludes merged mounts, which expose image
	// contents again and can contain other filesystems mounted by containers.
	containerPaths := make([]string, 0, len(records))
	for _, record := range records {
		containerPaths = append(containerPaths, filepath.Join(
			s.state.root.Name(), containersDirectory, record.ID, diffDirectory,
		))
	}

	imageFS, err = usageFor(
		s.root.Name(),
		[]string{filepath.Join(s.root.Name(), filepath.Dir(indexPath))},
	)
	if err != nil {
		return FilesystemUsage{}, FilesystemUsage{}, err
	}

	containerFS, err = usageFor(s.state.root.Name(), containerPaths)
	if err != nil {
		return FilesystemUsage{}, FilesystemUsage{}, err
	}

	imageFS.Bytes += layers.Bytes
	imageFS.Inodes += layers.Inodes

	if s.image == nil {
		imageFS.Bytes += containerFS.Bytes
		imageFS.Inodes += containerFS.Inodes

		return imageFS, imageFS, nil
	}

	return imageFS, containerFS, nil
}

// Published layer trees are immutable. Count writable data and the changing
// metadata tree on demand, while reusing the unpacked layer totals.
// The caller holds at least the store read lock.
func (s *Store) immutableLayerUsage() (FilesystemUsage, error) {
	if cached := s.cachedLayerUsage.Load(); cached != nil {
		return *cached, nil
	}

	root := s.root.Name()

	usage, err := usageFor(root, []string{filepath.Join(root, layersDirectory)})
	if err != nil {
		return FilesystemUsage{}, err
	}

	s.cachedLayerUsage.Store(&usage)

	return usage, nil
}

func usageFor(root string, paths []string) (FilesystemUsage, error) {
	bytes, inodes, err := diskUsage(paths...)
	if err != nil {
		return FilesystemUsage{}, fmt.Errorf("measure native storage on %s: %w", root, err)
	}

	return FilesystemUsage{Path: root, Bytes: bytes, Inodes: inodes}, nil
}

func diskUsage(roots ...string) (bytes, inodes uint64, _ error) {
	type inode struct{ device, number uint64 }

	seen := make(map[inode]struct{})

	account := func(stat *unix.Stat_t) bool {
		id := inode{device: stat.Dev, number: stat.Ino}
		if _, ok := seen[id]; ok {
			return false
		}

		seen[id] = struct{}{}
		bytes += uint64(stat.Blocks) * 512
		inodes++

		return true
	}

	for _, root := range roots {
		const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

		fd, err := unix.Open(root, flags, 0)
		if err != nil {
			return 0, 0, fmt.Errorf("open usage root %s: %w", root, err)
		}

		dir := os.NewFile(uintptr(fd), root)
		if err := errors.Join(walkUsageDirectory(dir, account), dir.Close()); err != nil {
			return 0, 0, err
		}
	}

	return bytes, inodes, nil
}

func walkUsageDirectory(dir *os.File, account func(*unix.Stat_t) bool) error {
	var stat unix.Stat_t

	fd := int(dir.Fd())
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}

	if !account(&stat) {
		return nil
	}

	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		name := entry.Name()
		if err := unix.Fstatat(fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
				continue
			}

			return err
		}

		if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
			account(&stat)

			continue
		}

		childFD, err := unix.Openat(
			fd,
			name,
			unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC,
			0,
		)
		if err != nil {
			// A concurrent replacement can make the entry disappear or turn it into a symlink.
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) ||
				errors.Is(err, unix.ELOOP) {
				continue
			}

			return err
		}

		child := os.NewFile(uintptr(childFD), name)
		if err := errors.Join(walkUsageDirectory(child, account), child.Close()); err != nil {
			return err
		}
	}

	return nil
}

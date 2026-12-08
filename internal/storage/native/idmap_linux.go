package native

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/moby/sys/mountinfo"
	"github.com/moby/sys/reexec"
	"github.com/moby/sys/user"
	"golang.org/x/sys/unix"
)

const (
	mappedMountPrefix  = "idmap-"
	userNamespaceChild = "crio-native-userns"
)

// IDMappings are the user namespace mappings supplied for a pod.
type IDMappings struct {
	UID []user.IDMap `json:"uid"`
	GID []user.IDMap `json:"gid"`
}

func init() { //nolint:gochecknoinits // The reexec handler must be registered before main.
	reexec.Register(userNamespaceChild, func() {
		// Hold the namespace until the parent acquires a descriptor for it.
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			os.Exit(1)
		}
	})
}

func (m *IDMappings) rootIDs() (uid, gid int, err error) {
	uid, err = mappedRoot(m.UID)
	if err != nil {
		return 0, 0, fmt.Errorf("UID map: %w", err)
	}

	gid, err = mappedRoot(m.GID)
	if err != nil {
		return 0, 0, fmt.Errorf("GID map: %w", err)
	}

	return uid, gid, nil
}

func mappedRoot(mappings []user.IDMap) (int, error) {
	root, rootSeen := 0, false

	const maxKernelID = min(math.MaxInt, math.MaxUint32-1)
	for _, mapping := range mappings {
		// Kernel ID -1 is reserved, and host ID 0 must stay unmapped.
		if mapping.ID < 0 || mapping.ParentID <= 0 ||
			mapping.Count <= 0 || mapping.ID > maxKernelID ||
			mapping.ParentID > maxKernelID ||
			mapping.Count-1 > min(maxKernelID-mapping.ID, maxKernelID-mapping.ParentID) {
			return 0, fmt.Errorf("invalid ID mapping %+v", mapping)
		}

		if mapping.ID == 0 {
			if rootSeen {
				return 0, errors.New("container root is mapped more than once")
			}

			root, rootSeen = int(mapping.ParentID), true
		}
	}

	if !rootSeen {
		return 0, errors.New("container root is unmapped")
	}

	return root, nil
}

func processMappings(mappings []user.IDMap) []syscall.SysProcIDMap {
	out := make([]syscall.SysProcIDMap, len(mappings))
	for i, entry := range mappings {
		out[i] = syscall.SysProcIDMap{
			ContainerID: int(entry.ID),
			HostID:      int(entry.ParentID),
			Size:        int(entry.Count),
		}
	}

	return out
}

func openUserNamespace(mappings *IDMappings) (*os.File, error) {
	if _, _, err := mappings.rootIDs(); err != nil {
		return nil, err
	}

	read, write, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer read.Close()

	cmd := reexec.Command(userNamespaceChild)
	cmd.Stdin = read
	cmd.SysProcAttr.Cloneflags = syscall.CLONE_NEWUSER
	cmd.SysProcAttr.UidMappings = processMappings(mappings.UID)
	cmd.SysProcAttr.GidMappings = processMappings(mappings.GID)

	if err := cmd.Start(); err != nil {
		return nil, errors.Join(err, write.Close())
	}

	ns, openErr := os.Open(fmt.Sprintf("/proc/%d/ns/user", cmd.Process.Pid))

	waitErr := errors.Join(write.Close(), cmd.Wait())
	if openErr != nil {
		return nil, errors.Join(openErr, waitErr)
	}

	if waitErr != nil {
		return nil, errors.Join(waitErr, ns.Close())
	}

	return ns, nil
}

func (s *Store) mountMappedOverlay(
	target string,
	lowers []string,
	label, writable string,
	mappings *IDMappings,
) (retErr error) {
	if mappings == nil {
		return mountOverlay(target, lowers, label, writable)
	}

	ns, err := openUserNamespace(mappings)
	if err != nil {
		return fmt.Errorf("create mount user namespace: %w", err)
	}
	defer ns.Close()

	staging, err := os.MkdirTemp(filepath.Join(s.root.Name(), "staging"), mappedMountPrefix)
	if err != nil {
		return err
	}

	mounted := false

	defer func() {
		err := clearMappedMounts(staging)
		if err != nil && mounted {
			err = errors.Join(err, unmountOverlay(target))
		}

		retErr = errors.Join(retErr, err)
	}()

	mapped := make([]string, len(lowers))
	for i, lower := range lowers {
		path := filepath.Join(staging, strconv.Itoa(i))
		if err := os.Mkdir(path, 0o700); err != nil {
			return err
		}

		if err := mapLowerDir(lower, path, ns); err != nil {
			return fmt.Errorf("mount mapped lower directory %s: %w", lower, err)
		}

		mapped[i] = path
	}

	if err := mountOverlay(target, mapped, label, writable); err != nil {
		return err
	}

	mounted = true

	return nil
}

func mapLowerDir(source, target string, namespace *os.File) error {
	fd, err := unix.OpenTree(unix.AT_FDCWD, source, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
	if err != nil {
		return err
	}
	defer unix.Close(fd)

	attr := unix.MountAttr{
		Attr_set:    unix.MOUNT_ATTR_IDMAP | unix.MOUNT_ATTR_RDONLY,
		Userns_fd:   uint64(namespace.Fd()),
		Propagation: unix.MS_PRIVATE,
	}
	if err := unix.MountSetattr(fd, "", unix.AT_EMPTY_PATH, &attr); err != nil {
		return err
	}

	return unix.MoveMount(fd, "", unix.AT_FDCWD, target, unix.MOVE_MOUNT_F_EMPTY_PATH)
}

func clearMappedMounts(path string) error {
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return err
	}

	path = filepath.Join(parent, filepath.Base(path))

	mounts, err := mountinfo.GetMounts(mountinfo.PrefixFilter(path))
	if err != nil {
		return err
	}

	for _, mount := range mounts {
		if filepath.Dir(mount.Mountpoint) != path {
			return fmt.Errorf("unexpected mount in native ID-map staging at %s", mount.Mountpoint)
		}
	}

	// The overlay holds its own mount references after configuration.
	for _, mount := range mounts {
		if err := unix.Unmount(mount.Mountpoint, unix.MNT_DETACH); err != nil {
			return err
		}
	}

	return os.RemoveAll(path)
}

func (s *Store) clearMappedStaging() error {
	path := filepath.Join(s.root.Name(), stagingDirectory)

	mounts, err := mountsBelow(s.root, stagingDirectory)
	if err != nil {
		return err
	}

	root, err := filepath.EvalSymlinks(s.root.Name())
	if err != nil {
		return err
	}

	staging := filepath.Join(root, stagingDirectory)

	for _, mount := range mounts {
		parent := filepath.Dir(mount.Mountpoint)
		if filepath.Dir(parent) != staging ||
			!strings.HasPrefix(filepath.Base(parent), mappedMountPrefix) {
			return fmt.Errorf("unexpected mount in native staging at %s", mount.Mountpoint)
		}
	}

	entries, err := os.ReadDir(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), mappedMountPrefix) {
			if err := clearMappedMounts(filepath.Join(path, entry.Name())); err != nil {
				return err
			}
		}
	}

	return nil
}

func chownWritableDirs(root *os.Root, mappings *IDMappings) error {
	uid, gid, err := mappings.rootIDs()
	if err != nil {
		return err
	}

	for _, path := range []string{diffDirectory, workDirectory} {
		if err := root.Chown(path, uid, gid); err != nil {
			return err
		}
	}

	return nil
}

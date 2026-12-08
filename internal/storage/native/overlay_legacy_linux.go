package native

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func mountOverlayLegacy(target string, lowers []string, label, writable string) (retErr error) {
	// Older kernels accept only one lowerdir setting. Use the mount syscall
	// and compact names so both individual and aggregate paths fit.
	links, err := os.MkdirTemp(filepath.Dir(target), ".overlay-")
	if err != nil {
		return err
	}

	mounted := false

	defer func() {
		err := os.RemoveAll(links)
		if err != nil && mounted {
			err = errors.Join(err, unmountOverlay(target))
		}

		retErr = errors.Join(retErr, err)
	}()

	names := make([]string, len(lowers))
	for i, lower := range lowers {
		names[i] = strconv.FormatInt(int64(i), 36)
		if err := os.Symlink(lower, filepath.Join(links, names[i])); err != nil {
			return err
		}
	}

	flags := uintptr(unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC)
	options := []string{"lowerdir=" + strings.Join(names, ":")}

	if writable != "" {
		flags = unix.MS_NODEV

		if err := os.Symlink(
			filepath.Join(writable, diffDirectory),
			filepath.Join(links, "upper"),
		); err != nil {
			return err
		}

		if err := os.Symlink(
			filepath.Join(writable, workDirectory),
			filepath.Join(links, "work"),
		); err != nil {
			return err
		}

		options = append(options, "upperdir=upper", "workdir=work")
	}

	if label != "" {
		options = append(options, "context="+strconv.Quote(label))
	}

	fd, err := unix.Open(target, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)

	// Keep the working directory change on a single thread, discarded by the
	// Go runtime on exit after it has unshared its filesystem state.
	done := make(chan error, 1)

	go func() {
		runtime.LockOSThread()

		if err := unix.Unshare(unix.CLONE_FS); err != nil {
			runtime.UnlockOSThread()

			done <- fmt.Errorf("isolate legacy overlay path lookup: %w", err)

			return
		}

		if err := unix.Chdir(links); err != nil {
			done <- err

			return
		}

		mountpoint := "/proc/self/fd/" + strconv.Itoa(fd)
		done <- unix.Mount("overlay", mountpoint, "overlay", flags, strings.Join(options, ","))
	}()

	if err := <-done; err != nil {
		return fmt.Errorf("mount legacy overlay: %w", err)
	}

	mounted = true

	return nil
}

package native

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/moby/sys/reexec"
	"golang.org/x/sys/unix"
)

const overlayProbeChild = "crio-native-overlay-probe"

func init() { //nolint:gochecknoinits // The reexec handler must be registered before main.
	reexec.Register(overlayProbeChild, func() {
		if err := runOverlayProbeChild(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	})
}

func runOverlayProbeChild() error {
	if len(os.Args) != 3 {
		return errors.New("native overlay probe requires lower and state directories")
	}

	// Keep temporary mounts isolated even when the offline check is interrupted
	// and when the host uses shared mount propagation.
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make offline overlay probe namespace private: %w", err)
	}

	return mountAndVerifyWritableOverlay(os.Args[1], os.Args[2])
}

// ProbeWritableOverlay tests the configured target filesystems without opening
// either store. An absent target directory will inherit its parent's filesystem.
func ProbeWritableOverlay(root, imageRoot string) error {
	if imageRoot == "" {
		imageRoot = root
	}

	for _, path := range []string{root, imageRoot} {
		if !filepath.IsAbs(path) || filepath.Clean(path) == "/" {
			return fmt.Errorf("invalid native store root %q", path)
		}
	}

	upper, err := existingProbeDirectory(filepath.Join(root, containersDirectory))
	if err != nil {
		return err
	}

	lower, err := existingProbeDirectory(filepath.Join(imageRoot, stagingDirectory))
	if err != nil {
		return err
	}

	return probeWritableOverlay(lower, upper, false)
}

// ProbeWritableOverlay tests an ordinary container rootfs on the opened stores
// before the runtime can tear down the legacy backend.
func (s *Store) ProbeWritableOverlay() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return probeWritableOverlay(
		filepath.Join(s.root.Name(), stagingDirectory),
		filepath.Join(s.state.root.Name(), containersDirectory),
		true,
	)
}

func existingProbeDirectory(path string) (string, error) {
	for {
		info, err := os.Stat(path)
		if err == nil {
			if !info.IsDir() {
				return "", fmt.Errorf("native overlay probe path is not a directory: %s", path)
			}

			return path, nil
		}

		if !errors.Is(err, fs.ErrNotExist) || path == "/" {
			return "", err
		}

		path = filepath.Dir(path)
	}
}

func probeWritableOverlay(lowerBase, upperBase string, targetOpen bool) (retErr error) {
	defer func() {
		if retErr != nil {
			retErr = fmt.Errorf("probe writable native overlay (lower %s, upper %s): %w",
				lowerBase, upperBase, retErr)
		}
	}()

	lowerPrefix, upperPrefix := "crio-overlay-probe-", "crio-overlay-probe-"
	if targetOpen {
		// Native startup knows how to clean these paths after an interruption.
		lowerPrefix, upperPrefix = "image-overlay-probe-", creatingContainer
	}

	lower, err := os.MkdirTemp(lowerBase, lowerPrefix)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, os.RemoveAll(lower)) }()

	state, err := os.MkdirTemp(upperBase, upperPrefix)
	if err != nil {
		return err
	}

	defer func() {
		if targetOpen {
			if err := unmountOverlay(filepath.Join(state, mergedDirectory)); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("unmount overlay probe: %w", err))

				return
			}
		}

		retErr = errors.Join(retErr, os.RemoveAll(state))
	}()

	if targetOpen {
		return mountAndVerifyWritableOverlay(lower, state)
	}

	command := reexec.Command(overlayProbeChild, lower, state)
	command.SysProcAttr.Cloneflags = unix.CLONE_NEWNS
	// Linux ties the parent-death signal to the spawning thread.
	command.SysProcAttr.Pdeathsig = 0

	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("offline overlay probe: %w: %s", err, bytes.TrimSpace(output))
	}

	return nil
}

func mountAndVerifyWritableOverlay(lower, state string) error {
	const file = "copy-up"

	original := []byte("lower layer")
	if err := os.WriteFile(filepath.Join(lower, file), original, 0o600); err != nil {
		return err
	}

	for _, directory := range []string{diffDirectory, workDirectory, mergedDirectory} {
		if err := os.Mkdir(filepath.Join(state, directory), 0o700); err != nil {
			return err
		}
	}

	target := filepath.Join(state, mergedDirectory)
	if err := mountOverlay(target, []string{lower}, "", state); err != nil {
		return err
	}

	source := filepath.Join(target, file)

	initial, err := os.ReadFile(source)
	if err != nil {
		return err
	}

	if !bytes.Equal(initial, original) {
		return errors.New("overlay probe did not expose the lower file")
	}

	updated := []byte("copied up")
	if err := os.WriteFile(source, updated, 0o600); err != nil {
		return err
	}

	upper, err := os.ReadFile(filepath.Join(state, diffDirectory, file))
	if err != nil {
		return err
	}

	if !bytes.Equal(upper, updated) {
		return errors.New("overlay probe did not copy the lower file to the upper layer")
	}

	return nil
}

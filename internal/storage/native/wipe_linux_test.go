package native

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	digest "github.com/opencontainers/go-digest"
	"golang.org/x/sys/unix"
)

func TestOfflineWipeRefusesLiveProcesses(t *testing.T) {
	t.Parallel()

	for _, volatile := range []bool{false, true} {
		name := "persisted init state"
		if volatile {
			name = "runroot monitor PID"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			state, run := t.TempDir(), t.TempDir()

			store, err := Open(state, "", true)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()

			const ref = "registry.example/test/wipe"
			if _, err := store.Import(t.Context(), scratchLayout(t), ref); err != nil {
				t.Fatal(err)
			}

			root := store.state.root
			if volatile {
				root, err = os.OpenRoot(run)
				if err != nil {
					t.Fatal(err)
				}
				defer root.Close()
			}

			id := digest.FromString(name).Encoded()

			container := filepath.Join(containersDirectory, id)
			if err := root.MkdirAll(container, 0o700); err != nil {
				t.Fatal(err)
			}

			if volatile {
				err = writeJSON(root, filepath.Join(container, "conmon-pidfile"), os.Getpid())
			} else {
				err = writeJSON(
					root,
					filepath.Join(container, "state.json"),
					&containerProcessState{
						InitPid: os.Getpid(),
					},
				)
			}

			if err != nil {
				t.Fatal(err)
			}

			if err := store.Wipe(
				run,
			); err == nil ||
				!strings.Contains(err.Error(), "still active") {
				t.Fatalf("expected live process to block wipe, got %v", err)
			}

			if _, err := store.ImageStatus(t.Context(), ref+":test"); err != nil {
				t.Fatalf("wipe changed image metadata: %v", err)
			}

			if _, err := root.Stat(container); err != nil {
				t.Fatalf("wipe changed container storage: %v", err)
			}
		})
	}
}

func TestOfflineWipeRemovesStoppedContainerMounts(t *testing.T) {
	if os.Getenv("CRIO_TEST_NATIVE_OVERLAY") != "1" {
		t.Skip("run in a privileged mount namespace with CRIO_TEST_NATIVE_OVERLAY=1")
	}

	state, run, images := t.TempDir(), t.TempDir(), t.TempDir()
	runtimeStore := openFixtureRuntime(t, state, run, images)

	const repository = "registry.example/test/wipe"
	if _, err := runtimeStore.Import(t.Context(), scratchLayout(t), repository); err != nil {
		t.Fatal(err)
	}

	image, err := runtimeStore.ImageStatus(t.Context(), repository+":test")
	if err != nil {
		t.Fatal(err)
	}

	id := digest.FromString("stopped sandbox").Encoded()
	if _, err := runtimeStore.CreateContainerFromImage(
		t.Context(),
		id,
		image,
		[]string{"sandbox"},
		nil,
	); err != nil {
		t.Fatal(err)
	}

	merged, err := runtimeStore.MountContainer(id, "")
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := unmountOverlay(merged); err != nil {
			t.Error(err)
		}
	}()

	shm := filepath.Join(run, containersDirectory, id, "shm")
	if err := os.Mkdir(shm, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := unix.Mount("tmpfs", shm, "tmpfs", 0, ""); err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := unix.Unmount(
			shm,
			0,
		); err != nil && !errors.Is(err, unix.EINVAL) &&
			!errors.Is(err, fs.ErrNotExist) {
			t.Error(err)
		}
	}()

	if err := runtimeStore.Close(); err != nil {
		t.Fatal(err)
	}

	wipe, err := OpenForWipe(state, images)
	if err != nil {
		t.Fatal(err)
	}
	defer wipe.Close()

	if err := wipe.Wipe(run); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{
		filepath.Join(state, containersDirectory), filepath.Join(run, containersDirectory),
		filepath.Join(images, layersDirectory), filepath.Join(state, storeIDPath), filepath.Join(images, storeIDPath),
	} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("wipe left %s: %v", path, err)
		}
	}
}

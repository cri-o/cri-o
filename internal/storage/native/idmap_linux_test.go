package native

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moby/sys/reexec"
	"github.com/moby/sys/user"
	digest "github.com/opencontainers/go-digest"
	"golang.org/x/sys/unix"
)

func TestMain(m *testing.M) {
	if reexec.Init() {
		return
	}

	os.Exit(m.Run())
}

func TestIDMappedRootfsProbeAndRestore(t *testing.T) {
	if os.Getenv("CRIO_TEST_NATIVE_OVERLAY") != "1" {
		t.Skip("run in a privileged mount namespace with CRIO_TEST_NATIVE_OVERLAY=1")
	}

	state, run, images := t.TempDir(), t.TempDir(), t.TempDir()
	if err := unix.Mount(
		"tmpfs",
		images,
		"tmpfs",
		unix.MS_NODEV|unix.MS_NOSUID,
		"mode=0700",
	); err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := unix.Unmount(images, 0); err != nil {
			t.Error(err)
		}
	}()

	id := digest.FromString("mapped container").Encoded()

	var image *Image

	func() {
		store := openFixtureRuntime(t, state, run, images)
		defer func() {
			if err := store.Close(); err != nil {
				t.Error(err)
			}
		}()

		if err := store.ProbeIDMappedRootfs(); err != nil {
			t.Fatal(err)
		}

		const repository = "registry.example/test/image"

		if _, err := store.Import(t.Context(), scratchLayout(t), repository); err != nil {
			t.Fatal(err)
		}

		var err error

		image, err = store.ImageStatus(t.Context(), repository+":test")
		if err != nil {
			t.Fatal(err)
		}

		mappings := &IDMappings{
			UID: []user.IDMap{{ID: 0, ParentID: 100000, Count: 65536}},
			GID: []user.IDMap{{ID: 0, ParentID: 100000, Count: 65536}},
		}
		if _, err := store.CreateContainerFromImageWithMappings(
			t.Context(),
			id,
			image,
			[]string{"mapped"},
			nil,
			mappings,
		); err != nil {
			t.Fatal(err)
		}
	}()

	store := openFixtureRuntime(t, state, run, images)
	defer store.Close()

	merged, err := store.MountContainer(id, "")
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := store.DeleteContainer(id); err != nil {
			t.Error(err)
		}
	}()

	assertWritableOverlayNodev(t, merged)

	if err := checkOwner(
		filepath.Join(store.containerPath(id), diffDirectory),
		100000,
	); err != nil {
		t.Fatal(err)
	}

	volume, err := store.MountImageVolume(t.Context(), id, image, "")
	if err != nil {
		t.Fatal(err)
	}

	assertVolumeReadOnly(t, volume)
}

func TestRecoverStaleIDMapProbeMount(t *testing.T) {
	if os.Getenv("CRIO_TEST_NATIVE_OVERLAY") != "1" {
		t.Skip("run in a privileged mount namespace with CRIO_TEST_NATIVE_OVERLAY=1")
	}

	for _, action := range []string{"startup", "wipe"} {
		for _, expected := range []bool{true, false} {
			name := action + "/probe-overlay"
			if !expected {
				name = action + "/unexpected-tmpfs"
			}

			t.Run(name, func(t *testing.T) {
				state, run, images := t.TempDir(), t.TempDir(), t.TempDir()
				store := openFixtureRuntime(t, state, run, images)
				probe := staleIDMapProbeFixture(t, store, expected)

				if err := store.Close(); err != nil {
					t.Fatal(err)
				}

				var err error

				switch action {
				case "startup":
					var reopened *Store

					reopened, err = OpenRuntime(state, run, images)
					if err == nil {
						err = reopened.Close()
					}
				case "wipe":
					var offline *Store

					offline, err = OpenForWipe(state, images)
					if err == nil {
						err = errors.Join(offline.Wipe(run), offline.Close())
					}
				}

				if !expected {
					if err == nil || !strings.Contains(err.Error(), "unexpected mount") {
						t.Fatalf("expected an unexpected mount failure, got %v", err)
					}

					contents, err := os.ReadFile(filepath.Join(probe, mergedDirectory, "sentinel"))
					if err != nil || string(contents) != "keep" {
						t.Fatalf("unexpected filesystem was modified: %q, %v", contents, err)
					}

					return
				}

				if err != nil {
					t.Fatal(err)
				}

				if _, err := os.Stat(probe); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("stale probe directory still present: %v", err)
				}
			})
		}
	}
}

func staleIDMapProbeFixture(t *testing.T, store *Store, overlay bool) string {
	t.Helper()

	probe := filepath.Join(
		store.state.root.Name(),
		containersDirectory,
		creatingContainer+"idmap-fixture",
	)
	if err := os.Mkdir(probe, 0o700); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(probe, mergedDirectory)
	for _, dir := range []string{diffDirectory, workDirectory, mergedDirectory} {
		if err := os.Mkdir(filepath.Join(probe, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if overlay {
		lower := filepath.Join(store.root.Name(), stagingDirectory, "image-probe", lowerDirectory)
		if err := os.MkdirAll(lower, 0o755); err != nil {
			t.Fatal(err)
		}

		if err := mountOverlay(target, []string{lower}, "", probe); err != nil {
			t.Fatal(err)
		}
	} else if err := unix.Mount("tmpfs", target, "tmpfs", unix.MS_NODEV, ""); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		err := unix.Unmount(target, 0)
		if err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
			t.Error(err)
		}
	})

	if err := os.WriteFile(filepath.Join(target, "sentinel"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	return probe
}

func assertWritableOverlayNodev(t *testing.T, path string) {
	t.Helper()

	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		t.Fatal(err)
	}

	const readOnly = unix.ST_RDONLY | unix.ST_NOEXEC | unix.ST_NOSUID
	if stat.Flags&unix.ST_NODEV == 0 || stat.Flags&readOnly != 0 {
		t.Fatalf("unexpected writable overlay mount flags %#x", stat.Flags)
	}
}

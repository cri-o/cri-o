package native

import (
	"os"
	"path/filepath"
	"testing"

	digest "github.com/opencontainers/go-digest"
	"golang.org/x/sys/unix"
)

func TestFilesystemUsage(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"shared", "split"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			state, run := t.TempDir(), t.TempDir()

			images := ""
			if mode == "split" {
				images = t.TempDir()
			}

			store := openFixtureRuntime(t, state, run, images)
			defer store.Close()

			const repository = "registry.example/test/image"

			if _, err := store.Import(t.Context(), scratchLayout(t), repository); err != nil {
				t.Fatal(err)
			}

			base, empty, err := store.FilesystemUsage()
			if err != nil {
				t.Fatal(err)
			}

			image, err := store.ImageStatus(t.Context(), repository+":test")
			if err != nil {
				t.Fatal(err)
			}

			id := digest.FromString("filesystem usage").Encoded()
			if _, err := store.CreateContainerFromImage(
				t.Context(),
				id,
				image,
				[]string{"test"},
				nil,
			); err != nil {
				t.Fatal(err)
			}

			upper := filepath.Join(state, containersDirectory, id, diffDirectory)

			file := filepath.Join(upper, "payload")
			if err := os.WriteFile(file, []byte("payload"), 0o600); err != nil {
				t.Fatal(err)
			}

			if err := os.Truncate(file, 8<<20); err != nil {
				t.Fatal(err)
			}

			if err := os.Link(file, filepath.Join(upper, "hardlink")); err != nil {
				t.Fatal(err)
			}

			var body, parent unix.Stat_t
			if err := unix.Lstat(file, &body); err != nil {
				t.Fatal(err)
			}

			if err := unix.Lstat(upper, &parent); err != nil {
				t.Fatal(err)
			}

			bytes := uint64(body.Blocks+parent.Blocks) * 512

			writableBytes, writableInodes, err := store.WritableLayerUsage(id)
			if err != nil {
				t.Fatal(err)
			}

			if writableBytes != bytes || writableInodes != 2 {
				t.Fatalf("writable layer usage = %d bytes, %d inodes, want %d bytes and 2 inodes",
					writableBytes, writableInodes, bytes)
			}

			imageFS, containerFS, err := store.FilesystemUsage()
			if err != nil {
				t.Fatal(err)
			}

			if mode == "shared" {
				want := FilesystemUsage{
					Path:   state,
					Bytes:  base.Bytes + bytes,
					Inodes: base.Inodes + 2,
				}
				if base != empty || imageFS != want || containerFS != want {
					t.Fatalf(
						"shared fs usage = %+v, %+v, want %+v for both",
						imageFS,
						containerFS,
						want,
					)
				}
			} else {
				want := FilesystemUsage{Path: state, Bytes: bytes, Inodes: 2}
				if empty.Path != state || empty.Bytes != 0 || empty.Inodes != 0 ||
					imageFS != base || imageFS.Path != images || containerFS != want {
					t.Fatalf(
						"split fs usage = %+v, %+v, want %+v, %+v",
						imageFS,
						containerFS,
						base,
						want,
					)
				}
			}
		})
	}
}

func TestImmutableLayerUsageChangesOnPublishAndGC(t *testing.T) {
	t.Parallel()

	store, err := Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}

	defer store.Close()

	base, _, err := store.FilesystemUsage()
	if err != nil {
		t.Fatal(err)
	}

	stage, err := store.createStaging()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := closeStaging(stage); err != nil {
			t.Error(err)
		}
	})

	layer := filepath.Join(layersDirectory, digest.FromString("usage fixture").Encoded())
	if err := stage.MkdirAll(layer, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := stage.WriteFile(filepath.Join(layer, "file"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := store.publish(stage, layersDirectory); err != nil {
		t.Fatal(err)
	}

	published, _, err := store.FilesystemUsage()
	if err != nil || published.Inodes != base.Inodes+2 {
		t.Fatalf(
			"published layer did not refresh usage: base %v, current %v, error %v",
			base,
			published,
			err,
		)
	}

	if err := store.collectGarbage(); err != nil {
		t.Fatal(err)
	}

	pruned, _, err := store.FilesystemUsage()
	if err != nil || pruned.Inodes != base.Inodes {
		t.Fatalf(
			"collected layer did not refresh usage: base %v, current %v, error %v",
			base,
			pruned,
			err,
		)
	}
}

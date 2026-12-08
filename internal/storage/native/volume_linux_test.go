package native

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	digest "github.com/opencontainers/go-digest"
	"golang.org/x/sys/unix"
)

func TestImageVolumeReadOnlyAndLeased(t *testing.T) {
	if os.Getenv("CRIO_TEST_NATIVE_OVERLAY") != "1" {
		t.Skip("run in a privileged mount namespace with CRIO_TEST_NATIVE_OVERLAY=1")
	}

	store := openFixtureRuntime(t, t.TempDir(), t.TempDir(), t.TempDir())
	defer store.Close()

	const repository = "registry.example/test/image"

	if _, err := store.Import(t.Context(), scratchLayout(t), repository); err != nil {
		t.Fatal(err)
	}

	image, err := store.ImageStatus(t.Context(), repository+":test")
	if err != nil {
		t.Fatal(err)
	}

	id := digest.FromString("volume holder").Encoded()
	if _, err := store.CreateContainerFromImage(
		t.Context(),
		id,
		image,
		[]string{"test"},
		nil,
	); err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := store.DeleteContainer(id); err != nil && !errors.Is(err, ErrContainerUnknown) {
			t.Error(err)
		}
	}()

	if _, err := store.Import(
		t.Context(),
		layoutWithLayer(t, checkpointFixtureLayer(t)),
		repository,
	); err != nil {
		t.Fatal(err)
	}

	image, err = store.ImageStatus(t.Context(), repository+":test")
	if err != nil {
		t.Fatal(err)
	}

	volume, err := store.MountImageVolume(t.Context(), id, image, "")
	if err != nil {
		t.Fatal(err)
	}

	assertVolumeReadOnly(t, volume)
	assertVolumeContent(t, volume)

	if err := store.RemoveImage(t.Context(), repository+":test"); !errors.Is(err, ErrImageInUse) {
		t.Fatalf("want mounted image in-use error, got %v", err)
	}

	if err := store.UnmountContainer(id); err != nil {
		t.Fatal(err)
	}

	if mounted, err := mountedOverlay(volume); err != nil || mounted {
		t.Fatalf("volume still mounted after stopping container: mounted=%t, err=%v", mounted, err)
	}

	if _, err := store.MountContainer(id, ""); err != nil {
		t.Fatal(err)
	}

	assertVolumeReadOnly(t, volume)

	assertVolumeContent(t, volume)

	if err := store.DeleteContainer(id); err != nil {
		t.Fatal(err)
	}

	if err := store.RemoveImage(t.Context(), repository+":test"); err != nil {
		t.Fatal(err)
	}
}

func assertVolumeContent(t *testing.T, path string) {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(path, "same-time"))
	if err != nil || string(data) != "abc" {
		t.Fatalf("unexpected volume image data %q: %v", data, err)
	}
}

func assertVolumeReadOnly(t *testing.T, path string) {
	t.Helper()

	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		t.Fatal(err)
	}

	const required = unix.ST_RDONLY | unix.ST_NOSUID | unix.ST_NODEV | unix.ST_NOEXEC
	if stat.Flags&required != required {
		t.Fatalf("unsafe image volume flags %#x", stat.Flags)
	}

	if err := os.WriteFile(filepath.Join(path, "write"), nil, 0o600); !errors.Is(err, unix.EROFS) {
		t.Fatalf("want read-only filesystem, got %v", err)
	}
}

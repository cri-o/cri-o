package native

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
)

func TestContainerRecordLeasesImage(t *testing.T) {
	t.Parallel()

	state, run, images := t.TempDir(), t.TempDir(), t.TempDir()
	store := openFixtureRuntime(t, state, run, images)

	const repository = "registry.example/test/image"

	imageRef := repository + ":test"
	id := digest.FromString("test container").Encoded()
	layout := scratchLayout(t)

	if _, err := store.Import(t.Context(), layout, repository); err != nil {
		t.Fatal(err)
	}

	image, err := store.ImageStatus(t.Context(), imageRef)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.CreateContainerFromImage(
		t.Context(),
		id,
		image,
		[]string{"test"},
		nil,
	); err != nil {
		t.Fatal(err)
	}

	if err := store.RemoveImage(t.Context(), imageRef); !errors.Is(err, ErrImageInUse) {
		t.Fatalf("want image in-use error, got %v", err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openFixtureRuntime(t, state, run, images)
	defer store.Close()

	records, err := store.Containers()
	if err != nil {
		t.Fatal(err)
	}

	if len(records) != 1 || records[0].ID != id {
		t.Fatalf("restored wrong container records: %v", records)
	}

	if err := store.DeleteContainer(id); err != nil {
		t.Fatal(err)
	}

	if err := store.RemoveImage(t.Context(), imageRef); err != nil {
		t.Fatal(err)
	}

	if _, err := store.ImageStatus(t.Context(), imageRef); !errors.Is(err, ErrImageUnknown) {
		t.Fatalf("want missing image after removal, got %v", err)
	}

	blobs, err := os.ReadDir(filepath.Join(images, "store", "blobs", "sha256"))
	if err != nil {
		t.Fatal(err)
	}

	if len(blobs) != 0 {
		t.Fatal("GC retained unreferenced blobs")
	}
}

func TestRuntimeRunrootRejectsConcurrentStores(t *testing.T) {
	t.Parallel()

	run := t.TempDir()
	first := openFixtureRuntime(t, t.TempDir(), run, "")

	secondState := t.TempDir()
	if other, err := OpenRuntime(secondState, run, ""); !errors.Is(err, unix.EWOULDBLOCK) {
		if other != nil {
			_ = other.Close()
		}

		_ = first.Close()

		t.Fatalf("concurrent daemon runroot lock: %v", err)
	}

	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	second := openFixtureRuntime(t, secondState, run, "")
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestContainerDeletionReportsSuccessAfterCollectionFailure(t *testing.T) {
	t.Parallel()

	store := openFixtureRuntime(t, t.TempDir(), t.TempDir(), "")
	defer store.Close()

	const repository = "registry.example/test/deletion"
	if _, err := store.Import(t.Context(), scratchLayout(t), repository); err != nil {
		t.Fatal(err)
	}

	image, err := store.ImageStatus(t.Context(), repository+":test")
	if err != nil {
		t.Fatal(err)
	}

	id := digest.FromString(t.Name()).Encoded()
	if _, err := store.CreateContainerFromImage(t.Context(), id, image, nil, nil); err != nil {
		t.Fatal(err)
	}

	if err := writeJSON(store.root, indexPath, "invalid index"); err != nil {
		t.Fatal(err)
	}

	if err := store.DeleteContainer(id); err != nil {
		t.Fatalf("committed container deletion reported a collection error: %v", err)
	}

	if _, err := store.Container(id); !errors.Is(err, ErrContainerUnknown) {
		t.Fatalf("container remained after deletion: %v", err)
	}
}

func TestContainerOverlay(t *testing.T) {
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

	id := digest.FromString("overlay").Encoded()
	if _, err := store.CreateContainerFromImage(
		t.Context(),
		id,
		image,
		[]string{"overlay"},
		nil,
	); err != nil {
		t.Fatal(err)
	}

	mount, err := store.MountContainer(id, "")
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := store.UnmountContainer(id); err != nil {
			t.Error(err)
		}
	}()

	if err := os.WriteFile(
		filepath.Join(mount, "fixture"),
		[]byte("native overlay"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	upperFile := filepath.Join(filepath.Dir(mount), diffDirectory, "fixture")
	if _, err := os.Stat(upperFile); err != nil {
		t.Fatal(err)
	}

	bytes, inodes, err := store.WritableLayerUsage(id)
	if err != nil {
		t.Fatal(err)
	}

	if bytes == 0 || inodes != 2 {
		t.Fatalf("unexpected writable layer usage: %d bytes, %d inodes", bytes, inodes)
	}
}

func TestStartupRepairsImageIndexAndStaging(t *testing.T) {
	t.Parallel()

	state, run, images := t.TempDir(), t.TempDir(), t.TempDir()
	store := openFixtureRuntime(t, state, run, images)

	const repository = "registry.example/test/image"

	if _, err := store.Import(t.Context(), scratchLayout(t), repository); err != nil {
		t.Fatal(err)
	}

	ref := repository + ":test"

	image, err := store.ImageStatus(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate data lost independently of the already published index.
	if err := os.Remove(
		filepath.Join(images, "store", blobPath(image.Descriptor.Digest)),
	); err != nil {
		t.Fatal(err)
	}

	paths := []string{
		filepath.Join(images, "staging", "image-interrupted"),
		filepath.Join(state, containersDirectory, creatingContainer+"interrupted"),
		filepath.Join(state, containersDirectory, deletingContainer+"interrupted"),
		filepath.Join(run, containersDirectory, digest.FromString("orphaned runtime").Encoded()),
	}
	for _, path := range paths {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	store = openFixtureRuntime(t, state, run, images)
	defer store.Close()

	if _, err := store.ImageStatus(t.Context(), ref); !errors.Is(err, ErrImageUnknown) {
		t.Fatalf("want missing image after repair, got %v", err)
	}

	for _, path := range paths {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staging path %s not removed: %v", path, err)
		}
	}
}

func openFixtureRuntime(t *testing.T, state, run, images string) *Store {
	t.Helper()

	store, err := OpenRuntime(state, run, images)
	if err != nil {
		t.Fatal(err)
	}

	return store
}

func scratchLayout(t *testing.T) string {
	t.Helper()

	return scratchLayoutWithLabel(t, "")
}

func scratchLayoutWithLabel(t *testing.T, label string) string {
	t.Helper()

	dir := t.TempDir()
	blobs := filepath.Join(dir, "blobs", "sha256")

	if err := os.MkdirAll(blobs, 0o700); err != nil {
		t.Fatal(err)
	}

	config, configData := fixtureDescriptor(t, oci.MediaTypeImageConfig, &oci.Image{
		RootFS: oci.RootFS{Type: "layers"},
		Config: oci.ImageConfig{Labels: map[string]string{"fixture": label}},
	})
	manifest, manifestData := fixtureDescriptor(t, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Config:    config,
	})
	manifest.Annotations = map[string]string{oci.AnnotationRefName: "test"}
	index := oci.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []oci.Descriptor{manifest},
	}

	if err := os.WriteFile(
		filepath.Join(blobs, config.Digest.Encoded()),
		configData,
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(
		filepath.Join(blobs, manifest.Digest.Encoded()),
		manifestData,
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	if err := writeJSON(
		root,
		oci.ImageLayoutFile,
		&oci.ImageLayout{Version: oci.ImageLayoutVersion},
	); err != nil {
		t.Fatal(err)
	}

	if err := writeJSON(root, oci.ImageIndexFile, &index); err != nil {
		t.Fatal(err)
	}

	return dir
}

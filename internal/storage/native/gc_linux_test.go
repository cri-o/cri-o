package native

import (
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
	"testing"

	digest "github.com/opencontainers/go-digest"
)

func TestLayerGarbageStagingPreservesRepublishedLayer(t *testing.T) {
	t.Parallel()

	store, err := Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	name := digest.FromString("reclaimed chain").Encoded()
	active := filepath.Join(layersDirectory, name)
	garbage := filepath.Join(stagingDirectory, layerGarbagePrefix+name)

	if err := store.root.Mkdir(active, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := store.root.WriteFile(
		filepath.Join(active, "old"),
		[]byte("old contents"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	if _, err := store.immutableLayerUsage(); err != nil {
		t.Fatal(err)
	}

	paths, err := store.stageUnusedLayers(nil)
	if err != nil || !slices.Equal(paths, []string{garbage}) {
		t.Fatalf("unexpected staged layer removals: %v, %v", paths, err)
	}

	if _, err := store.root.Lstat(active); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("layer was still discoverable after staging removal: %v", err)
	}

	if old, err := store.root.ReadFile(filepath.Join(garbage, "old")); err != nil ||
		string(old) != "old contents" {
		t.Fatalf("staging removal changed layer contents: %q, %v", old, err)
	}

	if store.cachedLayerUsage.Load() != nil {
		t.Fatal("staging a layer removal did not invalidate the layer usage")
	}

	// Recreate the same chain while the prior layer's abandoned tree is still
	// staged. Subsequent collection must reap only the abandoned tree.
	if err := store.root.Mkdir(active, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := store.root.WriteFile(
		filepath.Join(active, "new"),
		[]byte("new contents"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	if _, err := store.immutableLayerUsage(); err != nil {
		t.Fatal(err)
	}

	cached := store.cachedLayerUsage.Load()

	if err := store.sweepLayers(map[string]bool{name: true}); err != nil {
		t.Fatal(err)
	}

	if _, err := store.root.Lstat(garbage); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("abandoned layer garbage was not removed: %v", err)
	}

	if current, err := store.root.ReadFile(filepath.Join(active, "new")); err != nil ||
		string(current) != "new contents" {
		t.Fatalf("collection changed the republished layer: %q, %v", current, err)
	}

	if store.cachedLayerUsage.Load() != cached {
		t.Fatal("collection invalidated the cache without a published layer change")
	}
}

func TestRetryRemovalReapsInterruptedLayerGarbage(t *testing.T) {
	t.Parallel()

	store, err := Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	layer := digest.FromString("interrupted layer collection").Encoded()

	garbage := filepath.Join(stagingDirectory, layerGarbagePrefix+layer)
	if err := store.root.Mkdir(garbage, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := store.RemoveImage(t.Context(), "registry.example/removed:test"); err != nil {
		t.Fatal(err)
	}

	if _, err := store.root.Lstat(garbage); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("staged layer garbage remained after retry: %v", err)
	}
}

func TestUnreadableImageDefersGCAndIsolatedFromListing(t *testing.T) {
	t.Parallel()

	state, run, images := t.TempDir(), t.TempDir(), t.TempDir()
	store := openFixtureRuntime(t, state, run, images)

	const (
		valid   = "registry.example/catalog/valid"
		damaged = "registry.example/catalog/damaged"
	)

	for _, repo := range []string{valid, damaged} {
		if _, err := store.Import(t.Context(), scratchLayoutWithLabel(t, repo), repo); err != nil {
			t.Fatal(err)
		}
	}

	image, err := store.ImageStatus(t.Context(), damaged+":test")
	if err != nil {
		t.Fatal(err)
	}

	corrupt := filepath.Join("store", blobPath(image.Descriptor.Digest))

	original, err := store.root.ReadFile(corrupt)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.root.WriteFile(corrupt, make([]byte, len(original)), 0o600); err != nil {
		t.Fatal(err)
	}

	orphan := digest.FromString("unpublished-layer")
	orphanLayer := filepath.Join(layersDirectory, orphan.Encoded())

	if err := store.root.Mkdir(orphanLayer, 0o700); err != nil {
		t.Fatal(err)
	}

	orphanBlob := filepath.Join("store", blobPath(orphan))
	if err := store.root.WriteFile(orphanBlob, []byte("unpublished-layer"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openFixtureRuntime(t, state, run, images)
	defer store.Close()

	list, err := store.ListImages(t.Context())
	if err != nil || len(list) != 1 || !slices.Contains(list[0].References, valid+":test") {
		t.Fatalf("unreadable image hid healthy images: %v, %v", list, err)
	}

	if _, err := store.ImageStatus(t.Context(), damaged+":test"); err == nil ||
		errors.Is(err, ErrImageUnknown) {
		t.Fatalf("startup removed the unreadable image reference: %v", err)
	}

	if err := store.Check(t.Context()); err == nil {
		t.Fatal("storage check did not report the damaged image")
	}

	for _, path := range []string{orphanBlob, orphanLayer} {
		if _, err := store.root.Lstat(path); err != nil {
			t.Fatalf("collection removed %s without a complete mark: %v", path, err)
		}
	}

	validID := list[0].ID().String()
	if _, err := store.ImageStatus(t.Context(), validID); err != nil {
		t.Fatalf("unrelated corruption blocked exact ID lookup: %v", err)
	}

	if err := store.RemoveImage(t.Context(), validID); err != nil {
		t.Fatalf("unrelated corruption blocked healthy removal: %v", err)
	}

	if _, err := store.ImageStatus(t.Context(), valid+":test"); !errors.Is(err, ErrImageUnknown) {
		t.Fatalf("healthy image alias remained after removal: %v", err)
	}

	if err := store.root.WriteFile(corrupt, original, 0o600); err != nil {
		t.Fatal(err)
	}

	// The publication is gone already. Retrying removal must resume collection.
	if err := store.RemoveImage(t.Context(), valid+":test"); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{orphanBlob, orphanLayer} {
		if _, err := store.root.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("collection did not resume after repairing %s: %v", path, err)
		}
	}
}

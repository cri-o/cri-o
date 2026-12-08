package native

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestPublishKeepsVerifiedBlobAndRepairsCorruption(t *testing.T) {
	t.Parallel()

	store, err := Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	layout := scratchLayout(t)

	const repository = "registry.example/test/blob"
	if _, err := store.Import(t.Context(), layout, repository); err != nil {
		t.Fatal(err)
	}

	image, err := store.ImageStatus(t.Context(), repository+":test")
	if err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{
		filepath.Join("store", blobPath(image.Manifest.Config.Digest)),
		filepath.Join("store", blobPath(image.Descriptor.Digest)),
	} {
		before, err := store.root.Stat(path)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := store.Import(t.Context(), layout, repository+"-second"); err != nil {
			t.Fatal(err)
		}

		after, err := store.root.Stat(path)
		if err != nil || !os.SameFile(before, after) {
			t.Fatalf(
				"publishing new references changed an existing verified inode at %s: %v",
				path,
				err,
			)
		}

		if err := store.root.WriteFile(
			path,
			bytes.Repeat([]byte{'x'}, int(before.Size())),
			0o600,
		); err != nil {
			t.Fatal(err)
		}

		if _, err := store.Import(t.Context(), layout, repository); err != nil {
			t.Fatal(err)
		}

		if err := store.Check(t.Context()); err != nil {
			t.Fatalf("publication did not repair corrupted content at %s: %v", path, err)
		}
	}
}

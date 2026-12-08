package native

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	digest "github.com/opencontainers/go-digest"
	"golang.org/x/sys/unix"
)

func TestAdditionalImageStoreLifecycle(t *testing.T) {
	t.Parallel()

	const (
		repository = "registry.example/test/image"
		alias      = "registry.example/test/alias"
	)

	layout := scratchLayout(t)
	additional := t.TempDir()
	state, run := t.TempDir(), t.TempDir()

	provisioned, err := Open(additional, "", true)
	if err != nil {
		t.Fatal(err)
	}

	for _, repo := range []string{repository, alias} {
		if _, err := provisioned.Import(t.Context(), layout, repo); err != nil {
			t.Fatal(err)
		}
	}

	if err := provisioned.Close(); err != nil {
		t.Fatal(err)
	}

	before, err := os.ReadFile(filepath.Join(additional, indexPath))
	if err != nil {
		t.Fatal(err)
	}

	store := openAdditionalFixture(t, state, run, additional)

	last := store

	t.Cleanup(func() {
		if err := last.Close(); err != nil {
			t.Error(err)
		}
	})

	if writer, err := Open(additional, "", true); !errors.Is(err, unix.EWOULDBLOCK) {
		if writer != nil {
			t.Log(writer.Close())
		}

		t.Fatalf("want writer excluded while additional store is open, got %v", err)
	}

	readonly, err := store.ImageStatus(t.Context(), repository+":test")
	if err != nil {
		t.Fatal(err)
	}

	if !readonly.FromAdditionalStore() {
		t.Fatal("lookup did not return the read-only image")
	}

	images, err := store.ListImages(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if len(images) != 1 || !images[0].FromAdditionalStore() || len(images[0].References) != 4 {
		t.Fatalf("unexpected additional images: %+v", images)
	}

	imageFS, _, err := store.FilesystemUsage()
	if err != nil {
		t.Fatal(err)
	}

	usedBytes, usedInodes, err := diskUsage(
		filepath.Join(state, "store"),
		filepath.Join(state, layersDirectory),
	)
	if err != nil {
		t.Fatal(err)
	}

	if imageFS.Bytes != usedBytes || imageFS.Inodes != usedInodes {
		t.Fatalf("image usage included additional storage: %+v", imageFS)
	}

	id := digest.FromString("additional image lease").Encoded()
	if _, err := store.CreateContainerFromImage(
		t.Context(),
		id,
		readonly,
		[]string{"test"},
		nil,
	); err != nil {
		t.Fatal(err)
	}

	store = reopenAdditionalFixture(t, store, state, run, additional)
	last = store

	record, err := store.Container(id)
	if err != nil {
		t.Fatal(err)
	}

	canonicalAdditional, err := filepath.EvalSymlinks(additional)
	if err != nil {
		t.Fatal(err)
	}

	if record.ImageOrigin != canonicalAdditional {
		t.Fatalf("restored image origin = %q, want %q", record.ImageOrigin, additional)
	}

	if err := store.RemoveImage(t.Context(), alias+":test"); !errors.Is(err, ErrImageInUse) {
		t.Fatalf("want leased additional image to reject removal, got %v", err)
	}

	if err := store.DeleteContainer(id); err != nil {
		t.Fatal(err)
	}

	if err := store.RemoveImage(t.Context(), repository+":test"); err != nil {
		t.Fatal(err)
	}

	store = reopenAdditionalFixture(t, store, state, run, additional)
	last = store

	for _, repo := range []string{repository, alias} {
		if _, err := store.ImageStatus(
			t.Context(),
			repo+":test",
		); !errors.Is(
			err,
			ErrImageUnknown,
		) {
			t.Fatalf("want persisted mask for %s, got %v", repo, err)
		}
	}

	if _, err := store.CreateContainerFromImage(
		t.Context(),
		id,
		readonly,
		[]string{"test"},
		nil,
	); !errors.Is(
		err,
		ErrImageUnknown,
	) {
		t.Fatalf("want masked image lease refused, got %v", err)
	}

	if _, err := store.Import(t.Context(), layout, repository); err != nil {
		t.Fatal(err)
	}

	primary, err := store.ImageStatus(t.Context(), repository+":test")
	if err != nil {
		t.Fatal(err)
	}

	if primary.FromAdditionalStore() || primary.ID() != readonly.ID() {
		t.Fatal("main store did not take precedence after republication")
	}

	if image, err := store.ImageStatus(
		t.Context(),
		alias+":test",
	); err != nil ||
		!image.FromAdditionalStore() {
		t.Fatalf("additional alias should be visible after republication, got %v", err)
	}

	after, err := os.ReadFile(filepath.Join(additional, indexPath))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(before, after) {
		t.Fatal("additional store was modified")
	}
}

func reopenAdditionalFixture(t *testing.T, store *Store, state, run, additional string) *Store {
	t.Helper()

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	return openAdditionalFixture(t, state, run, additional)
}

func openAdditionalFixture(t *testing.T, state, run, additional string) *Store {
	t.Helper()

	store, err := OpenRuntimeWithAdditional(state, run, "", []string{additional})
	if err != nil {
		t.Fatal(err)
	}

	return store
}

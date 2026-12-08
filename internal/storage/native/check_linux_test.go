package native

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCheckRejectsCorruptAliasDescriptor(t *testing.T) {
	t.Parallel()

	store, err := Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if _, err := store.Import(
		t.Context(),
		scratchLayout(t),
		"registry.example/check/image",
	); err != nil {
		t.Fatal(err)
	}

	if err := store.Check(t.Context()); err != nil {
		t.Fatal(err)
	}

	index, err := readIndex(store.root, indexPath)
	if err != nil {
		t.Fatal(err)
	}

	if len(index.Manifests) < 2 {
		t.Fatal("fixture did not publish multiple aliases")
	}

	last := &index.Manifests[len(index.Manifests)-1]
	last.Size++

	if err := writeJSON(store.root, indexPath, index); err != nil {
		t.Fatal(err)
	}

	if err := store.Check(t.Context()); err == nil {
		t.Fatal("check accepted an alias with the wrong descriptor size")
	}
}

func TestWriteJSONPreservesReadableMetadataOnOversizeWrite(t *testing.T) {
	t.Parallel()

	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	const path = "meta.json"
	if err := writeJSON(root, path, "original"); err != nil {
		t.Fatal(err)
	}

	if err := writeJSON(root, path, strings.Repeat("x", maxMetadataSize)); err == nil {
		t.Fatal("published metadata exceeding the parser limit")
	}

	var data string
	if err := readJSON(root, path, &data); err != nil || data != "original" {
		t.Fatalf("original metadata = %q, err = %v", data, err)
	}

	if _, err := root.Stat(path + ".tmp"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("temporary metadata after failed publish: %v", err)
	}
}

func TestWipeDetachesStaleStagingMount(t *testing.T) {
	if os.Getenv("CRIO_TEST_NATIVE_OVERLAY") != "1" {
		t.Skip("run in a privileged mount namespace with CRIO_TEST_NATIVE_OVERLAY=1")
	}

	store, err := Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const repository = "registry.example/check/wipe"
	if _, err := store.Import(t.Context(), scratchLayout(t), repository); err != nil {
		t.Fatal(err)
	}

	stage := filepath.Join(store.root.Name(), "staging", mappedMountPrefix+"stale", "root")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}

	source := t.TempDir()

	fixture := filepath.Join(source, "intact")
	if err := os.WriteFile(fixture, []byte("intact"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := unix.Mount(source, stage, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		err := unix.Unmount(stage, unix.MNT_DETACH)
		if err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
			t.Error(err)
		}
	})

	if err := store.Wipe(t.TempDir()); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(fixture); err != nil {
		t.Fatalf("wipe damaged the mounted contents: %v", err)
	}

	if _, err := store.ImageStatus(
		t.Context(),
		repository+":test",
	); !errors.Is(
		err,
		ErrImageUnknown,
	) {
		t.Fatalf("image remained after wipe: %v", err)
	}
}

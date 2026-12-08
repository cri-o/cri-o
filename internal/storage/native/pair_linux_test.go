package native

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestInterruptedSplitStoreSetup(t *testing.T) {
	t.Parallel()

	imagePath := t.TempDir()
	statePath := t.TempDir()

	// A crash can leave an initialized and empty image root before the
	// first pairing record is written.
	unpaired, err := Open(imagePath, "", true)
	if err != nil {
		t.Fatal(err)
	}

	if err := unpaired.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := Open(statePath, imagePath, true)
	if err != nil {
		t.Fatal(err)
	}

	id, err := readStoreID(store.state.root)
	if err != nil {
		t.Fatal(err)
	}

	identity, err := readRootIdentity(store.image.root)
	if err != nil {
		t.Fatal(err)
	}

	id.Pending = &identity
	if err := writeJSON(store.state.root, storeIDPath, &id); err != nil {
		t.Fatal(err)
	}

	if err := store.image.root.Remove(storeIDPath); err != nil {
		t.Fatal(err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(statePath, imagePath, true)
	if err != nil {
		t.Fatal(err)
	}

	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	stateID, err := os.ReadFile(filepath.Join(statePath, storeIDPath))
	if err != nil {
		t.Fatal(err)
	}

	imageID, err := os.ReadFile(filepath.Join(imagePath, storeIDPath))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(stateID, imageID) {
		t.Fatal("retry did not complete the pairing")
	}
}

func TestInterruptedSplitStoreSetupAcceptsMatchingDurableID(t *testing.T) {
	t.Parallel()

	statePath, imagePath := t.TempDir(), t.TempDir()

	store, err := Open(statePath, imagePath, true)
	if err != nil {
		t.Fatal(err)
	}

	id, err := readStoreID(store.state.root)
	if err != nil {
		t.Fatal(err)
	}

	// Device numbering may change between writing both records and recovery.
	id.Pending = &rootIdentity{}
	if err := writeJSON(store.state.root, storeIDPath, &id); err != nil {
		t.Fatal(err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(statePath, imagePath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	finished, err := readStoreID(reopened.state.root)
	if err != nil {
		t.Fatal(err)
	}

	if finished.ID != id.ID || finished.Pending != nil {
		t.Fatalf("pairing remained incomplete: %+v", finished)
	}
}

func TestInterruptedSplitStoreWipe(t *testing.T) {
	t.Parallel()

	imagePath := t.TempDir()
	statePath := t.TempDir()

	store, err := Open(statePath, imagePath, true)
	if err != nil {
		t.Fatal(err)
	}

	id, err := readStoreID(store.state.root)
	if err != nil {
		t.Fatal(err)
	}

	identity, err := readRootIdentity(store.image.root)
	if err != nil {
		t.Fatal(err)
	}

	id.Pending = &identity
	id.Wiping = true

	if err := writeJSON(store.state.root, storeIDPath, &id); err != nil {
		t.Fatal(err)
	}

	if err := store.image.root.RemoveAll("store"); err != nil {
		t.Fatal(err)
	}

	if err := store.image.root.Remove(storeIDPath); err != nil {
		t.Fatal(err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(statePath, imagePath, true); err == nil {
		t.Fatal("opening the store accepted an interrupted wipe")
	}

	wipe, err := OpenForWipe(statePath, imagePath)
	if err != nil {
		t.Fatal(err)
	}

	if err := wipe.Wipe(t.TempDir()); err != nil {
		t.Fatal(err)
	}

	if err := wipe.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(statePath, storeIDPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want state store identity to be wiped, got %v", err)
	}
}

func TestCompletedImageWipeSurvivesDeviceRenumbering(t *testing.T) {
	t.Parallel()

	state, images := t.TempDir(), t.TempDir()

	store, err := Open(state, images, true)
	if err != nil {
		t.Fatal(err)
	}

	id, err := readStoreID(store.state.root)
	if err != nil {
		t.Fatal(err)
	}

	id.Pending, id.Wiping, id.ImageWiped = &rootIdentity{}, true, true

	if err := writeJSON(store.state.root, storeIDPath, &id); err != nil {
		t.Fatal(err)
	}

	if err := removeStoreID(store.image); err != nil {
		t.Fatal(err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = OpenForWipe(state, images)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const preserved = "staging/idmap-preserved"
	if err := store.image.root.MkdirAll(preserved, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := store.Wipe(t.TempDir()); err != nil {
		t.Fatal(err)
	}

	if _, err := store.image.root.Lstat(preserved); err != nil {
		t.Fatalf("resumed wipe touched image data: %v", err)
	}

	if _, err := store.state.root.Lstat(storeIDPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state wipe marker was not cleared: %v", err)
	}
}

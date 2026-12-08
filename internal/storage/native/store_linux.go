// Package native implements CRI-O's native image store.
package native

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	specs "github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
)

const (
	layersDirectory  = "layers"
	stagingDirectory = "staging"
	indexPath        = "store/index.json"
	layoutPath       = "store/oci-layout"
	formatPath       = "store/crio-format"
	formatVersion    = 1
)

// Store holds the writer lock for a native image store.
type Store struct {
	// Pulls hold a read lock across staging, including network reads. Close
	// and Wipe take the write lock before acquiring mu.
	pulls  sync.RWMutex
	closed bool
	mu     sync.RWMutex // Orders changes to the store index and layer ownership.

	root              *os.Root // Image metadata, layers and staging.
	run               *os.Root // Volatile state, opened only by the daemon.
	runLock           *rootLock
	state             *rootLock
	image             *rootLock // Nil if images share the state root.
	additional        []*rootLock
	artifactRoots     []*os.Root
	checkpointMounts  map[string]*checkpointImageLease
	pullLayers        map[string]*pullLayerLease
	cachedLayerUsage  atomic.Pointer[FilesystemUsage]
	imageCatalog      imageCatalog
	indexSyncPending  bool
	pendingRecordSync map[string]bool
	gcPending         bool
	wiping            bool // A split store wipe was interrupted.
}

type rootLock struct {
	root *os.Root
	file *os.File
}

type openMode int

const (
	openExisting openMode = iota
	openCreate
	openWipe
)

// Open locks the store. A writer may initialize a new layout, but a check
// must only inspect one that was already initialized.
func Open(path, imagePath string, create bool) (*Store, error) {
	mode := openExisting
	if create {
		mode = openCreate
	}

	return openStore(path, imagePath, mode)
}

// OpenForWipe also accepts a split store with an interrupted forced wipe.
func OpenForWipe(path, imagePath string) (*Store, error) {
	return openStore(path, imagePath, openWipe)
}

func openStore(path, imagePath string, mode openMode) (_ *Store, retErr error) {
	state, err := lockRoot(path, mode == openCreate)
	if err != nil {
		return nil, err
	}

	store := &Store{root: state.root, state: state}

	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, store.Close())
		}
	}()

	if err := store.openImageRoot(imagePath, mode); err != nil {
		return nil, err
	}

	if store.wiping {
		// A prior wipe may already have removed the layout marker. The pairing
		// was checked above and will be cleared only after all data is removed.
		return store, nil
	}

	var version int

	err = readJSON(store.root, formatPath, &version)
	switch {
	case mode == openCreate && errors.Is(err, fs.ErrNotExist):
		if err := store.initialize(); err != nil {
			return nil, fmt.Errorf("initialize native store: %w", err)
		}
	case err != nil:
		return nil, fmt.Errorf("read native store format: %w", err)
	case version != formatVersion:
		return nil, fmt.Errorf("unsupported native store format %d", version)
	}

	return store, nil
}

func lockRoot(path string, create bool) (*rootLock, error) {
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}

	return lockStoreRoot(path, flags, unix.LOCK_EX)
}

func lockStoreRoot(path string, flags, lockMode int) (_ *rootLock, retErr error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) == "/" {
		return nil, fmt.Errorf("invalid native store root %q", path)
	}

	if flags&os.O_CREATE != 0 {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, fmt.Errorf("create native store root: %w", err)
		}
	}

	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("open native store root: %w", err)
	}

	lock := &rootLock{root: root}

	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, lock.close())
		}
	}()

	flags |= unix.O_NOFOLLOW | unix.O_NONBLOCK

	lock.file, err = root.OpenFile("lock", flags, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open native store lock: %w", err)
	}

	info, err := lock.file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat native store lock: %w", err)
	}

	if !info.Mode().IsRegular() {
		return nil, errors.New("native store lock is not a regular file")
	}

	if err := unix.Flock(int(lock.file.Fd()), lockMode|unix.LOCK_NB); err != nil {
		return nil, fmt.Errorf("lock native store %q: %w", path, err)
	}

	return lock, nil
}

// Close releases the writer lock.
func (s *Store) Close() error {
	s.pulls.Lock()
	defer s.pulls.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	s.closed = true

	return errors.Join(
		s.closeCheckpointMounts(),
		closeArtifactRoots(s.artifactRoots),
		s.closeAdditionalStores(),
		s.runLock.close(),
		s.image.close(),
		s.state.close(),
	)
}

func (l *rootLock) close() error {
	if l == nil {
		return nil
	}

	var err error
	if l.file != nil {
		err = l.file.Close()
	}

	return errors.Join(err, l.root.Close())
}

func (s *Store) initialize() error {
	if err := s.requireEmptyStore(false); err != nil {
		return err
	}

	for _, path := range []string{"store/blobs", layersDirectory, stagingDirectory} {
		if err := s.root.MkdirAll(path, 0o700); err != nil {
			return err
		}
	}

	if err := s.resetIndex(); err != nil {
		return err
	}

	layout := oci.ImageLayout{Version: oci.ImageLayoutVersion}
	if err := writeJSON(s.root, layoutPath, &layout); err != nil {
		return err
	}

	if err := writeJSON(s.root, formatPath, formatVersion); err != nil {
		return err
	}

	dir, err := s.root.Open(".")
	if err != nil {
		return err
	}

	return errors.Join(dir.Sync(), dir.Close())
}

func (s *Store) requireEmptyStore(initialized bool) error {
	// Refuse to claim an existing OCI layout unless it matches an interrupted
	// initialization with no image data.
	entries, err := fs.ReadDir(s.root.FS(), "store")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	for _, entry := range entries {
		switch entry.Name() {
		case "blobs", "index.json", "oci-layout",
			"index.json.tmp", "oci-layout.tmp", "crio-format.tmp":
		case "crio-format":
			if !initialized {
				return errors.New("native store already has a format marker")
			}
		default:
			return fmt.Errorf("unexpected entry in uninitialized native store: %q", entry.Name())
		}
	}

	index, err := readIndex(s.root, indexPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	if index != nil && len(index.Manifests) != 0 {
		return errors.New("cannot initialize native store with an existing image index")
	}

	for _, path := range []string{"store/blobs", layersDirectory, "staging"} {
		entries, err := fs.ReadDir(s.root.FS(), path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}

		if len(entries) != 0 {
			return fmt.Errorf("cannot initialize native store with nonempty %s", path)
		}
	}

	return nil
}

func (s *Store) resetIndex() error {
	return s.writeIndex(&oci.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: oci.MediaTypeImageIndex,
		Manifests: []oci.Descriptor{},
	})
}

// A failed write may have renamed the index before returning an error.
func (s *Store) writeIndex(index *oci.Index) error {
	err := writeJSON(s.root, indexPath, index)
	s.indexSyncPending = err != nil

	return err
}

func readJSON(root *os.Root, path string, value any) error {
	file, err := root.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return err
	}

	if !info.Mode().IsRegular() {
		return fmt.Errorf("not a regular metadata file: %s", path)
	}

	data, err := io.ReadAll(io.LimitReader(file, maxMetadataSize+1))
	if err != nil {
		return err
	}

	if len(data) > maxMetadataSize {
		return fmt.Errorf("metadata file exceeds size limit: %s", path)
	}

	return json.Unmarshal(data, value)
}

// writeJSON publishes metadata only once the complete file has been synced.
// The caller holds the writer lock, so it can safely reuse the staging name.
func writeJSON(root *os.Root, path string, value any) (retErr error) {
	staged := path + ".tmp"
	if err := root.Remove(staged); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	file, err := root.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}

	defer func() {
		if retErr != nil {
			if err := root.Remove(staged); err != nil && !errors.Is(err, fs.ErrNotExist) {
				retErr = errors.Join(retErr, err)
			}
		}
	}()

	if err := json.NewEncoder(file).Encode(value); err != nil {
		return errors.Join(err, file.Close())
	}

	info, err := file.Stat()
	if err != nil {
		return errors.Join(err, file.Close())
	}

	if info.Size() > maxMetadataSize {
		return errors.Join(fmt.Errorf("metadata file exceeds size limit: %s", path), file.Close())
	}

	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}

	if err := root.Rename(staged, path); err != nil {
		return err
	}

	dir, err := root.Open(filepath.Dir(path))
	if err != nil {
		return err
	}

	return errors.Join(dir.Sync(), dir.Close())
}

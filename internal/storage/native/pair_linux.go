package native

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const storeIDPath = "store-id"

type storeID struct {
	ID          string        `json:"id"`
	Pending     *rootIdentity `json:"pending,omitempty"`
	Wiping      bool          `json:"wiping,omitempty"`
	ImageWiped  bool          `json:"imageWiped,omitempty"`
	ReservedFor *rootIdentity `json:"reservedFor,omitempty"`
}

// rootIdentity is recorded only while changing the pairing. It prevents a
// retry from completing a partial operation on a different filesystem.
type rootIdentity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

func (s *Store) openImageRoot(path string, mode openMode) error {
	stateID, err := readStoreID(s.state.root)
	if err != nil {
		return fmt.Errorf("read native state store identity: %w", err)
	}

	if path == "" {
		if stateID.ID != "" {
			return errors.New("native state root requires its paired imagestore")
		}

		return nil
	}

	// A missing mount must not leave new lock or store files beneath the mount.
	image, err := lockRoot(path, mode == openCreate && stateID.ID == "")
	if err != nil {
		return fmt.Errorf("open separate native image store: %w", err)
	}

	s.image = image
	s.root = image.root

	if err := separateRoots(s.state.root.Name(), image.root.Name()); err != nil {
		return err
	}

	if _, err := s.state.root.Lstat(formatPath); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return err
		}

		return errors.New("native state root already contains an image store")
	}

	imageID, err := readStoreID(image.root)
	if err != nil {
		return fmt.Errorf("read native image store identity: %w", err)
	}

	if imageID.Pending != nil || imageID.Wiping || stateID.ReservedFor != nil {
		return errors.New("native imagestore contains a state root identity")
	}

	switch {
	case stateID.Wiping:
		if mode != openWipe || stateID.Pending == nil {
			return errors.New("resume the interrupted native store wipe with crio wipe --force")
		}

		if stateID.ImageWiped {
			if imageID.ID != "" && imageID.ID != stateID.ID {
				return errors.New("native imagestore changed during an incomplete wipe")
			}
		} else if err := s.matchPendingRoot(&stateID, &imageID); err != nil {
			return err
		}

		s.wiping = true

		return nil
	case imageID.ReservedFor != nil:
		if mode != openCreate {
			return errors.New("native imagestore has an incomplete pairing reservation")
		}

		identity, err := readRootIdentity(s.state.root)
		if err != nil {
			return err
		}

		if stateID.ID != "" && stateID.ID != imageID.ID ||
			stateID.ID == "" && identity != *imageID.ReservedFor {
			return errors.New("native imagestore is reserved for another state root")
		}

		return s.finishPairReservation(imageID.ID)
	case stateID.Pending != nil:
		if mode != openCreate {
			return errors.New(
				"native store pairing needs to be completed by opening the store for writing",
			)
		}

		if err := s.matchPendingRoot(&stateID, &imageID); err != nil {
			return err
		}

		return s.completePair(stateID.ID)
	case stateID.ID == "" && imageID.ID == "" && mode == openCreate:
		return s.initializePair()
	case stateID.ID == "" || stateID.ID != imageID.ID:
		return errors.New(
			"native state root and imagestore have missing or different store identities",
		)
	default:
		return nil
	}
}

func readStoreID(root *os.Root) (storeID, error) {
	var id storeID

	err := readJSON(root, storeIDPath, &id)
	if errors.Is(err, fs.ErrNotExist) {
		return storeID{}, nil
	}

	if err != nil {
		return storeID{}, err
	}

	if id.ID == "" {
		return storeID{}, errors.New("empty native store identity")
	}

	return id, nil
}

func separateRoots(state, image string) error {
	state, err := filepath.EvalSymlinks(state)
	if err != nil {
		return err
	}

	image, err = filepath.EvalSymlinks(image)
	if err != nil {
		return err
	}

	return ValidateSplitRoots(state, image)
}

// ValidateSplitRoots checks two canonical storage paths without opening them.
func ValidateSplitRoots(state, image string) error {
	for _, paths := range [][2]string{{state, image}, {image, state}} {
		rel, err := filepath.Rel(paths[0], paths[1])
		if err != nil {
			return err
		}

		dir, _, _ := strings.Cut(rel, string(os.PathSeparator))
		switch dir {
		case ".", containersDirectory, layersDirectory, stagingDirectory, "store":
			return errors.New("native state root and imagestore overlap a managed directory")
		}
	}

	return nil
}

func (s *Store) initializePair() error {
	// The initial pair may only claim an image root without any image data.
	var version int

	err := readJSON(s.root, formatPath, &version)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := s.initialize(); err != nil {
			return fmt.Errorf("prepare empty native imagestore: %w", err)
		}
	case err != nil:
		return err
	case version != formatVersion:
		return fmt.Errorf("unsupported native store format %d", version)
	default:
		if err := s.requireEmptyStore(true); err != nil {
			return err
		}
	}

	identity, err := readRootIdentity(s.state.root)
	if err != nil {
		return err
	}

	// Reserve the image root before publishing the pending state marker.
	// Either root can identify the original pairing after an interruption.
	id := rand.Text()
	if err := writeJSON(s.image.root, storeIDPath, &storeID{
		ID: id, ReservedFor: &identity,
	}); err != nil {
		return err
	}

	return s.finishPairReservation(id)
}

func (s *Store) finishPairReservation(id string) error {
	identity, err := readRootIdentity(s.image.root)
	if err != nil {
		return err
	}

	if err := writeJSON(
		s.state.root,
		storeIDPath,
		&storeID{ID: id, Pending: &identity},
	); err != nil {
		return err
	}

	return s.completePair(id)
}

func (s *Store) completePair(id string) error {
	pair := storeID{ID: id}
	if err := writeJSON(s.image.root, storeIDPath, &pair); err != nil {
		return err
	}

	return writeJSON(s.state.root, storeIDPath, &pair)
}

func (s *Store) matchPendingRoot(state, image *storeID) error {
	if image.ID != "" {
		if image.ID != state.ID {
			return errors.New("native imagestore changed during an incomplete pairing operation")
		}

		return nil
	}

	identity, err := readRootIdentity(s.image.root)
	if err != nil {
		return err
	}

	if identity != *state.Pending {
		return errors.New("native imagestore changed during an incomplete pairing operation")
	}

	return nil
}

func readRootIdentity(root *os.Root) (rootIdentity, error) {
	dir, err := root.Open(".")
	if err != nil {
		return rootIdentity{}, err
	}
	defer dir.Close()

	var info unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &info); err != nil {
		return rootIdentity{}, err
	}

	return rootIdentity{Device: info.Dev, Inode: info.Ino}, nil
}

package native

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	digest "github.com/opencontainers/go-digest"
)

// publishBlob preserves an already valid inode. A different inode containing
// the same bytes might not have reached disk yet and can have existing readers.
func (s *Store) publishBlob(staged, path string) error {
	id := digest.NewDigestFromEncoded(digest.SHA256, filepath.Base(path))
	if err := validateDigest(id); err != nil {
		return err
	}

	incoming, err := s.root.Lstat(staged)
	if err != nil {
		return err
	}

	if !incoming.Mode().IsRegular() {
		return fmt.Errorf("expected a regular staged blob at %s", staged)
	}

	if err := s.root.Link(staged, path); !errors.Is(err, fs.ErrExist) {
		return err
	}

	valid, err := s.publishedBlobMatches(path, id, incoming.Size())
	if err != nil || valid {
		return err
	}

	// Repair a proven-corrupt blob using a complete and synced replacement.
	// The catalog may still refer to the old path before this pull commits.
	file, err := openBlob(s.root, staged, incoming.Size())
	if err != nil {
		return err
	}

	valid, err = verifyBlobDigest(file, id)
	if err != nil {
		return errors.Join(err, file.Close())
	}

	if !valid {
		return errors.Join(fmt.Errorf("staged blob does not match %s", id), file.Close())
	}

	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}

	return s.root.Rename(staged, path)
}

func (s *Store) publishedBlobMatches(path string, id digest.Digest, size int64) (bool, error) {
	info, err := s.root.Lstat(path)
	if err != nil {
		return false, err
	}

	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("expected a regular published blob at %s", path)
	}

	if info.Size() != size {
		return false, nil
	}

	file, err := openBlob(s.root, path, size)
	if err != nil {
		return false, err
	}

	valid, err := verifyBlobDigest(file, id)

	return valid, errors.Join(err, file.Close())
}

func verifyBlobDigest(file *os.File, id digest.Digest) (bool, error) {
	verifier := id.Verifier()

	_, err := io.Copy(verifier, file)

	return err == nil && verifier.Verified(), err
}

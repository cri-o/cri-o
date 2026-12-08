package native

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

func (s *Store) artifactMountSource(
	ctx context.Context,
	containerID string,
	source artifactSource,
	desc *oci.Descriptor,
) (_ string, retErr error) {
	relative := source.blobPath(desc.Digest)

	file, err := openBlob(source.root, relative, desc.Size)
	if err != nil {
		return "", err
	}
	defer func() { retErr = errors.Join(retErr, file.Close()) }()

	info, err := file.Stat()
	if err != nil {
		return "", err
	}

	readable := info.Mode().Perm()&0o004 != 0
	path := filepath.Join(source.root.Name(), relative)

	if source.root == s.root {
		if err := verifyArtifactMount(ctx, file, io.Discard, desc); err != nil {
			return "", err
		}

		if !readable {
			// A bind mount exposes the file directly. Its parent directories
			// remain private to the store.
			if err := file.Chmod(0o444); err != nil {
				return "", err
			}

			return path, file.Sync()
		}

		return path, nil
	}

	if !readable {
		return s.copyArtifactMount(ctx, containerID, file, desc)
	}

	return path, verifyArtifactMount(ctx, file, io.Discard, desc)
}

func (s *Store) copyArtifactMount(
	ctx context.Context,
	containerID string,
	input io.Reader,
	desc *oci.Descriptor,
) (path string, retErr error) {
	if _, err := s.container(containerID); err != nil {
		return "", err
	}

	work, err := s.state.root.OpenRoot(filepath.Join(containersDirectory, containerID))
	if err != nil {
		return "", err
	}
	defer work.Close()

	const directory = "artifact-mounts"
	if err := work.MkdirAll(directory, 0o700); err != nil {
		return "", err
	}

	target := filepath.Join(directory, desc.Digest.Encoded())

	staged := target + ".tmp"
	if err := work.Remove(staged); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}

	file, err := work.OpenFile(staged, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}

	defer func() {
		if retErr != nil {
			if err := work.Remove(staged); err != nil && !errors.Is(err, fs.ErrNotExist) {
				retErr = errors.Join(retErr, err)
			}
		}
	}()

	if err := verifyArtifactMount(ctx, input, file, desc); err != nil {
		return "", errors.Join(err, file.Close())
	}

	if err := errors.Join(file.Chmod(0o444), file.Sync(), file.Close()); err != nil {
		return "", err
	}

	if err := work.Rename(staged, target); err != nil {
		return "", err
	}

	for _, directory := range []string{directory, "."} {
		dir, err := work.Open(directory)
		if err != nil {
			return "", err
		}

		if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
			return "", err
		}
	}

	return filepath.Join(work.Name(), target), nil
}

func verifyArtifactMount(
	ctx context.Context, input io.Reader, output io.Writer, desc *oci.Descriptor,
) error {
	verifier := desc.Digest.Verifier()
	reader := io.LimitReader(contextReader{ctx: ctx, Reader: input}, desc.Size)

	n, err := io.Copy(io.MultiWriter(output, verifier), reader)
	if err != nil {
		return err
	}

	if n != desc.Size || !verifier.Verified() {
		return fmt.Errorf(
			"%w: additional artifact blob %s does not match its digest",
			ErrInvalidArtifact,
			desc.Digest,
		)
	}

	return nil
}

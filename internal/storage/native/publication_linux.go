package native

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const imageBlobsDirectory = "store/blobs/sha256"

// syncedImageStage holds private, verified data whose writes reached disk
// before any destination paths can be published.
type syncedImageStage struct {
	root *os.Root
}

// syncImageStage flushes the image filesystem before taking Store.mu. The
// caller must finish all work that writes to staging before invoking it.
func syncImageStage(ctx context.Context, staging *os.Root) (syncedImageStage, error) {
	if err := ctx.Err(); err != nil {
		return syncedImageStage{}, err
	}

	dir, err := staging.Open(".")
	if err != nil {
		return syncedImageStage{}, err
	}

	if err := errors.Join(unix.Syncfs(int(dir.Fd())), dir.Close()); err != nil {
		return syncedImageStage{}, fmt.Errorf("sync staged native image: %w", err)
	}

	return syncedImageStage{root: staging}, nil
}

// publishSynced links or renames staged objects into their store directories
// and persists the new directory entries before any references become visible.
// The caller must hold Store.mu for writing.
func (s *Store) publishSynced(staging syncedImageStage, directories ...string) error {
	published := false

	for _, directory := range directories {
		if _, err := staging.root.Lstat(directory); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}

		if err := s.publish(staging.root, directory); err != nil {
			return err
		}

		// If publication created a parent, its link must be durable too.
		for path := directory; path != "."; path = filepath.Dir(path) {
			if err := syncImageDirectory(s.root, path); err != nil {
				return err
			}
		}

		published = true
	}

	if published {
		return syncImageDirectory(s.root, ".")
	}

	return nil
}

func syncImageDirectory(root *os.Root, path string) error {
	dir, err := root.Open(path)
	if err != nil {
		return err
	}

	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return fmt.Errorf("sync published native image directory %s: %w", path, err)
	}

	return nil
}

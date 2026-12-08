package native

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	archive "github.com/moby/go-archive"
	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

// CreateCheckpointStaging creates private state that startup recovery can reap.
func (s *Store) CreateCheckpointStaging() (string, error) {
	return os.MkdirTemp(filepath.Join(s.state.root.Name(), containersDirectory), creatingContainer)
}

// RootfsChanges returns checkpoint-compatible changes relative to the image
// the container leased. The caller must keep the container frozen while it
// compares and archives its root filesystem.
func (s *Store) RootfsChanges(id string) (_ []archive.Change, retErr error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	record, err := s.container(id)
	if err != nil {
		return nil, err
	}

	dir := s.containerPath(id)
	merged := filepath.Join(dir, mergedDirectory)

	if mounted, err := mountedOverlay(merged); err != nil {
		return nil, err
	} else if !mounted {
		return nil, fmt.Errorf("native container %s root filesystem is not mounted", id)
	}

	image, err := s.loadImageAt(record.ImageOrigin, &record.Image)
	if err != nil {
		return nil, err
	}

	baseline, stage, err := s.mountEphemeralImage(image, record.Mappings)
	if err != nil {
		return nil, fmt.Errorf("mount checkpoint baseline for %s: %w", id, err)
	}
	defer func() { retErr = errors.Join(retErr, clearMappedMounts(stage)) }()

	changes, err := archive.ChangesDirs(merged, baseline)
	if err != nil {
		return nil, fmt.Errorf("compare native root filesystem for %s: %w", id, err)
	}

	return addCopiedUpFiles(merged, filepath.Join(dir, diffDirectory), changes)
}

type checkpointImageLease struct {
	descriptor oci.Descriptor
	id         digest.Digest
	origin     string
}

// MountCheckpointImage mounts the exact inspected image read-only and leases
// it until the returned cleanup function releases the mount.
func (s *Store) MountCheckpointImage(image *Image) (path string, cleanup func() error, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if image != nil && image.MetadataOnly() {
		return "", nil, errors.New("checkpoint input requires local image layers")
	}

	published, err := s.publishedImage(image)
	if err != nil {
		return "", nil, err
	}

	path, stage, err := s.mountEphemeralImage(published, nil)
	if err != nil {
		return "", nil, err
	}

	if s.checkpointMounts == nil {
		s.checkpointMounts = make(map[string]*checkpointImageLease)
	}

	s.checkpointMounts[stage] = &checkpointImageLease{
		descriptor: published.Descriptor,
		id:         published.ID(),
		origin:     published.origin,
	}

	return path, func() error { return s.releaseCheckpointImage(stage) }, nil
}

func (s *Store) releaseCheckpointImage(stage string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.checkpointMounts[stage]; !ok {
		return nil
	}

	if err := clearMappedMounts(stage); err != nil {
		return err
	}

	delete(s.checkpointMounts, stage)

	return s.collectGarbage()
}

func (s *Store) closeCheckpointMounts() error {
	var failures []error

	for stage := range s.checkpointMounts {
		if err := clearMappedMounts(stage); err != nil {
			failures = append(failures, err)

			continue
		}

		delete(s.checkpointMounts, stage)
	}

	return errors.Join(failures...)
}

func (s *Store) mountEphemeralImage(
	image *Image,
	mappings *IDMappings,
) (_, _ string, retErr error) {
	lowers, err := s.lowerDirs(image)
	if err != nil {
		return "", "", err
	}

	stage, err := os.MkdirTemp(filepath.Join(s.root.Name(), "staging"), mappedMountPrefix)
	if err != nil {
		return "", "", err
	}

	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, clearMappedMounts(stage))
		}
	}()

	for len(lowers) < 2 {
		empty := filepath.Join(stage, fmt.Sprintf("lower%d", len(lowers)))
		if err := os.Mkdir(empty, 0o755); err != nil {
			return "", "", err
		}

		lowers = append(lowers, empty)
	}

	baseline := filepath.Join(stage, mergedDirectory)
	if err := os.Mkdir(baseline, 0o700); err != nil {
		return "", "", err
	}

	if err := s.mountMappedOverlay(baseline, lowers, "", "", mappings); err != nil {
		return "", "", err
	}

	return baseline, stage, nil
}

func addCopiedUpFiles(merged, upper string, changes []archive.Change) ([]archive.Change, error) {
	paths := make(map[string]bool, len(changes))
	for _, change := range changes {
		paths[change.Path] = true
	}

	err := filepath.WalkDir(upper, func(path string, _ fs.DirEntry, err error) error {
		if err != nil || path == upper {
			return err
		}

		relative, err := filepath.Rel(upper, path)
		if err != nil {
			return err
		}

		changePath := "/" + relative
		if paths[changePath] {
			return nil
		}

		// Directory comparison has already identified deletions and opaque
		// paths. Remaining upper entries may have a restored mtime or
		// changed metadata that doesn't show up in the stat comparison.
		if _, err := os.Lstat(filepath.Join(merged, relative)); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}

		changes = append(changes, archive.Change{Path: changePath, Kind: archive.ChangeModify})

		return nil
	})
	if err != nil {
		return nil, err
	}

	return changes, nil
}

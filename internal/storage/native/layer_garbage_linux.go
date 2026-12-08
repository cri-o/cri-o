package native

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/moby/sys/mountinfo"
	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

const layerGarbagePrefix = "gc-layer-"

func (s *Store) sweepLayers(retained map[string]bool) error {
	root, err := filepath.EvalSymlinks(s.root.Name())
	if err != nil {
		return err
	}

	mounts, err := mountinfo.GetMounts(func(info *mountinfo.Info) (bool, bool) {
		relevant := info.Mountpoint == filepath.Join(root, stagingDirectory) ||
			info.Mountpoint == filepath.Join(root, layersDirectory)

		return !relevant, relevant
	})
	if err != nil {
		return err
	}

	if len(mounts) != 0 {
		return fmt.Errorf("unexpected mount in native layer collection at %s", mounts[0].Mountpoint)
	}

	staging, err := fs.ReadDir(s.root.FS(), stagingDirectory)
	if err != nil {
		return err
	}

	var interrupted []string

	for _, entry := range staging {
		id, found := strings.CutPrefix(entry.Name(), layerGarbagePrefix)
		if found && digest.NewDigestFromEncoded(digest.SHA256, id).Validate() == nil {
			interrupted = append(interrupted, filepath.Join(stagingDirectory, entry.Name()))
		}
	}

	// A later pull may have republished the same chain after an earlier
	// failed removal. Empty old garbage before reusing its names.
	if err := s.removeLayerGarbage(interrupted); err != nil {
		return err
	}

	staged, err := s.stageUnusedLayers(retained)

	return errors.Join(err, s.removeLayerGarbage(staged))
}

func (s *Store) stageUnusedLayers(retained map[string]bool) ([]string, error) {
	layers, err := fs.ReadDir(s.root.FS(), layersDirectory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	var (
		staged   []string
		failures []error
	)

	for _, entry := range layers {
		name := entry.Name()
		if retained[name] || digest.NewDigestFromEncoded(digest.SHA256, name).Validate() != nil {
			continue
		}

		source := filepath.Join(layersDirectory, name)
		destination := filepath.Join(stagingDirectory, layerGarbagePrefix+name)

		if err := rejectMountsBelow(s.root, source); err != nil {
			failures = append(failures, err)

			continue
		}

		if err := s.root.Rename(source, destination); err != nil {
			failures = append(
				failures,
				fmt.Errorf("stage removal of native layer %s: %w", name, err),
			)

			continue
		}

		staged = append(staged, destination)
	}

	if len(staged) > 0 {
		s.cachedLayerUsage.Store(nil)
	}

	return staged, errors.Join(failures...)
}

func (s *Store) removeLayerGarbage(paths []string) error {
	if len(paths) == 0 {
		return nil
	}

	// Both parents must persist the move before a crash can interrupt
	// recursive deletion. Otherwise the published name could reappear
	// pointing at a partially removed tree.
	if err := errors.Join(
		s.syncLayerDirectory(layersDirectory),
		s.syncLayerDirectory(stagingDirectory),
	); err != nil {
		return fmt.Errorf("sync staged native layer removals: %w", err)
	}

	var failures []error

	for _, path := range paths {
		if err := rejectMountsBelow(s.root, path); err != nil {
			failures = append(failures, err)

			continue
		}

		if err := s.root.RemoveAll(path); err != nil {
			failures = append(failures, err)
		}
	}

	return errors.Join(failures...)
}

func (s *Store) replaceMissingLayer(staged, path, name string) error {
	if s.pullLayers[name] != nil {
		return errors.New("layer is leased by an active pull")
	}

	records, err := s.containers()
	if err != nil {
		return err
	}

	_, leased, err := s.markLiveContent(&oci.Index{}, records)
	if err != nil {
		return err
	}

	if leased[name] {
		return errors.New(
			"layer is leased by a container or checkpoint mount; remove the lease before repulling",
		)
	}

	if err := rejectMountsBelow(s.root, path); err != nil {
		return err
	}

	// The old tree is already incomplete. A fresh verified tree can replace it.
	if err := s.root.RemoveAll(path); err != nil {
		return err
	}

	s.cachedLayerUsage.Store(nil)

	return s.root.Rename(staged, path)
}

func (s *Store) syncLayerDirectory(path string) error {
	dir, err := s.root.Open(path)
	if err != nil {
		return err
	}

	return errors.Join(dir.Sync(), dir.Close())
}

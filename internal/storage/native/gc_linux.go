package native

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sirupsen/logrus"
)

// RemoveImage removes every reference to the requested image ID.
func (s *Store) RemoveImage(ctx context.Context, ref string) error {
	return s.removeImage(ctx, ref, false)
}

// RemoveImageByName removes aliases of the manifest selected by name.
func (s *Store) RemoveImageByName(ctx context.Context, name string) error {
	return s.removeImage(ctx, name, true)
}

func (s *Store) removeImage(ctx context.Context, ref string, byName bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	index, err := readIndex(s.root, indexPath)
	if err != nil {
		return err
	}

	image, _, err := s.findPublishedImage(ctx, ref, true)
	if errors.Is(err, ErrImageUnknown) {
		if s.indexSyncPending {
			if err := s.writeIndex(index); err != nil {
				return err
			}
		}

		return s.retryGarbageCollection()
	}

	if err != nil {
		return err
	}

	records, err := s.containers()
	if err != nil {
		return err
	}

	for _, record := range records {
		if record.ImageID == image.ID() {
			return fmt.Errorf("%s is used by container %s: %w", ref, record.ID, ErrImageInUse)
		}

		for i := range record.Volumes {
			if record.Volumes[i].ImageID == image.ID() {
				return fmt.Errorf(
					"%s is used as a volume by container %s: %w",
					ref,
					record.ID,
					ErrImageInUse,
				)
			}
		}
	}

	for _, mount := range s.checkpointMounts {
		if mount.id == image.ID() {
			return fmt.Errorf("%s is mounted for checkpoint restore: %w", ref, ErrImageInUse)
		}
	}

	remove := make(map[contentIdentity]bool)

	if byName {
		remove[identifyContent(&image.Descriptor)] = true
	} else {
		images, err := s.images(ctx, s.root, index, nil, true)
		if err != nil {
			return err
		}

		for _, candidate := range images {
			if candidate.ID() == image.ID() {
				remove[identifyContent(&candidate.Descriptor)] = true
			}
		}
	}

	index.Manifests = slices.DeleteFunc(index.Manifests, func(desc oci.Descriptor) bool {
		return remove[identifyContent(&desc)]
	})

	hasAdditional, err := s.hasAdditionalImage(ctx, image.ID())
	if err := ctx.Err(); err != nil {
		return err
	}

	// A damaged read-only catalog cannot establish that the image is absent.
	if hasAdditional || err != nil {
		if byName {
			setMask(index, manifestMaskPrefix+image.Descriptor.Digest.Encoded())
		} else {
			setImageMask(index, image.ID())
		}
	}

	s.gcPending = true
	if err := s.writeIndex(index); err != nil {
		return err
	}

	return s.collect(index, records)
}

// RetryImageCleanup finishes reclamation for a publication that has already
// been removed from the catalog.
func (s *Store) RetryImageCleanup() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.retryGarbageCollection()
}

func (s *Store) retryGarbageCollection() error {
	if !s.gcPending {
		entries, err := fs.ReadDir(s.root.FS(), stagingDirectory)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}

		if err != nil {
			return err
		}

		if !slices.ContainsFunc(entries, func(entry fs.DirEntry) bool {
			id, found := strings.CutPrefix(entry.Name(), layerGarbagePrefix)

			return found && digest.NewDigestFromEncoded(digest.SHA256, id).Validate() == nil
		}) {
			return nil
		}
	}

	return s.collectGarbage()
}

func (s *Store) collectGarbage() error {
	index, err := readIndex(s.root, indexPath)
	if err != nil {
		return err
	}

	records, err := s.containers()
	if err != nil {
		return err
	}

	return s.collect(index, records)
}

// repairImageIndex removes missing unleased publications. Unreadable records can
// still refer to live content and are retained for repair.
func (s *Store) repairImageIndex() error {
	index, err := readIndex(s.root, indexPath)
	if err != nil {
		return err
	}

	records, err := s.containers()
	if err != nil {
		return err
	}

	leased := make(map[contentIdentity]bool, len(records))
	for _, record := range records {
		if record.ImageOrigin == "" {
			leased[identifyContent(&record.Image)] = true
		}

		for i := range record.Volumes {
			if record.Volumes[i].ImageOrigin == "" {
				leased[identifyContent(&record.Volumes[i].Image)] = true
			}
		}

		for i := range record.Artifacts {
			lease := &record.Artifacts[i]
			if lease.Origin == "" {
				leased[identifyContent(&lease.Descriptor)] = true
			}
		}
	}

	// Aliases with the same digest normally carry an identical descriptor.
	// Cache by size as well so a broken alias cannot hide behind a good one.
	checked := make(map[contentIdentity]error, len(index.Manifests))
	kept := make([]oci.Descriptor, 0, len(index.Manifests))

	for i := range index.Manifests {
		desc := &index.Manifests[i]
		key := identifyContent(desc)

		err, seen := checked[key]
		if !seen {
			err = s.checkImage(desc)
			checked[key] = err
		}

		switch {
		case err == nil:
			kept = append(kept, *desc)
		case errors.Is(err, fs.ErrNotExist) && !leased[key]:
			continue
		default:
			if !seen {
				logrus.WithError(err).WithField("image", desc.Digest).
					Warn("Preserving unreadable native image during startup")
			}

			kept = append(kept, *desc)
		}
	}

	if len(kept) == len(index.Manifests) {
		return nil
	}

	index.Manifests = kept

	return s.writeIndex(index)
}

func (s *Store) collect(index *oci.Index, records []*Container) error {
	if s.indexSyncPending {
		if err := s.writeIndex(index); err != nil {
			return err
		}
	}

	for id := range s.pendingRecordSync {
		if err := s.syncContainerRecord(id); err != nil {
			return err
		}
	}

	blobs, layers, err := s.markLiveContent(index, records)
	if err != nil {
		s.gcPending = true

		logrus.WithError(err).Warn("Deferring native storage garbage collection")

		return nil
	}

	// Pulls can hold layers that were just unpublished.
	for layer, lease := range s.pullLayers {
		if !layers[layer] {
			lease.gcPending = true
			layers[layer] = true
		}
	}

	err = errors.Join(s.sweep("store/blobs/sha256", blobs), s.sweepLayers(layers))
	s.gcPending = err != nil

	return err
}

func (s *Store) markLiveContent(
	index *oci.Index,
	records []*Container,
) (blobs, layers map[string]bool, _ error) {
	blobs = make(map[string]bool)
	layers = make(map[string]bool)

	images := make(map[contentIdentity]bool)

	mark := func(desc *oci.Descriptor) error {
		if err := s.markStoredSignatures(desc, blobs); err != nil {
			return err
		}

		if artifactOwnerOf(desc) != "" {
			return s.markArtifact(desc, blobs)
		}

		identity := identifyContent(desc)
		if images[identity] {
			return nil
		}

		load := func(d *oci.Descriptor, value any) error {
			if err := s.readBlob(d, value); err != nil {
				return err
			}

			blobs[d.Digest.Encoded()] = true

			return nil
		}

		manifest, err := resolveManifest(desc, load)
		if err != nil {
			return err
		}

		var config oci.Image
		if err := load(&manifest.Config, &config); err != nil {
			return err
		}

		if config.RootFS.Type != "layers" || len(config.RootFS.DiffIDs) != len(manifest.Layers) {
			return errors.New("manifest layers do not match image rootfs")
		}

		images[identity] = true
		if identity.metadataOnly {
			return nil
		}

		var chain digest.Digest

		for _, diffID := range config.RootFS.DiffIDs {
			if err := validateDigest(diffID); err != nil {
				return err
			}

			chain = nextChain(chain, diffID)
			layers[chain.Encoded()] = true
		}

		return nil
	}

	for i := range index.Manifests {
		if err := mark(&index.Manifests[i]); err != nil {
			return nil, nil, fmt.Errorf("mark image %s: %w", index.Manifests[i].Digest, err)
		}
	}

	for _, record := range records {
		if err := record.visitLocalContent(mark); err != nil {
			return nil, nil, fmt.Errorf("mark content leased by container %s: %w", record.ID, err)
		}
	}

	for stage, mount := range s.checkpointMounts {
		if mount.origin == "" {
			if err := mark(&mount.descriptor); err != nil {
				return nil, nil, fmt.Errorf("mark checkpoint mount %s: %w", stage, err)
			}
		}
	}

	return blobs, layers, nil
}

func (s *Store) sweep(directory string, retained map[string]bool) error {
	entries, err := fs.ReadDir(s.root.FS(), directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	var failures []error

	for _, entry := range entries {
		id := digest.NewDigestFromEncoded(digest.SHA256, entry.Name())
		if id.Validate() != nil || retained[entry.Name()] {
			continue
		}

		if err := s.root.RemoveAll(filepath.Join(directory, entry.Name())); err != nil {
			failures = append(failures, err)
		}
	}

	return errors.Join(failures...)
}

func (s *Store) clearStaging() error {
	if err := s.clearContainerStaging(); err != nil {
		return err
	}

	entries, err := fs.ReadDir(s.root.FS(), "staging")
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "image-") || strings.HasPrefix(entry.Name(), "import-") {
			if err := s.root.RemoveAll(filepath.Join("staging", entry.Name())); err != nil {
				return err
			}
		}
	}

	entries, err = fs.ReadDir(s.run.FS(), containersDirectory)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		id := entry.Name()
		if !entry.IsDir() || validContainerID(id) != nil {
			continue
		}

		path := filepath.Join(containersDirectory, id)
		if _, err := s.state.root.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			if err := s.run.RemoveAll(path); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}

	return nil
}

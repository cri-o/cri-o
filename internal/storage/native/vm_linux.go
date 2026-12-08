package native

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

const metadataOnlyAnnotation = "io.cri-o.native.metadata-only"

func imageMetadataOnly(desc *oci.Descriptor) bool {
	return desc.Annotations[metadataOnlyAnnotation] == "true"
}

func setImageMetadataOnly(desc *oci.Descriptor, enabled bool) {
	if !enabled {
		delete(desc.Annotations, metadataOnlyAnnotation)

		return
	}

	if desc.Annotations == nil {
		desc.Annotations = make(map[string]string)
	}

	desc.Annotations[metadataOnlyAnnotation] = "true"
}

// ImageStatusForSandbox resolves an image from the given sandbox's VM records.
func (s *Store) ImageStatusForSandbox(ctx context.Context, sandboxID, ref string) (*Image, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	record, err := s.container(sandboxID)
	if err != nil {
		return nil, err
	}

	image, err := s.findImageIn(ctx, s.root, &oci.Index{Manifests: record.VMImages}, ref, nil)
	if err != nil {
		return nil, err
	}

	image.sandboxID = sandboxID

	return image, nil
}

// ListSandboxImages returns the VM image records owned by one sandbox.
func (s *Store) ListSandboxImages(ctx context.Context, sandboxID string) ([]*Image, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	record, err := s.container(sandboxID)
	if err != nil {
		return nil, err
	}

	images, err := s.images(ctx, s.root, &oci.Index{Manifests: record.VMImages}, nil, false)
	if err != nil {
		return nil, err
	}

	for _, image := range images {
		image.sandboxID = sandboxID
	}

	return images, nil
}

// RemoveSandboxImage drops a VM image's aliases from its owning sandbox.
func (s *Store) RemoveSandboxImage(ctx context.Context, sandboxID, ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	record, err := s.container(sandboxID)
	if err != nil {
		return err
	}

	index := &oci.Index{Manifests: record.VMImages}

	image, err := s.findImageIn(ctx, s.root, index, ref, nil)
	if errors.Is(err, ErrImageUnknown) {
		if err := s.syncContainerRecord(sandboxID); err != nil {
			return err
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

	for _, container := range records {
		if container.ImageSandbox == sandboxID && container.ImageID == image.ID() {
			return fmt.Errorf("%s is used by container %s: %w", ref, container.ID, ErrImageInUse)
		}
	}

	remaining := make([]oci.Descriptor, 0, len(record.VMImages))
	for i := range record.VMImages {
		desc := &record.VMImages[i]

		candidate, err := s.loadImage(desc)
		if err != nil {
			return err
		}

		if candidate.ID() != image.ID() {
			remaining = append(remaining, *desc)
		}
	}

	record.VMImages = remaining

	s.gcPending = true
	if err := s.writeContainerRecord(record); err != nil {
		return err
	}

	return s.collectGarbage()
}

// commitRuntimePull publishes manifest, config, and signatures without a global
// image registration. The caller must hold Store.mu for writing.
func (s *Store) commitRuntimePull(
	ctx context.Context,
	staging syncedImageStage,
	desc *oci.Descriptor,
	refs []string,
	sandboxID string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if !imageMetadataOnly(desc) || artifactOwnerOf(desc) != "" {
		return errors.New("expected a metadata-only VM image")
	}

	record, err := s.container(sandboxID)
	if err != nil {
		return err
	}

	index := &oci.Index{Manifests: record.VMImages}
	setImageRefs(index, desc, refs)

	if err := s.publishSynced(staging, imageBlobsDirectory); err != nil {
		return err
	}

	record.VMImages = index.Manifests

	return s.writeContainerRecord(record)
}

func (s *Store) writeContainerRecord(record *Container) error {
	path := filepath.Join(containersDirectory, record.ID, containerMetadata)

	err := writeJSON(s.state.root, path, record)
	if err != nil {
		if s.pendingRecordSync == nil {
			s.pendingRecordSync = make(map[string]bool)
		}

		s.pendingRecordSync[record.ID] = true
	} else {
		delete(s.pendingRecordSync, record.ID)
	}

	return err
}

func (s *Store) syncContainerRecord(id string) error {
	dir, err := s.state.root.Open(filepath.Join(containersDirectory, id))
	if errors.Is(err, os.ErrNotExist) {
		// A deletion syncs the container parent before collecting its content.
		delete(s.pendingRecordSync, id)

		return nil
	}

	if err != nil {
		return err
	}

	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return err
	}

	delete(s.pendingRecordSync, id)

	return nil
}

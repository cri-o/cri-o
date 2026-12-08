package native

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
)

type contentIdentity struct {
	digest       digest.Digest
	size         int64
	mediaType    string
	platformPath string
	owner        ArtifactOwner
	metadataOnly bool
}

func identifyContent(desc *oci.Descriptor) contentIdentity {
	return contentIdentity{
		digest: desc.Digest, size: desc.Size, mediaType: desc.MediaType,
		owner: artifactOwnerOf(desc), metadataOnly: imageMetadataOnly(desc),
		platformPath: desc.Annotations[platformPath],
	}
}

// Check verifies the published and leased manifests, configs and unpacked layer metadata.
func (s *Store) Check(ctx context.Context) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var layout oci.ImageLayout
	if err := readJSON(s.root, layoutPath, &layout); err != nil {
		return fmt.Errorf("read native OCI layout: %w", err)
	}

	if layout.Version != oci.ImageLayoutVersion {
		return fmt.Errorf("unsupported native OCI layout version %q", layout.Version)
	}

	index, err := readIndex(s.root, indexPath)
	if err != nil {
		return fmt.Errorf("read native index: %w", err)
	}

	records, err := s.containers()
	if err != nil {
		return err
	}

	type attachmentIdentity struct {
		subject contentIdentity
		digest  string
		size    string
	}

	visited := make(map[contentIdentity]bool)
	attachments := make(map[attachmentIdentity]bool)

	var failures []error

	check := func(desc *oci.Descriptor) error {
		if err := ctx.Err(); err != nil {
			return err
		}

		key := identifyContent(desc)
		if !visited[key] {
			if err := s.checkImage(desc); err != nil {
				failures = append(failures, fmt.Errorf("content %s: %w", desc.Digest, err))
			}

			visited[key] = true
		}

		attachment := attachmentIdentity{
			subject: key,
			digest:  desc.Annotations[signatureSetDigest],
			size:    desc.Annotations[signatureSetSize],
		}
		if !attachments[attachment] {
			if err := checkStoredSignatures(s.root, desc); err != nil {
				failures = append(failures, fmt.Errorf("signatures for %s: %w", desc.Digest, err))
			}

			attachments[attachment] = true
		}

		return nil
	}

	for i := range index.Manifests {
		if err := check(&index.Manifests[i]); err != nil {
			return err
		}
	}

	for _, record := range records {
		if err := record.visitLocalContent(check); err != nil {
			return err
		}
	}

	for _, mount := range s.checkpointMounts {
		if mount.origin == "" {
			if err := check(&mount.descriptor); err != nil {
				return err
			}
		}
	}

	return errors.Join(failures...)
}

func (s *Store) checkImage(desc *oci.Descriptor) error {
	if artifactOwnerOf(desc) != "" {
		return s.checkArtifact(desc)
	}

	image, err := s.loadImage(desc)
	if err != nil {
		return err
	}

	return checkImageLayers(s.root, image)
}

func checkImageLayers(root *os.Root, image *Image) error {
	if image.MetadataOnly() {
		return nil
	}

	var parent digest.Digest

	for _, diffID := range image.Config.RootFS.DiffIDs {
		if err := validateDigest(diffID); err != nil {
			return err
		}

		chain := nextChain(parent, diffID)
		layerDir := filepath.Join(layersDirectory, chain.Encoded())

		if err := checkLayerIn(root, layerDir, diffID, parent); err != nil {
			return fmt.Errorf("read layer %s: %w", chain, err)
		}

		parent = chain
	}

	return nil
}

func (s *Store) checkLayer(path string, diffID, parent digest.Digest) error {
	return checkLayerIn(s.root, path, diffID, parent)
}

func checkLayerIn(root *os.Root, path string, diffID, parent digest.Digest) error {
	var metadata layerMetadata
	if err := readJSON(root, filepath.Join(path, "meta.json"), &metadata); err != nil {
		return err
	}

	if metadata.DiffID != diffID || metadata.Parent != parent {
		return errors.New("layer metadata does not match the image")
	}

	info, err := root.Lstat(filepath.Join(path, "diff"))
	if err != nil {
		return err
	}

	if !info.IsDir() {
		return errors.New("unpacked layer is not a directory")
	}

	return nil
}

func (s *Store) readBlob(desc *oci.Descriptor, value any) error {
	return readStoreBlob(s.root, desc, value)
}

// Wipe removes stopped containers and images while retaining the store locks.
// The caller must open the store offline and supply its configured runroot.
func (s *Store) Wipe(runRoot string) (retErr error) {
	s.pulls.Lock()
	defer s.pulls.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.run != nil {
		return errors.New("cannot wipe an open native runtime store")
	}

	if len(s.checkpointMounts) != 0 {
		return errors.New("release the remaining native checkpoint mounts before wiping the store")
	}

	if s.image != nil && s.wiping {
		id, err := readStoreID(s.state.root)
		if err != nil {
			return err
		}

		if id.ImageWiped {
			return s.wipeSplitImages()
		}
	}

	run, err := s.lockWipeRunRoot(runRoot)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, run.close()) }()

	if err := s.verifyWipeContainers(run); err != nil {
		return err
	}

	if err := s.clearMappedStaging(); err != nil {
		return err
	}

	for _, path := range []string{"store", layersDirectory, stagingDirectory} {
		mounts, err := mountsBelow(s.root, path)
		if err != nil {
			return err
		}

		if len(mounts) != 0 {
			return fmt.Errorf("cannot wipe mounted native storage at %s", mounts[0].Mountpoint)
		}
	}

	if err := s.wipeContainers(run); err != nil {
		return err
	}

	s.cachedLayerUsage.Store(nil)

	if s.image != nil {
		return s.wipeSplitImages()
	}

	if err := s.resetIndex(); err != nil {
		return err
	}

	for _, path := range []string{"store/blobs", layersDirectory, stagingDirectory} {
		if err := s.root.RemoveAll(path); err != nil {
			return fmt.Errorf("wipe %s: %w", path, err)
		}

		if err := s.root.MkdirAll(path, 0o700); err != nil {
			return fmt.Errorf("recreate %s: %w", path, err)
		}
	}

	return unix.Syncfs(int(s.state.file.Fd()))
}

func (s *Store) wipeSplitImages() error {
	id, err := readStoreID(s.state.root)
	if err != nil {
		return err
	}

	if id.ImageWiped {
		// Resync the marker before dropping the image-side identity if an
		// earlier state write returned after rename but before the directory sync.
		if err := writeJSON(s.state.root, storeIDPath, &id); err != nil {
			return err
		}

		if err := removeStoreID(s.image); err != nil {
			return err
		}

		return removeStoreID(s.state)
	}

	if !id.Wiping {
		identity, err := readRootIdentity(s.image.root)
		if err != nil {
			return err
		}

		id.Pending = &identity
		id.Wiping = true

		if err := writeJSON(s.state.root, storeIDPath, &id); err != nil {
			return err
		}
	}

	for _, path := range []string{"store", layersDirectory, stagingDirectory} {
		if err := s.root.RemoveAll(path); err != nil {
			return fmt.Errorf("wipe %s: %w", path, err)
		}
	}

	if err := unix.Syncfs(int(s.image.file.Fd())); err != nil {
		return fmt.Errorf("sync wiped native imagestore: %w", err)
	}

	id.ImageWiped = true
	if err := writeJSON(s.state.root, storeIDPath, &id); err != nil {
		return err
	}

	if err := removeStoreID(s.image); err != nil {
		return err
	}

	return removeStoreID(s.state)
}

func removeStoreID(lock *rootLock) error {
	if err := lock.root.Remove(storeIDPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	dir, err := lock.root.Open(".")
	if err != nil {
		return err
	}

	return errors.Join(dir.Sync(), dir.Close())
}

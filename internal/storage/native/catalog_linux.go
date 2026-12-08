package native

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"

	"github.com/distribution/reference"
	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sirupsen/logrus"
)

var (
	ErrImageUnknown = errors.New("native image not found")
	ErrImageInUse   = errors.New("native image is in use")
)

// Image is a local image record. Descriptor is the published manifest or
// index, while ID is the digest of the selected platform's configuration.
type Image struct {
	Descriptor oci.Descriptor
	Manifest   *oci.Manifest
	Config     *oci.Image
	References []string
	Size       uint64
	origin     string
	sandboxID  string
	manifestID digest.Digest
}

func (i *Image) ID() digest.Digest {
	if i.MetadataOnly() {
		return i.manifestID
	}

	return i.Manifest.Config.Digest
}

// MetadataOnly reports whether the image layers are fetched by the guest.
func (i *Image) MetadataOnly() bool {
	return imageMetadataOnly(&i.Descriptor)
}

// FromAdditionalStore reports whether the image is served by a read-only store.
func (i *Image) FromAdditionalStore() bool {
	return i.origin != ""
}

// ListImages returns the published images in index order.
func (s *Store) ListImages(ctx context.Context) ([]*Image, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	index, err := readIndex(s.root, indexPath)
	if err != nil {
		return nil, err
	}

	images, err := s.images(ctx, s.root, index, nil, true)
	if err != nil {
		return nil, err
	}

	if len(s.additional) == 0 {
		return images, nil
	}

	seen := make(map[string]bool)

	for i := range index.Manifests {
		desc := &index.Manifests[i]
		if artifactOwnerOf(desc) == "" {
			seen[desc.Annotations[oci.AnnotationRefName]] = true
		}
	}

	for _, additional := range s.additional {
		root := additional.root

		remoteIndex, err := readIndex(root, indexPath)
		if err != nil {
			return nil, err
		}

		readOnly, err := s.images(ctx, root, remoteIndex, index, true)
		if err != nil {
			return nil, err
		}

		for _, image := range readOnly {
			refs := image.References[:0]
			for _, ref := range image.References {
				if !seen[ref] {
					refs = append(refs, ref)
					seen[ref] = true
				}
			}

			if len(refs) != 0 {
				image.References = refs
				images = append(images, image)
			}
		}
	}

	return images, nil
}

// ImageStatus resolves a repository reference, config digest or unique ID prefix.
func (s *Store) ImageStatus(ctx context.Context, ref string) (*Image, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	image, _, err := s.findPublishedImage(ctx, ref, true)

	return image, err
}

// ImageID resolves a published reference or ID prefix. For previously indexed
// IDs, ImageStatus can verify the matched metadata separately.
func (s *Store) ImageID(ctx context.Context, ref string) (digest.Digest, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	_, id, err := s.findPublishedImage(ctx, ref, false)

	return id, err
}

func (s *Store) images(
	ctx context.Context,
	root *os.Root,
	index, masks *oci.Index,
	skipUnreadable bool,
) ([]*Image, error) {
	images := make([]*Image, 0, len(index.Manifests))
	byContent := make(map[contentIdentity]*Image, len(index.Manifests))

	for i := range index.Manifests {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		desc := &index.Manifests[i]
		if artifactOwnerOf(desc) != "" {
			continue
		}

		identity := identifyContent(desc)

		image, seen := byContent[identity]
		if !seen {
			var err error

			image, err = s.loadImageIn(root, desc)
			if err != nil {
				if !skipUnreadable {
					return nil, err
				}

				logrus.WithError(err).WithField("image", desc.Digest).
					Warn("Skipping unreadable native image")

				byContent[identity] = nil

				continue
			}

			byContent[identity] = image
			if masks == nil || !publicationMasked(masks, image.ID(), desc) {
				images = append(images, image)
			}
		}

		if ref := desc.Annotations[oci.AnnotationRefName]; image != nil && ref != "" {
			image.References = append(image.References, ref)
		}
	}

	return images, nil
}

func (s *Store) findImageIn(
	ctx context.Context,
	root *os.Root,
	index *oci.Index,
	ref string,
	masks *oci.Index,
) (*Image, error) {
	image, _, err := s.findInCatalog(
		ctx, root, newImageCatalogSnapshot(index), catalogReference(ref), masks, true,
	)

	return image, err
}

func catalogReference(ref string) string {
	named, err := reference.ParseNamed(ref)
	if err == nil {
		return reference.TagNameOnly(named).String()
	}

	return ref
}

func (s *Store) loadImage(desc *oci.Descriptor) (*Image, error) {
	return loadImageFromRoot(s.root, desc, storedPlatform)
}

func (s *Store) loadImageAt(origin string, desc *oci.Descriptor) (*Image, error) {
	root, err := s.imageRoot(origin)
	if err != nil {
		return nil, err
	}

	return s.loadImageIn(root, desc)
}

func (s *Store) loadImageIn(root *os.Root, desc *oci.Descriptor) (*Image, error) {
	image, err := loadImageFromRoot(root, desc, storedPlatform)
	if err != nil {
		return nil, err
	}

	if root != s.root {
		image.origin = root.Name()
	}

	return image, nil
}

func loadImageFromRoot(
	root *os.Root,
	desc *oci.Descriptor,
	selection platformSelection,
) (*Image, error) {
	load := func(d *oci.Descriptor, value any) error { return readStoreBlob(root, d, value) }

	selected, manifest, err := resolvePlatformManifest(desc, load, selection)
	if err != nil {
		return nil, fmt.Errorf("load image %s: %w", desc.Digest, err)
	}

	config := new(oci.Image)
	if err := load(&manifest.Config, config); err != nil {
		return nil, fmt.Errorf("load image configuration %s: %w", manifest.Config.Digest, err)
	}

	if config.RootFS.Type != "layers" || len(config.RootFS.DiffIDs) != len(manifest.Layers) {
		return nil, errors.New("manifest layers do not match image rootfs")
	}

	size := uint64(manifest.Config.Size)

	for i := range manifest.Layers {
		layerSize := manifest.Layers[i].Size
		if layerSize < 0 || uint64(layerSize) > math.MaxUint64-size {
			return nil, fmt.Errorf("invalid layer size %d", layerSize)
		}

		size += uint64(layerSize)
	}

	return &Image{
		Descriptor: *desc, Manifest: manifest, Config: config,
		Size: size, manifestID: selected.Digest,
	}, nil
}

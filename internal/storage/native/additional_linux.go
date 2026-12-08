package native

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
)

const (
	imageMaskPrefix    = "io.cri-o.native.mask."
	manifestMaskPrefix = "io.cri-o.native.mask.manifest."
)

func (s *Store) openAdditionalStores(paths []string) error {
	seen := make(map[string]bool, len(paths))

	for _, path := range paths {
		if !filepath.IsAbs(path) || filepath.Clean(path) == "/" {
			return fmt.Errorf("invalid additional image store %q", path)
		}

		canonical, err := filepath.EvalSymlinks(path)
		if err != nil {
			return fmt.Errorf("resolve additional image store %q: %w", path, err)
		}

		if seen[canonical] {
			return fmt.Errorf("duplicate additional image store %q", path)
		}

		seen[canonical] = true

		for _, primary := range []*os.Root{s.root, s.state.root, s.run} {
			if err := separateRoots(primary.Name(), canonical); err != nil {
				return fmt.Errorf("configure additional image store %q: %w", path, err)
			}
		}

		additional, err := lockStoreRoot(canonical, os.O_RDONLY, unix.LOCK_SH)
		if err != nil {
			return fmt.Errorf("open additional image store %q: %w", path, err)
		}

		s.additional = append(s.additional, additional)

		if err := checkAdditionalStore(additional.root); err != nil {
			return fmt.Errorf("validate additional image store %q: %w", path, err)
		}
	}

	return nil
}

func checkAdditionalStore(root *os.Root) error {
	var version int
	if err := readJSON(root, formatPath, &version); err != nil {
		return err
	}

	if version != formatVersion {
		return fmt.Errorf("unsupported native store format %d", version)
	}

	var layout oci.ImageLayout
	if err := readJSON(root, layoutPath, &layout); err != nil {
		return err
	}

	if layout.Version != oci.ImageLayoutVersion {
		return fmt.Errorf("unsupported native OCI layout version %q", layout.Version)
	}

	_, err := readIndex(root, indexPath)

	return err
}

func (s *Store) closeAdditionalStores() error {
	var failures []error

	for _, additional := range s.additional {
		if err := additional.close(); err != nil {
			failures = append(failures, err)
		}
	}

	return errors.Join(failures...)
}

func (s *Store) imageRoot(origin string) (*os.Root, error) {
	if origin == "" {
		return s.root, nil
	}

	for _, additional := range s.additional {
		if additional.root.Name() == origin {
			return additional.root, nil
		}
	}

	return nil, fmt.Errorf("additional image store %q is no longer configured", origin)
}

func (s *Store) readImageBlob(image *Image, desc *oci.Descriptor, value any) error {
	root, err := s.imageRoot(image.origin)
	if err != nil {
		return err
	}

	return readStoreBlob(root, desc, value)
}

func readStoreBlob(root *os.Root, desc *oci.Descriptor, value any) error {
	fetch := func(d *oci.Descriptor) (io.ReadCloser, error) {
		return openBlob(root, filepath.Join("store", blobPath(d.Digest)), d.Size)
	}

	_, err := readMetadata(fetch, desc, value)

	return err
}

func imageMasked(primary *oci.Index, id digest.Digest) bool {
	return primary.Annotations[imageMaskPrefix+id.Encoded()] == "true"
}

func publicationMasked(primary *oci.Index, id digest.Digest, desc *oci.Descriptor) bool {
	return imageMasked(primary, id) ||
		primary.Annotations[manifestMaskPrefix+desc.Digest.Encoded()] == "true"
}

func setImageMask(primary *oci.Index, id digest.Digest) {
	setMask(primary, imageMaskPrefix+id.Encoded())
}

func setMask(primary *oci.Index, key string) {
	if primary.Annotations == nil {
		primary.Annotations = make(map[string]string)
	}

	primary.Annotations[key] = "true"
}

func clearPublishedMasks(staging *os.Root, primary *oci.Index, published []*oci.Descriptor) error {
	if len(primary.Annotations) == 0 {
		return nil
	}

	for _, desc := range published {
		image, err := loadImageFromRoot(staging, desc, storedPlatform)
		if err != nil {
			return err
		}

		delete(primary.Annotations, imageMaskPrefix+image.ID().Encoded())
		delete(primary.Annotations, manifestMaskPrefix+desc.Digest.Encoded())
	}

	return nil
}

func (s *Store) hasAdditionalImage(ctx context.Context, id digest.Digest) (bool, error) {
	for _, additional := range s.additional {
		root := additional.root

		index, err := readIndex(root, indexPath)
		if err != nil {
			return false, err
		}

		_, err = s.findImageIn(ctx, root, index, id.Encoded(), nil)
		if errors.Is(err, ErrImageUnknown) {
			continue
		}

		return err == nil, err
	}

	return false, nil
}

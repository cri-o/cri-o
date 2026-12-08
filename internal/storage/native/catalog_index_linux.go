package native

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"

	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

type imageCatalog struct {
	mu    sync.Mutex
	roots map[*os.Root]*imageCatalogSnapshot
}

type imageCatalogSnapshot struct {
	generation os.FileInfo
	index      *oci.Index
	names      map[string]*oci.Descriptor
	aliases    map[contentIdentity][]string
	contents   []*oci.Descriptor

	// Published descriptors are immutable. IDs need the manifest and are
	// built only when a caller first asks for an ID in this generation.
	idMu sync.Mutex
	ids  []catalogImageID
}

type catalogImageID struct {
	id   digest.Digest
	desc *oci.Descriptor
}

func (c *imageCatalog) snapshot(root *os.Root) (*imageCatalogSnapshot, error) {
	info, err := root.Lstat(indexPath)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if current := c.roots[root]; current != nil &&
		os.SameFile(info, current.generation) &&
		info.Size() == current.generation.Size() && info.ModTime().Equal(current.generation.ModTime()) {
		return current, nil
	}

	// The store writer publishes a new inode under s.mu. Read-only stores
	// hold a shared root lock for their lifetime.
	index, err := readIndex(root, indexPath)
	if err != nil {
		return nil, err
	}

	snapshot := newImageCatalogSnapshot(index)
	snapshot.generation = info

	if c.roots == nil {
		c.roots = make(map[*os.Root]*imageCatalogSnapshot)
	}

	c.roots[root] = snapshot

	return snapshot, nil
}

func newImageCatalogSnapshot(index *oci.Index) *imageCatalogSnapshot {
	snapshot := &imageCatalogSnapshot{
		index:    index,
		names:    make(map[string]*oci.Descriptor, len(index.Manifests)),
		aliases:  make(map[contentIdentity][]string, len(index.Manifests)),
		contents: make([]*oci.Descriptor, 0, len(index.Manifests)),
	}

	for i := range index.Manifests {
		desc := &index.Manifests[i]

		identity := identifyContent(desc)
		if identity.owner != "" {
			continue
		}

		if _, seen := snapshot.aliases[identity]; !seen {
			snapshot.contents = append(snapshot.contents, desc)
			snapshot.aliases[identity] = nil
		}

		if name := desc.Annotations[oci.AnnotationRefName]; name != "" {
			if _, seen := snapshot.names[name]; !seen {
				snapshot.names[name] = desc
			}

			snapshot.aliases[identity] = append(snapshot.aliases[identity], name)
		}
	}

	return snapshot
}

func (s *imageCatalogSnapshot) imageIDs(
	ctx context.Context,
	root *os.Root,
) ([]catalogImageID, error) {
	s.idMu.Lock()
	defer s.idMu.Unlock()

	if s.ids != nil {
		return s.ids, nil
	}

	ids := make([]catalogImageID, 0, len(s.contents))
	load := func(desc *oci.Descriptor, value any) error { return readStoreBlob(root, desc, value) }

	var incomplete error

	for _, desc := range s.contents {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		selected, manifest, err := resolvePlatformManifest(desc, load, storedPlatform)
		if err != nil {
			incomplete = errors.Join(incomplete, err)

			continue
		}

		id := manifest.Config.Digest
		if imageMetadataOnly(desc) {
			id = selected.Digest
		}

		if err := validateDigest(id); err != nil {
			incomplete = errors.Join(incomplete, err)

			continue
		}

		ids = append(ids, catalogImageID{id: id, desc: desc})
	}

	slices.SortStableFunc(ids, func(a, b catalogImageID) int {
		return strings.Compare(string(a.id), string(b.id))
	})

	if incomplete == nil {
		s.ids = ids
	}

	return ids, incomplete
}

func (s *Store) findPublishedImage(
	ctx context.Context,
	input string,
	loadMetadata bool,
) (*Image, digest.Digest, error) {
	ref := catalogReference(input)

	primary, err := s.imageCatalog.snapshot(s.root)
	if err != nil {
		return nil, "", err
	}

	prefix := imageIDPrefix(ref)
	if prefix == "" {
		image, id, err := s.findInCatalog(ctx, s.root, primary, ref, nil, loadMetadata)
		if !errors.Is(err, ErrImageUnknown) {
			return image, id, err
		}

		for _, additional := range s.additional {
			root := additional.root

			snapshot, err := s.imageCatalog.snapshot(root)
			if err != nil {
				return nil, "", err
			}

			image, id, err := s.findInCatalog(ctx, root, snapshot, ref, primary.index, loadMetadata)
			if !errors.Is(err, ErrImageUnknown) {
				return image, id, err
			}
		}

		return nil, "", fmt.Errorf("%s: %w", ref, ErrImageUnknown)
	}

	exact := len(prefix) == digest.SHA256.Size()*2

	var (
		image      *Image
		id         digest.Digest
		incomplete error
	)

	for _, root := range append([]*rootLock{{root: s.root}}, s.additional...) {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}

		snapshot := primary

		var masks *oci.Index

		if root.root != s.root {
			snapshot, err = s.imageCatalog.snapshot(root.root)
			if err != nil {
				if !exact {
					return nil, "", err
				}

				incomplete = errors.Join(incomplete, err)

				continue
			}

			masks = primary.index
		}

		candidate, candidateID, err := s.findInCatalog(
			ctx,
			root.root,
			snapshot,
			ref,
			masks,
			loadMetadata,
		)
		switch {
		case errors.Is(err, ErrImageUnknown):
		case err != nil:
			if !exact {
				return nil, "", err
			}

			incomplete = errors.Join(incomplete, err)
		case exact:
			return candidate, candidateID, nil
		case id == "":
			image, id = candidate, candidateID
		case id != candidateID:
			return nil, "", fmt.Errorf("ambiguous image ID prefix %q", prefix)
		}
	}

	if id != "" {
		return image, id, nil
	}

	if incomplete != nil {
		return nil, "", incomplete
	}

	return nil, "", fmt.Errorf("%s: %w", ref, ErrImageUnknown)
}

func imageIDPrefix(ref string) string {
	prefix := strings.TrimPrefix(ref, "sha256:")
	if prefix == "" || len(prefix) > digest.SHA256.Size()*2 ||
		strings.ContainsFunc(prefix, func(c rune) bool {
			return (c < '0' || c > '9') && (c < 'a' || c > 'f')
		}) {
		return ""
	}

	return prefix
}

func (s *Store) findInCatalog(
	ctx context.Context,
	root *os.Root,
	snapshot *imageCatalogSnapshot,
	ref string,
	masks *oci.Index,
	loadMetadata bool,
) (*Image, digest.Digest, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}

	if desc := snapshot.names[ref]; desc != nil {
		image, err := s.loadCatalogImage(root, snapshot, desc)
		if err != nil {
			return nil, "", err
		}

		id := image.ID()
		if masks != nil && publicationMasked(masks, id, desc) {
			return nil, "", fmt.Errorf("%s: %w", ref, ErrImageUnknown)
		}

		return image, id, nil
	}

	match, err := snapshot.matchID(ctx, root, ref, masks)
	if err != nil || !loadMetadata {
		return nil, match.id, err
	}

	image, err := s.loadCatalogImage(root, snapshot, match.desc)
	if err != nil {
		return nil, "", err
	}

	if image.ID() != match.id {
		return nil, "", fmt.Errorf("image ID changed for manifest %s", match.desc.Digest)
	}

	return image, match.id, nil
}

func (s *imageCatalogSnapshot) matchID(
	ctx context.Context,
	root *os.Root,
	ref string,
	masks *oci.Index,
) (catalogImageID, error) {
	prefix := imageIDPrefix(ref)
	if prefix == "" {
		return catalogImageID{}, fmt.Errorf("%s: %w", ref, ErrImageUnknown)
	}

	ids, err := s.imageIDs(ctx, root)
	if err != nil && (len(prefix) != digest.SHA256.Size()*2 || ctx.Err() != nil) {
		return catalogImageID{}, err
	}

	start := sort.Search(len(ids), func(i int) bool {
		return ids[i].id.Encoded() >= prefix
	})

	var match catalogImageID

	for _, candidate := range ids[start:] {
		if !strings.HasPrefix(candidate.id.Encoded(), prefix) {
			break
		}

		if masks != nil && publicationMasked(masks, candidate.id, candidate.desc) {
			continue
		}

		if match.desc != nil && match.id != candidate.id {
			return catalogImageID{}, fmt.Errorf("ambiguous image ID prefix %q", prefix)
		}

		// Manifests sharing a config ID retain publication order.
		match = candidate
	}

	if match.desc == nil {
		if err != nil {
			return catalogImageID{}, err
		}

		return catalogImageID{}, fmt.Errorf("%s: %w", ref, ErrImageUnknown)
	}

	return match, nil
}

func (s *Store) loadCatalogImage(
	root *os.Root,
	snapshot *imageCatalogSnapshot,
	desc *oci.Descriptor,
) (*Image, error) {
	image, err := s.loadImageIn(root, desc)
	if err != nil {
		return nil, err
	}

	// Do not expose mutable slices, annotations or platform metadata owned
	// by the snapshot to callers of ImageStatus.
	image.Descriptor.Annotations = maps.Clone(desc.Annotations)
	image.Descriptor.Data = slices.Clone(desc.Data)
	image.Descriptor.URLs = slices.Clone(desc.URLs)

	if desc.Platform != nil {
		platform := *desc.Platform
		platform.OSFeatures = slices.Clone(desc.Platform.OSFeatures)
		image.Descriptor.Platform = &platform
	}

	image.References = slices.Clone(snapshot.aliases[identifyContent(desc)])

	return image, nil
}

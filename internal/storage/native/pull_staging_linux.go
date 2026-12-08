package native

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"reflect"

	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

type stagedPull struct {
	store        *Store
	root         *os.Root
	reusedLayers []string
}

type pullLayerLease struct {
	users     int
	gcPending bool
}

func (s *Store) beginStagedPull() (*stagedPull, error) {
	s.pulls.RLock()

	if s.closed {
		s.pulls.RUnlock()

		return nil, os.ErrClosed
	}

	staging, err := s.createStaging()
	if err != nil {
		s.pulls.RUnlock()

		return nil, err
	}

	return &stagedPull{store: s, root: staging}, nil
}

func (p *stagedPull) reusePlainLayer(
	desc *oci.Descriptor,
	diffID, parent, chain digest.Digest,
) bool {
	s := p.store
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.reusePlainLayer(desc, diffID, parent, chain) {
		return false
	}

	if s.pullLayers == nil {
		s.pullLayers = make(map[string]*pullLayerLease)
	}

	name := chain.Encoded()
	lease := s.pullLayers[name]

	if lease == nil {
		lease = new(pullLayerLease)
		s.pullLayers[name] = lease
	}

	lease.users++

	p.reusedLayers = append(p.reusedLayers, name)

	return true
}

// alreadyPublished checks for an exact warm pull. The caller must hold
// Store.mu. Network content and policy have already been verified, and any
// reused layers are still leased by this stage.
func (p *stagedPull) alreadyPublished(
	index *oci.Index,
	desc *oci.Descriptor,
	refs []string,
) bool {
	if _, err := p.root.Lstat(layersDirectory); !errors.Is(err, fs.ErrNotExist) {
		return false
	}

	image, err := p.store.loadImage(desc)
	if err != nil || !matchesPublished(index, desc, refs, image.ID()) {
		return false
	}

	return checkStoredSignatures(p.store.root, desc) == nil
}

func matchesPublished(
	index *oci.Index,
	desc *oci.Descriptor,
	refs []string,
	id digest.Digest,
) bool {
	if publicationMasked(index, id, desc) {
		return false
	}

	found := make(map[string]bool, len(refs))
	for _, ref := range refs {
		found[ref] = false
	}

	expected := *desc
	expected.Annotations = maps.Clone(desc.Annotations)

	if expected.Annotations == nil {
		expected.Annotations = make(map[string]string)
	}

	for i := range index.Manifests {
		alias := &index.Manifests[i]
		if artifactOwnerOf(alias) != "" {
			continue
		}

		ref := alias.Annotations[oci.AnnotationRefName]
		if seen, requested := found[ref]; requested {
			expected.Annotations[oci.AnnotationRefName] = ref
			if seen || !reflect.DeepEqual(&expected, alias) {
				return false
			}

			found[ref] = true
		}
	}

	for _, seen := range found {
		if !seen {
			return false
		}
	}

	return true
}

func (p *stagedPull) close() error {
	s := p.store
	defer s.pulls.RUnlock()

	err := closeStaging(p.root)
	if len(p.reusedLayers) == 0 {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	gcPending := false

	for _, layer := range p.reusedLayers {
		lease := s.pullLayers[layer]
		lease.users--

		if lease.users == 0 {
			gcPending = gcPending || lease.gcPending

			delete(s.pullLayers, layer)
		}
	}

	if gcPending || s.gcPending {
		return errors.Join(err, s.collectGarbage())
	}

	return err
}

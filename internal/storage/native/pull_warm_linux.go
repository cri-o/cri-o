package native

import (
	"context"
	"os"

	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

// tryWarmPull returns directly only for an exact, intact publication. The
// registry still authorizes the resolve and supplies current signature evidence.
func (s *Store) tryWarmPull(
	ctx context.Context,
	desc *oci.Descriptor,
	refs []string,
	verify func(digest.Digest) (*signatureSet, error),
) (bool, error) {
	s.pulls.RLock()
	defer s.pulls.RUnlock()

	if s.closed {
		return false, os.ErrClosed
	}

	image, err := s.warmPullCandidate(desc, refs[0])
	if err != nil || image == nil {
		return false, err
	}

	set, err := verify(image.manifestID)
	if err != nil {
		return false, err
	}

	expected := *desc
	setPlatformPath(&expected, image.Descriptor.Annotations[platformPath])

	if _, err := encodeSignatureEvidence(&expected, set); err != nil {
		return false, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	if err := ctx.Err(); err != nil {
		return false, err
	}

	index, err := readIndex(s.root, indexPath)
	if err != nil {
		return false, err
	}

	// A remove or retag may have completed while signature lookup was in
	// flight. The staged path handles publication against that newer index.
	if s.indexSyncPending || !matchesPublished(index, &expected, refs, image.ID()) {
		return false, nil
	}

	attachment, err := storedSignatureDescriptor(&expected)
	if err != nil ||
		attachment != nil && checkSignatureContent(s.root, attachment, image.manifestID) != nil {
		return false, nil
	}

	var chain digest.Digest

	for i := range image.Manifest.Layers {
		diffID := image.Config.RootFS.DiffIDs[i]
		if err := validateDigest(diffID); err != nil {
			return false, nil
		}

		next := nextChain(chain, diffID)
		if !s.reusePlainLayer(&image.Manifest.Layers[i], diffID, chain, next) {
			return false, nil
		}

		chain = next
	}

	return true, nil
}

func (s *Store) warmPullCandidate(desc *oci.Descriptor, canonical string) (*Image, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	index, err := readIndex(s.root, indexPath)
	if err != nil {
		return nil, err
	}

	for i := range index.Manifests {
		alias := &index.Manifests[i]
		if artifactOwnerOf(alias) == "" && !imageMetadataOnly(alias) &&
			alias.Annotations[oci.AnnotationRefName] == canonical &&
			alias.Digest == desc.Digest && alias.Size == desc.Size && alias.MediaType == desc.MediaType {
			// A missing or corrupt local blob can be repaired from the registry.
			resolved := *desc

			image, err := loadImageFromRoot(s.root, &resolved, recordPlatform)
			if err != nil {
				return nil, nil
			}

			if resolved.Annotations[platformPath] != alias.Annotations[platformPath] {
				return nil, nil
			}

			return image, nil
		}
	}

	return nil, nil
}

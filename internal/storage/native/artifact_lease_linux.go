package native

import (
	"maps"
	"path/filepath"

	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

type artifactLease struct {
	Descriptor oci.Descriptor `json:"descriptor"`
	Origin     string         `json:"origin,omitempty"`
}

// LeaseArtifact retains the exact artifact and owner before the runtime
// receives a bind mount of its content.
func (s *Store) LeaseArtifact(containerID string, artifact *Artifact) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	record, err := s.container(containerID)
	if err != nil {
		return err
	}

	published, err := s.publishedArtifact(artifact)
	if err != nil {
		return err
	}

	for i := range record.Artifacts {
		lease := &record.Artifacts[i]
		if lease.Descriptor.Digest == published.Descriptor.Digest &&
			lease.Origin == published.origin &&
			maps.Equal(lease.Descriptor.Annotations, published.Descriptor.Annotations) {
			return nil
		}
	}

	record.Artifacts = append(record.Artifacts, artifactLease{
		Descriptor: published.Descriptor,
		Origin:     published.origin,
	})

	return writeJSON(
		s.state.root,
		filepath.Join(containersDirectory, containerID, containerMetadata),
		record,
	)
}

func (s *Store) artifactInUse(desc *oci.Descriptor) (bool, error) {
	records, err := s.containers()
	if err != nil {
		return false, err
	}

	owner := artifactOwnerOf(desc)

	for _, record := range records {
		for i := range record.Artifacts {
			leased := &record.Artifacts[i].Descriptor
			if record.Artifacts[i].Origin == "" && leased.Digest == desc.Digest &&
				artifactOwnerOf(leased) == owner {
				return true, nil
			}
		}
	}

	return false, nil
}

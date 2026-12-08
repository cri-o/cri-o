package ociartifact

import (
	"context"
	"fmt"
	"strings"

	"github.com/opencontainers/go-digest"
	"go.podman.io/common/pkg/libartifact"
	"go.podman.io/image/v5/docker/reference"
	critypes "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/cri-o/cri-o/internal/log"
)

type unknownRef struct{}

func (unknownRef) String() string {
	return "unknown"
}

func (u unknownRef) Name() string {
	return u.String()
}

// Artifact references an OCI artifact without its data.
type Artifact struct {
	*libartifact.Artifact

	rootPath string
	namedRef reference.Named

	// pinned indicates whether this artifact should be excluded from
	// garbage collection, based on the pinned_images configuration.
	pinned bool
	refs   []string
}

// NewStoredArtifact adapts a native artifact for existing CRI callers.
func NewStoredArtifact(art *libartifact.Artifact, refs []string, pinned bool) *Artifact {
	named, err := reference.ParseNormalizedNamed(art.Name)
	if err != nil {
		return &Artifact{Artifact: art, namedRef: unknownRef{}, refs: refs, pinned: pinned}
	}

	return &Artifact{Artifact: art, namedRef: named, refs: refs, pinned: pinned}
}

// newArtifact creates a new Artifact from a libartifact.Artifact.
func (s *Store) newArtifact(
	ctx context.Context,
	art *libartifact.Artifact,
	rootPath string,
	pinned bool,
) *Artifact {
	artifact := &Artifact{
		Artifact: art,
		rootPath: rootPath,
		namedRef: unknownRef{},
	}

	if art.Name != "" {
		// Guard against bare tags from OCI layout annotations written by
		// external tools (e.g. skopeo writes "1.14.4" instead of the full
		// "docker.io/coredns/coredns:1.14.4"). ParseNormalizedNamed would
		// turn these into nonsensical refs like "docker.io/library/1.14.4".
		// The upstream fix lives in libartifact (container-libs #1027).
		if !strings.Contains(art.Name, "/") {
			log.Warnf(
				ctx,
				"Artifact name %q looks like a bare tag, not a fully qualified reference; skipping normalization",
				art.Name,
			)
		} else {
			namedRef, err := reference.ParseNormalizedNamed(art.Name)
			if err != nil {
				log.Warnf(ctx, "Failed to parse artifact name %s: %v", art.Name, err)

				namedRef = unknownRef{}
			}

			artifact.namedRef = namedRef
		}
	}

	artifact.pinned = pinned || s.isArtifactPinned(artifact)

	return artifact
}

// Reference returns the reference of the artifact.
func (a *Artifact) Reference() string {
	return a.namedRef.String()
}

func (a *Artifact) CanonicalName() string {
	return fmt.Sprintf("%s@%s", a.namedRef.Name(), a.Artifact.Digest)
}

// Digest returns the digest of the artifact.
func (a *Artifact) Digest() digest.Digest {
	return a.Artifact.Digest
}

// RootPath returns the root path where the artifact is stored.
func (a *Artifact) RootPath() string {
	return a.rootPath
}

// CRIImage returns an CRI image version of the artifact.
func (a *Artifact) CRIImage() *critypes.Image {
	if a.refs != nil {
		info := &critypes.Image{
			Id: a.Digest().Encoded(), Size: uint64(a.TotalSizeBytes()), Pinned: a.pinned,
		}

		var repository string

		for _, ref := range a.refs {
			if ref == a.Digest().Encoded() || digest.Digest(ref).Validate() == nil {
				continue
			}

			named, err := reference.ParseNamed(ref)
			if err != nil {
				continue
			}

			if repository == "" {
				repository = named.Name()
			}

			switch named.(type) {
			case reference.Canonical:
				info.RepoDigests = append(info.RepoDigests, ref)
			case reference.Tagged:
				info.RepoTags = append(info.RepoTags, ref)
			}
		}

		if len(info.GetRepoDigests()) == 0 && repository != "" {
			info.RepoDigests = []string{fmt.Sprintf("%s@%s", repository, a.Digest())}
		}

		return info
	}

	var repoTags []string
	if taggedRef, ok := a.namedRef.(reference.Tagged); ok {
		repoTags = []string{taggedRef.String()}
	}

	return &critypes.Image{
		Id:          a.Digest().Encoded(),
		Size:        uint64(a.TotalSizeBytes()),
		RepoTags:    repoTags,
		RepoDigests: []string{a.CanonicalName()},
		Pinned:      a.pinned,
	}
}

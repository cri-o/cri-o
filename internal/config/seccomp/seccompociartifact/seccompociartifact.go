package seccompociartifact

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.podman.io/image/v5/types"

	"github.com/cri-o/cri-o/internal/log"
	"github.com/cri-o/cri-o/internal/ociartifact/datastore"
	v2 "github.com/cri-o/cri-o/pkg/annotations/v2"
)

// SeccompOCIArtifact is the main structure for handling seccomp related OCI
// artifacts.
type SeccompOCIArtifact struct {
	impl Impl
	pull func(context.Context, string) ([]byte, error)
}

// New creates a new seccomp OCI artifact handler.
func New(root string, systemContext *types.SystemContext) (*SeccompOCIArtifact, error) {
	store, err := datastore.New(root, systemContext)
	if err != nil {
		return nil, err
	}

	return &SeccompOCIArtifact{
		impl: store,
	}, nil
}

// NewWithPuller creates a seccomp OCI artifact handler using the selected store.
func NewWithPuller(pull func(context.Context, string) ([]byte, error)) *SeccompOCIArtifact {
	return &SeccompOCIArtifact{pull: pull}
}

const (
	// SeccompProfilePodAnnotation is the annotation used for matching a whole pod
	// rather than a specific container.
	SeccompProfilePodAnnotation = v2.SeccompProfile + "/POD"
)

// TryPull tries to pull the OCI artifact seccomp profile while evaluating
// the provided annotations.
func (s *SeccompOCIArtifact) TryPull(
	ctx context.Context,
	containerName string,
	podAnnotations, imageAnnotations map[string]string,
) (profile []byte, err error) {
	log.Debugf(ctx, "Evaluating seccomp annotations")

	profileRef := ""

	containerKey := fmt.Sprintf("%s/%s", v2.SeccompProfile, containerName)
	if val, key, ok := v2.GetAnnotationValueWithKey(podAnnotations, containerKey); ok {
		log.Infof(ctx, "Found container specific seccomp profile annotation: %s=%s", key, val)
		profileRef = val
	} else if val, key, ok := v2.GetAnnotationValueWithKey(podAnnotations, SeccompProfilePodAnnotation); ok {
		baseKey := strings.TrimSuffix(key, "/POD")
		log.Infof(ctx, "Found pod specific seccomp profile annotation: %s=%s", baseKey, val)
		profileRef = val
	} else if val, key, ok := v2.GetAnnotationValueWithKey(imageAnnotations, v2.SeccompProfile); ok {
		log.Infof(ctx, "Found image specific seccomp profile annotation: %s=%s", key, val)
		profileRef = val
	} else if val, key, ok := v2.GetAnnotationValueWithKey(imageAnnotations, containerKey); ok {
		baseKey := strings.TrimSuffix(key, "/"+containerName)
		log.Infof(
			ctx,
			"Found image specific seccomp profile annotation for container %s: %s=%s",
			containerName,
			baseKey,
			val,
		)
		profileRef = val
	} else if val, key, ok := v2.GetAnnotationValueWithKey(imageAnnotations, SeccompProfilePodAnnotation); ok {
		baseKey := strings.TrimSuffix(key, "/POD")
		log.Infof(
			ctx,
			"Found image specific seccomp profile annotation for pod: %s=%s",
			baseKey,
			val,
		)
		profileRef = val
	}

	if profileRef == "" {
		return nil, nil
	}

	profileData, err := s.pullProfile(ctx, profileRef)
	if err != nil {
		return nil, fmt.Errorf("pull OCI artifact: %w", err)
	}

	log.Infof(ctx, "Retrieved OCI artifact seccomp profile of len: %d", len(profileData))

	return profileData, nil
}

func (s *SeccompOCIArtifact) pullProfile(ctx context.Context, ref string) ([]byte, error) {
	if s.pull != nil {
		return s.pull(ctx, ref)
	}

	artifactData, err := s.impl.PullData(ctx, ref, nil)
	if err != nil {
		return nil, err
	}

	if len(artifactData) == 0 {
		return nil, errors.New("artifact data is empty")
	}

	return artifactData[0].Data(), nil
}

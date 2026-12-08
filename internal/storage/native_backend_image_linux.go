package storage

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/distribution/reference"
	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	istorage "go.podman.io/image/v5/storage"
	"go.podman.io/image/v5/types"
	cstorage "go.podman.io/storage"
	crierrors "k8s.io/cri-api/pkg/errors"

	"github.com/cri-o/cri-o/internal/log"
	"github.com/cri-o/cri-o/internal/storage/native"
	"github.com/cri-o/cri-o/internal/storage/references"
)

type nativeImages struct {
	ctx               context.Context
	store             *native.Store
	policyPath        string
	policy            native.PolicyCache
	registryPath      string
	registryDropIns   string
	registries        native.RegistryConfigCache
	registryClients   nativeRegistryClientPool
	maxParallelLayers int
	pinned            atomic.Pointer[[]*regexp.Regexp]
}

func (s *nativeImages) ListImages(_ *types.SystemContext) ([]ImageResult, error) {
	images, err := s.store.ListImages(s.ctx)
	if err != nil {
		return nil, err
	}

	return s.resultsForImages(images)
}

func (s *nativeImages) resultsForImages(images []*native.Image) ([]ImageResult, error) {
	result := make([]ImageResult, 0, len(images))
	byID := make(map[StorageImageID]int, len(images))

	for _, image := range images {
		info, err := s.resultForImage(image)
		if err != nil {
			return nil, err
		}

		if i, ok := byID[info.ID]; ok {
			previous := &result[i]
			previous.RepoTags = sortedUnique(append(previous.RepoTags, info.RepoTags...))
			previous.RepoDigests = sortedUnique(append(previous.RepoDigests, info.RepoDigests...))
			previous.Pinned = previous.Pinned || info.Pinned

			continue
		}

		byID[info.ID] = len(result)
		result = append(result, *info)
	}

	return result, nil
}

func (s *nativeImages) ImageStatusByID(
	_ *types.SystemContext,
	id StorageImageID,
) (*ImageResult, error) {
	return s.status(id.IDStringForOutOfProcessConsumptionOnly())
}

func (s *nativeImages) ImageStatusByName(
	_ *types.SystemContext,
	name RegistryImageReference,
) (*ImageResult, error) {
	return s.status(name.StringForOutOfProcessConsumptionOnly())
}

func (s *nativeImages) status(ref string) (*ImageResult, error) {
	image, err := s.store.ImageStatus(s.ctx, ref)
	if err != nil {
		return nil, nativeImageError(err)
	}

	return s.resultForImage(image)
}

func nativeImageError(err error) error {
	if errors.Is(err, native.ErrImageUnknown) {
		return fmt.Errorf(
			"%w: %w: %w",
			istorage.ErrNoSuchImage,
			cstorage.ErrImageUnknown,
			cstorage.ErrNotAnImage,
		)
	}

	return err
}

func (s *nativeImages) resultForImage(image *native.Image) (*ImageResult, error) {
	size := image.Size
	result := &ImageResult{
		ID:          newExactStorageImageID(image.ID().Encoded()),
		Size:        &size,
		Digest:      image.Descriptor.Digest,
		User:        image.Config.Config.User,
		Labels:      image.Config.Config.Labels,
		Annotations: image.Manifest.Annotations,
		OCIConfig:   image.Config,
		Pinned:      image.FromAdditionalStore(),
	}

	for _, ref := range image.References {
		name, err := references.ParseRegistryImageReferenceFromOutOfProcessData(ref)
		if err != nil {
			return nil, fmt.Errorf("invalid stored native image reference %q: %w", ref, err)
		}

		if strings.ContainsRune(ref, '@') {
			result.RepoDigests = append(result.RepoDigests, ref)
		} else {
			result.RepoTags = append(result.RepoTags, ref)
		}

		if result.SomeNameOfThisImage == nil {
			result.SomeNameOfThisImage = &name
		}

		result.Pinned = result.Pinned || FilterPinnedImage(ref, s.PinnedImageRegexps())
	}

	result.RepoTags = sortedUnique(result.RepoTags)
	result.RepoDigests = sortedUnique(result.RepoDigests)

	if image.MetadataOnly() {
		// The guest must fetch the selected platform manifest from the
		// repository used to verify it. The catalog descriptor may be an
		// index, and its other aliases may belong to another repository.
		alias, err := nativeRegistryReference(image.Descriptor.Annotations[oci.AnnotationRefName])
		if err != nil {
			return nil, err
		}

		selected, err := nativeRegistryReference(alias.Raw().Name() + "@" + image.ID().String())
		if err != nil {
			return nil, err
		}

		result.SomeNameOfThisImage = &selected
	}

	return result, nil
}

func sortedUnique(values []string) []string {
	slices.Sort(values)

	return slices.Compact(values)
}

func (s *nativeImages) DeleteImage(_ *types.SystemContext, id StorageImageID) error {
	return s.store.RemoveImage(s.ctx, id.IDStringForOutOfProcessConsumptionOnly())
}

func (s *nativeImages) UntagImage(_ *types.SystemContext, name RegistryImageReference) error {
	return s.store.RemoveImageByName(s.ctx, name.StringForOutOfProcessConsumptionOnly())
}

func (s *nativeImages) RetryImageCleanup() error {
	return s.store.RetryImageCleanup()
}

func (s *nativeImages) GetStore() cstorage.Store { return nil }

func (s *nativeImages) HeuristicallyTryResolvingStringAsIDPrefix(input string) *StorageImageID {
	id, err := s.ResolveImageIDPrefix(input)
	if err != nil {
		return nil
	}

	return id
}

// ResolveImageIDPrefix reports ambiguity and storage failures to callers that
// can handle errors, such as CRI removal.
func (s *nativeImages) ResolveImageIDPrefix(input string) (*StorageImageID, error) {
	return s.imageIDForPrefix(input, "")
}

func (s *nativeImages) imageIDForPrefix(input, sandboxID string) (*StorageImageID, error) {
	input = strings.TrimPrefix(input, "sha256:")
	if len(input) < 3 || !isLowerHex(input) {
		return nil, nil
	}

	id, err := s.resolveImageID(input, sandboxID)
	if errors.Is(err, native.ErrImageUnknown) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	storageID := newExactStorageImageID(id.Encoded())

	return &storageID, nil
}

func (s *nativeImages) resolveImageID(input, sandboxID string) (digest.Digest, error) {
	if sandboxID == "" {
		return s.store.ImageID(s.ctx, input)
	}

	image, err := s.store.ImageStatusForSandbox(s.ctx, sandboxID, input)
	if err != nil {
		return "", err
	}

	return image.ID(), nil
}

func (s *nativeImages) CandidatesForPotentiallyShortImageName(
	sys *types.SystemContext,
	input string,
) ([]RegistryImageReference, error) {
	name, err := s.imageRegistryReference(s.ctx, sys, input)
	if err != nil {
		return nil, err
	}

	return []RegistryImageReference{name}, nil
}

func nativeRegistryReference(input string) (RegistryImageReference, error) {
	if !registryQualified(input) {
		return RegistryImageReference{}, fmt.Errorf(
			"native storage requires a registry-qualified image name: %q",
			input,
		)
	}

	return references.ParseRegistryImageReferenceFromOutOfProcessData(input)
}

func registryQualified(input string) bool {
	registry, _, hasRepository := strings.Cut(input, "/")

	return hasRepository && (registry == "localhost" || strings.ContainsAny(registry, ".:"))
}

func (s *nativeImages) imageRegistryReference(
	ctx context.Context,
	sys *types.SystemContext,
	input string,
) (RegistryImageReference, error) {
	if registryQualified(input) {
		return nativeRegistryReference(input)
	}

	config, err := s.registryConfig(ctx, sys)
	if err != nil {
		return RegistryImageReference{}, err
	}

	if err := config.CheckUnqualifiedName(); err != nil {
		return RegistryImageReference{}, fmt.Errorf("resolve image %q: %w", input, err)
	}

	return nativeRegistryReference("docker.io/" + input)
}

func (s *nativeImages) UpdatePinnedImagesList(images []string) {
	pinned := CompileRegexpsForPinnedImages(images)
	s.pinned.Store(&pinned)
}

func (s *nativeImages) PinnedImageRegexps() []*regexp.Regexp {
	if pinned := s.pinned.Load(); pinned != nil {
		return *pinned
	}

	return nil
}

func (s *nativeImages) IsRunningImageAllowed(
	ctx context.Context,
	sys *types.SystemContext,
	name RegistryImageReference,
	id StorageImageID,
) error {
	ref := name.StringForOutOfProcessConsumptionOnly()

	image, err := s.store.ImageStatus(ctx, ref)
	if err != nil {
		return nativeImageError(err)
	}

	if image.ID().Encoded() != id.IDStringForOutOfProcessConsumptionOnly() {
		return fmt.Errorf("image %q no longer refers to %s", ref, id)
	}

	return s.verifyImage(ctx, sys, ref, image)
}

func (s *nativeImages) imageForUse(
	ctx context.Context,
	sys *types.SystemContext,
	imageRef, policyRef string,
	id StorageImageID,
	manifest digest.Digest,
	sandboxID string,
) (*native.Image, string, error) {
	image, policyRef, err := s.selectImageForUse(
		ctx,
		sys,
		imageRef,
		policyRef,
		id,
		manifest,
		sandboxID,
	)
	if err != nil {
		return nil, "", err
	}

	if err := s.verifyImage(ctx, sys, policyRef, image); err != nil {
		return nil, "", err
	}

	return image, policyRef, nil
}

// NativeImageForUse returns the exact manifest to pin when the kubelet
// supplies both a local image ID and the original policy reference.
func NativeImageForUse(
	ctx context.Context,
	service ImageServer,
	policyRef, imageRef string,
	id StorageImageID,
) (*ImageResult, error) {
	var backend *nativeImages

	var sandboxID string

	switch typed := service.(type) {
	case *nativeImages:
		backend = typed
	case nativeRuntimeImages:
		backend = typed.nativeImages
		sandboxID = typed.sandboxID
	default:
		return nil, errors.New("image use requires the native storage service")
	}

	image, _, err := backend.selectImageForUse(ctx, nil, imageRef, policyRef, id, "", sandboxID)
	if err != nil {
		return nil, err
	}

	return backend.resultForImage(image)
}

func (s *nativeImages) selectImageForUse(
	ctx context.Context,
	sys *types.SystemContext,
	imageRef, policyRef string,
	id StorageImageID,
	manifest digest.Digest,
	sandboxID string,
) (_ *native.Image, normalizedPolicyRef string, _ error) {
	storageID := id.IDStringForOutOfProcessConsumptionOnly()
	idPrefix := strings.TrimPrefix(imageRef, "sha256:")
	byID := idPrefix != "" && strings.HasPrefix(storageID, idPrefix)

	var named RegistryImageReference

	if !byID {
		var err error

		named, err = s.imageRegistryReference(ctx, sys, imageRef)
		if err != nil {
			return nil, "", err
		}

		imageRef = named.StringForOutOfProcessConsumptionOnly()
	}

	var scope string

	var policyDigest digest.Digest

	if policyRef != "" {
		policyName, err := s.imageRegistryReference(ctx, sys, policyRef)
		if err != nil {
			return nil, "", err
		}

		policyRef = policyName.StringForOutOfProcessConsumptionOnly()
		scope = policyName.Raw().Name()

		if !byID && named.Raw().Name() != scope {
			return nil, "", fmt.Errorf(
				"image %q and policy reference %q belong to different repositories",
				imageRef,
				policyRef,
			)
		}

		if canonical, ok := policyName.Raw().(reference.Canonical); ok {
			policyDigest = canonical.Digest()
		}

		if byID {
			// A config ID alone can identify several manifests. Prefer the
			// user's repository identity when the selected image was by ID.
			imageRef = policyRef
		}
	}

	if manifest != "" {
		switch {
		case !byID:
			imageRef = named.Raw().Name() + "@" + manifest.String()
		case scope != "":
			imageRef = scope + "@" + manifest.String()
		}
	}

	image, err := s.lookupImage(ctx, imageRef, sandboxID)

	if manifest == "" && byID && scope != "" {
		switch {
		case errors.Is(err, native.ErrImageUnknown):
			image, err = s.findPriorRepositoryImage(ctx, scope, storageID, sandboxID)
		case err == nil && image.ID().Encoded() != storageID:
			image, err = s.findPriorRepositoryImage(ctx, scope, storageID, sandboxID)
		}
	}

	if err != nil {
		return nil, "", nativeImageError(err)
	}

	actualDigest := image.Descriptor.Digest
	if policyDigest != "" && actualDigest != policyDigest {
		return nil, "", fmt.Errorf(
			"image manifest %s does not match policy reference %q", actualDigest, policyRef,
		)
	}

	if !byID {
		canonical, isCanonical := named.Raw().(reference.Canonical)
		if isCanonical && actualDigest != canonical.Digest() {
			return nil, "", fmt.Errorf(
				"image manifest %s does not match the requested reference %s", actualDigest, named,
			)
		}
	}

	if image.ID().Encoded() != storageID ||
		manifest != "" && actualDigest != manifest {
		return nil, "", fmt.Errorf("image %q changed before use", imageRef)
	}

	return image, policyRef, nil
}

func (s *nativeImages) findPriorRepositoryImage(
	ctx context.Context,
	repository, id, sandboxID string,
) (*native.Image, error) {
	catalog, err := s.listScopeImages(ctx, sandboxID)
	if err != nil {
		return nil, err
	}

	var pending *native.Image

	for _, image := range catalog {
		if image.ID().Encoded() != id ||
			!slices.Contains(image.References, repository+"@"+image.Descriptor.Digest.String()) {
			continue
		}

		if pending != nil {
			return nil, fmt.Errorf("image ID %s has several manifests in %s", id, repository)
		}

		pending = image
	}

	if pending == nil {
		return nil, fmt.Errorf(
			"image ID %s has no manifest in %s: %w",
			id,
			repository,
			native.ErrImageUnknown,
		)
	}

	return s.lookupImage(ctx, repository+"@"+pending.Descriptor.Digest.String(), sandboxID)
}

func (s *nativeImages) listScopeImages(
	ctx context.Context,
	sandboxID string,
) ([]*native.Image, error) {
	if sandboxID != "" {
		return s.store.ListSandboxImages(ctx, sandboxID)
	}

	return s.store.ListImages(ctx)
}

func (s *nativeImages) lookupImage(
	ctx context.Context,
	ref, sandboxID string,
) (*native.Image, error) {
	if sandboxID != "" {
		return s.store.ImageStatusForSandbox(ctx, sandboxID, ref)
	}

	return s.store.ImageStatus(ctx, ref)
}

func (s *nativeImages) effectivePolicyPath(sys *types.SystemContext) string {
	if sys != nil && sys.SignaturePolicyPath != "" {
		return sys.SignaturePolicyPath
	}

	return s.policyPath
}

func (s *nativeImages) loadPolicy(sys *types.SystemContext) (*native.Policy, error) {
	policy, err := s.policy.Load(s.effectivePolicyPath(sys))
	if err != nil {
		if policy == nil {
			return nil, fmt.Errorf("%w: %w", crierrors.ErrSignatureValidationFailed, err)
		}

		log.Warnf(s.ctx, "Keeping the last valid image policy: %v", err)
	}

	return policy, nil
}

// NativePolicyReloadError reports the current default policy reload failure.
func NativePolicyReloadError(service ImageServer, sys *types.SystemContext) string {
	if images, ok := service.(*nativeImages); ok {
		if _, err := images.policy.Load(images.effectivePolicyPath(sys)); err != nil {
			return err.Error()
		}
	}

	return ""
}

func (s *nativeImages) verifyImage(
	ctx context.Context,
	sys *types.SystemContext,
	ref string,
	image *native.Image,
) error {
	policy, err := s.loadPolicy(sys)
	if err != nil {
		return err
	}

	return nativePolicyError(s.store.VerifyImageRecord(ctx, policy, ref, image))
}

func nativePolicyError(err error) error {
	if errors.Is(err, native.ErrPolicyDenied) {
		return fmt.Errorf("%w: %w", crierrors.ErrSignatureValidationFailed, err)
	}

	return err
}

func (s *nativeImages) PullImage(
	ctx context.Context,
	name RegistryImageReference,
	options *ImageCopyOptions,
) (RegistryImageReference, error) {
	return s.pullImageForSandbox(ctx, name, options, "")
}

func (s *nativeImages) pullImageForSandbox(
	ctx context.Context,
	name RegistryImageReference,
	options *ImageCopyOptions,
	sandboxID string,
) (RegistryImageReference, error) {
	ref := name.StringForOutOfProcessConsumptionOnly()

	if options == nil {
		options = &ImageCopyOptions{}
	}

	policy, err := s.loadPolicy(options.SourceCtx)
	if err != nil {
		return RegistryImageReference{}, err
	}

	if err := policy.CheckReference(ref); err != nil {
		return RegistryImageReference{}, nativePolicyError(err)
	}

	sources, err := s.registrySources(ctx, name, options.SourceCtx)
	if err != nil {
		return RegistryImageReference{}, err
	}

	pulled, err := s.pullFromRegistry(ctx, name, options, policy, sandboxID, sources)
	if err != nil {
		return RegistryImageReference{}, nativePolicyError(err)
	}

	return references.ParseRegistryImageReferenceFromOutOfProcessData(pulled)
}

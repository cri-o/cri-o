package native

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/distribution/reference"
	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sirupsen/logrus"
)

const (
	artifactOwnerAnnotation = "io.cri-o.native.owner"
	artifactModelFilePath   = "org.cncf.model.filepath"
)

var (
	ErrArtifactUnknown  = errors.New("native artifact not found")
	ErrArtifactInUse    = errors.New("native artifact is in use")
	ErrArtifactIsImage  = errors.New("manifest describes a container image")
	ErrArtifactManifest = errors.New("manifest describes an OCI artifact")
	ErrInvalidArtifact  = errors.New("invalid native OCI artifact")
)

// ArtifactOwner identifies a consumer of a manifest in the shared content store.
type ArtifactOwner string

const (
	ArtifactGeneral         ArtifactOwner = "artifact"
	ArtifactSecurityProfile ArtifactOwner = "security-profile"
)

// ArtifactOptions supplies owner-specific validation before blobs are read.
type ArtifactOptions struct {
	Owner             ArtifactOwner
	ExpectedMediaType string
	MaxSize           int64
	MaxManifestSize   int64
	MaxLayerBytes     int64
	RequestedRef      string
}

// Artifact describes a published asset and its source without loading layer bytes.
type Artifact struct {
	Descriptor oci.Descriptor
	Manifest   *oci.Manifest
	References []string
	Owner      ArtifactOwner
	Size       uint64
	Pinned     bool

	origin string
	layout bool
}

// ArtifactMount identifies a bind-mountable blob and its relative target name.
type ArtifactMount struct {
	SourcePath string
	Name       string
}

func artifactOwnerOf(desc *oci.Descriptor) ArtifactOwner {
	return ArtifactOwner(desc.Annotations[artifactOwnerAnnotation])
}

func (o *ArtifactOptions) normalize() error {
	if o.Owner == "" {
		o.Owner = ArtifactGeneral
	}

	if o.Owner != ArtifactGeneral && o.Owner != ArtifactSecurityProfile {
		return fmt.Errorf("%w: unsupported artifact owner %q", ErrInvalidArtifact, o.Owner)
	}

	if o.Owner == ArtifactSecurityProfile && (o.ExpectedMediaType == "" || o.MaxSize <= 0) {
		return fmt.Errorf(
			"%w: security profiles require a media type and a positive size limit",
			ErrInvalidArtifact,
		)
	}

	return nil
}

func manifestIsArtifact(desc *oci.Descriptor, manifest *oci.Manifest) bool {
	if desc.MediaType != oci.MediaTypeImageManifest {
		return false
	}

	if manifest.ArtifactType != "" {
		return true
	}

	return manifest.Config.MediaType != oci.MediaTypeImageConfig &&
		manifest.Config.MediaType != dockerImageConfig
}

// Validate checks the content metadata against the requested artifact constraints.
func (a *Artifact) Validate(options ArtifactOptions) error {
	if err := options.normalize(); err != nil {
		return err
	}

	if err := options.validateDescriptor(&a.Descriptor); err != nil {
		return err
	}

	_, err := validateArtifactManifest(a.Manifest, &options)

	return err
}

func (o *ArtifactOptions) validateDescriptor(desc *oci.Descriptor) error {
	if (o.ExpectedMediaType != "" || o.MaxLayerBytes > 0) &&
		desc.MediaType != oci.MediaTypeImageManifest {
		return fmt.Errorf("%w: expected a direct OCI manifest", ErrInvalidArtifact)
	}

	if o.MaxManifestSize > 0 && (desc.Size < 0 || desc.Size > o.MaxManifestSize) {
		return fmt.Errorf("%w: manifest exceeds %d bytes", ErrInvalidArtifact, o.MaxManifestSize)
	}

	return nil
}

func artifactMediaType(manifest *oci.Manifest) string {
	if manifest.Config.MediaType == oci.MediaTypeEmptyJSON {
		return manifest.ArtifactType
	}

	return manifest.Config.MediaType
}

func validateArtifactManifest(manifest *oci.Manifest, options *ArtifactOptions) (uint64, error) {
	if options.ExpectedMediaType != "" {
		mediaType := artifactMediaType(manifest)
		if mediaType != options.ExpectedMediaType {
			return 0, fmt.Errorf(
				"%w: artifact has media type %q, expected %q",
				ErrInvalidArtifact,
				mediaType,
				options.ExpectedMediaType,
			)
		}

		if manifest.ArtifactType != "" && manifest.ArtifactType != mediaType {
			return 0, fmt.Errorf(
				"%w: artifact type disagrees with config media type",
				ErrInvalidArtifact,
			)
		}

		if len(manifest.Layers) != 1 {
			return 0, fmt.Errorf("%w: artifact must contain exactly one layer", ErrInvalidArtifact)
		}
	}

	var size uint64

	var layerBytes uint64

	for i, desc := range artifactBlobs(manifest) {
		if err := validateDigest(desc.Digest); err != nil {
			return 0, fmt.Errorf("%w: %w", ErrInvalidArtifact, err)
		}

		if len(desc.URLs) != 0 {
			return 0, fmt.Errorf("%w: blob %s has external URLs", ErrInvalidArtifact, desc.Digest)
		}

		if desc.Size < 0 || uint64(desc.Size) > math.MaxUint64-size {
			return 0, fmt.Errorf("%w: invalid blob size for %s", ErrInvalidArtifact, desc.Digest)
		}

		if options.MaxSize > 0 && desc.Size > options.MaxSize {
			return 0, fmt.Errorf(
				"%w: blob %s has a size of %d bytes, the maximum is %d bytes",
				ErrInvalidArtifact,
				desc.Digest,
				desc.Size,
				options.MaxSize,
			)
		}

		size += uint64(desc.Size)

		if i != 0 && options.MaxLayerBytes > 0 {
			layerBytes += uint64(desc.Size)
			if layerBytes > uint64(options.MaxLayerBytes) {
				return 0, fmt.Errorf(
					"%w: layers exceed %d bytes", ErrInvalidArtifact, options.MaxLayerBytes,
				)
			}
		}
	}

	return size, nil
}

func artifactBlobs(manifest *oci.Manifest) []*oci.Descriptor {
	blobs := make([]*oci.Descriptor, 0, len(manifest.Layers)+1)
	blobs = append(blobs, &manifest.Config)

	for i := range manifest.Layers {
		blobs = append(blobs, &manifest.Layers[i])
	}

	return blobs
}

// ConfigureArtifactStores opens read-only OCI layouts in each configured artifacts directory.
func (s *Store) ConfigureArtifactStores(paths []string) (_ error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var roots []*os.Root

	for _, path := range paths {
		artifactPath := filepath.Join(path, "artifacts")
		if !filepath.IsAbs(path) {
			return errors.Join(
				fmt.Errorf("invalid additional artifact store %q", path),
				closeArtifactRoots(roots),
			)
		}

		root, err := os.OpenRoot(artifactPath)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return errors.Join(err, closeArtifactRoots(roots))
		}

		if _, err := readIndex(root, oci.ImageIndexFile); err != nil {
			logrus.WithError(errors.Join(err, root.Close())).
				Warnf("Skipping unreadable additional artifact store %q", artifactPath)

			continue
		}

		roots = append(roots, root)
	}

	err := closeArtifactRoots(s.artifactRoots)
	s.artifactRoots = roots

	return err
}

func closeArtifactRoots(roots []*os.Root) error {
	failures := make([]error, 0, len(roots))

	for _, root := range roots {
		failures = append(failures, root.Close())
	}

	return errors.Join(failures...)
}

type artifactSource struct {
	root      *os.Root
	indexPath string
	plain     bool
}

func (source artifactSource) platformSelection() platformSelection {
	if source.plain {
		return preferredPlatform
	}

	return storedPlatform
}

func (s *Store) artifactSources() []artifactSource {
	sources := make([]artifactSource, 0, 1+len(s.artifactRoots)+len(s.additional))

	for _, root := range s.artifactRoots {
		sources = append(
			sources,
			artifactSource{root: root, indexPath: oci.ImageIndexFile, plain: true},
		)
	}

	sources = append(sources, artifactSource{root: s.root, indexPath: indexPath})

	for _, root := range s.additional {
		sources = append(sources, artifactSource{root: root.root, indexPath: indexPath})
	}

	return sources
}

func (source artifactSource) blobPath(id digest.Digest) string {
	path := blobPath(id)
	if source.plain {
		return path
	}

	return filepath.Join("store", path)
}

func (source artifactSource) readBlob(desc *oci.Descriptor, value any) error {
	fetch := func(d *oci.Descriptor) (io.ReadCloser, error) {
		return openBlob(source.root, source.blobPath(d.Digest), d.Size)
	}

	_, err := readMetadata(fetch, desc, value)

	return err
}

func (s *Store) artifactSource(artifact *Artifact) (artifactSource, error) {
	if artifact.origin == "" && !artifact.layout {
		return artifactSource{root: s.root, indexPath: indexPath}, nil
	}

	for _, source := range s.artifactSources() {
		if source.root.Name() == artifact.origin && source.plain == artifact.layout {
			return source, nil
		}
	}

	return artifactSource{}, fmt.Errorf(
		"unavailable source for native artifact %s",
		artifact.Descriptor.Digest,
	)
}

func (s *Store) loadArtifact(
	source artifactSource,
	desc *oci.Descriptor,
	owner ArtifactOwner,
) (*Artifact, error) {
	platform, manifest, err := resolveContentManifest(
		desc,
		source.readBlob,
		source.platformSelection(),
	)
	if err != nil {
		return nil, err
	}

	if !manifestIsArtifact(platform, manifest) {
		return nil, ErrArtifactIsImage
	}

	size, err := validateArtifactManifest(manifest, &ArtifactOptions{Owner: owner})
	if err != nil {
		return nil, err
	}

	result := &Artifact{Descriptor: *desc, Manifest: manifest, Owner: owner, Size: size}
	if source.root != s.root {
		result.origin = source.root.Name()
		result.Pinned = true
		result.layout = source.plain
	}

	return result, nil
}

func artifactEligible(source artifactSource, desc *oci.Descriptor, owner ArtifactOwner) bool {
	if !source.plain {
		return artifactOwnerOf(desc) == owner
	}

	if owner != ArtifactGeneral {
		return false
	}

	named, err := reference.ParseNamed(desc.Annotations[oci.AnnotationRefName])
	if err == nil && cosignAttachmentSubject(named) != "" {
		return false
	}

	return true
}

// ListArtifacts returns the currently referenced artifacts for one owner.
func (s *Store) ListArtifacts(ctx context.Context, owner ArtifactOwner) ([]*Artifact, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var result []*Artifact

	seen := make(map[string]bool)
	byDigest := make(map[digest.Digest]*Artifact)

	for _, source := range s.artifactSources() {
		assets, err := s.sourceArtifacts(ctx, source, owner)
		if err != nil {
			if source.root == s.root || ctx.Err() != nil {
				return nil, err
			}

			logrus.WithError(err).
				Warnf("Skipping unreadable additional artifact store %q", source.root.Name())

			continue
		}

		for _, asset := range assets {
			refs := asset.References[:0]
			for _, ref := range asset.References {
				if !seen[ref] {
					refs = append(refs, ref)
					seen[ref] = true
				}
			}

			if len(refs) == 0 {
				continue
			}

			if existing := byDigest[asset.Descriptor.Digest]; existing != nil {
				existing.References = append(existing.References, refs...)
				existing.Pinned = existing.Pinned || asset.Pinned

				continue
			}

			asset.References = refs
			byDigest[asset.Descriptor.Digest] = asset
			result = append(result, asset)
		}
	}

	return result, nil
}

func (s *Store) sourceArtifacts(
	ctx context.Context,
	source artifactSource,
	owner ArtifactOwner,
) ([]*Artifact, error) {
	index, err := readIndex(source.root, source.indexPath)
	if err != nil {
		return nil, err
	}

	assets := make(map[digest.Digest]*Artifact)

	var result []*Artifact

	for i := range index.Manifests {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		desc := &index.Manifests[i]
		if !artifactEligible(source, desc, owner) {
			continue
		}

		asset := assets[desc.Digest]
		if asset == nil {
			asset, err = s.loadArtifact(source, desc, owner)
			if source.plain && errors.Is(err, ErrArtifactIsImage) {
				continue
			}

			if err != nil {
				return nil, err
			}

			assets[desc.Digest] = asset
			result = append(result, asset)
		}

		ref := desc.Annotations[oci.AnnotationRefName]
		if ref == "" {
			ref = desc.Digest.String()
		}

		asset.References = append(asset.References, ref)
	}

	return result, nil
}

// ArtifactStatus resolves an alias or exact artifact digest for the requested owner.
func (s *Store) ArtifactStatus(
	ctx context.Context,
	ref string,
	owner ArtifactOwner,
) (*Artifact, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var unavailable error

	for _, source := range s.artifactSources() {
		asset, err := s.artifactFromSource(ctx, source, ref, owner)
		switch {
		case err == nil:
			return asset, nil
		case errors.Is(err, ErrArtifactUnknown):
		case source.root == s.root || ctx.Err() != nil:
			return nil, err
		default:
			unavailable = errors.Join(unavailable, err)
		}
	}

	if unavailable != nil {
		return nil, unavailable
	}

	return nil, fmt.Errorf("%s: %w", ref, ErrArtifactUnknown)
}

func (s *Store) artifactFromSource(
	ctx context.Context,
	source artifactSource,
	ref string,
	owner ArtifactOwner,
) (*Artifact, error) {
	if parsed, err := reference.ParseNamed(ref); err == nil {
		ref = reference.TagNameOnly(parsed).String()
	}

	index, err := readIndex(source.root, source.indexPath)
	if err != nil {
		return nil, err
	}

	for i := range index.Manifests {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		desc := &index.Manifests[i]
		if !artifactEligible(source, desc, owner) {
			continue
		}

		alias := desc.Annotations[oci.AnnotationRefName]
		if !artifactAliasMatches(alias, ref, owner) && !artifactDigestMatches(desc.Digest, ref) {
			continue
		}

		asset, err := s.loadArtifact(source, desc, owner)
		if source.plain && errors.Is(err, ErrArtifactIsImage) {
			continue
		}

		if err != nil {
			return nil, err
		}

		for j := range index.Manifests {
			peer := &index.Manifests[j]
			if peer.Digest == desc.Digest && artifactEligible(source, peer, owner) {
				asset.References = append(asset.References, peer.Annotations[oci.AnnotationRefName])
			}
		}

		return asset, nil
	}

	return nil, ErrArtifactUnknown
}

func artifactDigestMatches(id digest.Digest, ref string) bool {
	return id.String() == ref || id.Encoded() == ref
}

func artifactAliasMatches(alias, ref string, owner ArtifactOwner) bool {
	if alias == ref {
		return true
	}

	if owner != ArtifactSecurityProfile {
		return false
	}

	stored, err := reference.ParseNamed(alias)
	if err != nil {
		return false
	}

	requested, err := reference.ParseNamed(ref)
	if err != nil {
		return false
	}

	storedDigest, okStored := stored.(reference.Canonical)
	requestedDigest, okRequested := requested.(reference.Canonical)

	return okStored && okRequested && stored.Name() == requested.Name() &&
		storedDigest.Digest() == requestedDigest.Digest()
}

func (s *Store) publishedArtifact(artifact *Artifact) (*Artifact, error) {
	source, err := s.artifactSource(artifact)
	if err != nil {
		return nil, err
	}

	index, err := readIndex(source.root, source.indexPath)
	if err != nil {
		return nil, err
	}

	want := &artifact.Descriptor

	for i := range index.Manifests {
		desc := &index.Manifests[i]
		if artifactEligible(source, desc, artifact.Owner) && desc.Digest == want.Digest &&
			desc.Size == want.Size && desc.MediaType == want.MediaType {
			return s.loadArtifact(source, desc, artifact.Owner)
		}
	}

	return nil, ErrArtifactUnknown
}

// RemoveArtifact removes the owner's references while preserving other owners' data.
func (s *Store) RemoveArtifact(ctx context.Context, ref string, owner ArtifactOwner) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	source := artifactSource{root: s.root, indexPath: indexPath}

	asset, err := s.artifactFromSource(ctx, source, ref, owner)
	if err != nil {
		return err
	}

	inUse, err := s.artifactInUse(&asset.Descriptor)
	if err != nil {
		return err
	}

	if inUse {
		return fmt.Errorf("%s: %w", ref, ErrArtifactInUse)
	}

	index, err := readIndex(s.root, indexPath)
	if err != nil {
		return err
	}

	index.Manifests = slices.DeleteFunc(index.Manifests, func(desc oci.Descriptor) bool {
		return artifactOwnerOf(&desc) == owner && desc.Digest == asset.Descriptor.Digest
	})
	if err := s.writeIndex(index); err != nil {
		return err
	}

	return s.collectGarbage()
}

// ArtifactLayerName returns the name used by legacy and native artifact mounts.
func ArtifactLayerName(annotations map[string]string) string {
	if name, ok := annotations[oci.AnnotationTitle]; ok {
		return name
	}

	return annotations[artifactModelFilePath]
}

// ArtifactMountPaths returns readable sources for the named blobs of an artifact volume.
func (s *Store) ArtifactMountPaths(
	ctx context.Context,
	containerID string,
	artifact *Artifact,
) ([]ArtifactMount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	source, err := s.artifactSource(artifact)
	if err != nil {
		return nil, err
	}

	paths := make([]ArtifactMount, 0, len(artifact.Manifest.Layers))
	names := make(map[string]bool)

	for i := range artifact.Manifest.Layers {
		desc := &artifact.Manifest.Layers[i]

		name := ArtifactLayerName(desc.Annotations)

		if name == "" {
			continue
		}

		if !filepath.IsLocal(name) || filepath.Clean(name) == "." || strings.ContainsRune(name, 0) {
			return nil, fmt.Errorf("%w: unsafe artifact mount name %q", ErrInvalidArtifact, name)
		}

		name = filepath.Clean(name)
		if names[name] {
			return nil, fmt.Errorf(
				"%w: duplicated artifact mount name %q",
				ErrInvalidArtifact,
				name,
			)
		}

		names[name] = true

		path, err := s.artifactMountSource(ctx, containerID, source, desc)
		if err != nil {
			return nil, err
		}

		paths = append(paths, ArtifactMount{SourcePath: path, Name: name})
	}

	for _, mount := range paths {
		for parent := filepath.Dir(mount.Name); parent != "."; parent = filepath.Dir(parent) {
			if names[parent] {
				return nil, fmt.Errorf(
					"%w: artifact mount %q shadows %q",
					ErrInvalidArtifact,
					parent,
					mount.Name,
				)
			}
		}
	}

	return paths, nil
}

// ReadArtifactLayer reads and verifies the bounded layer of an artifact.
func (s *Store) ReadArtifactLayer(
	ctx context.Context,
	artifact *Artifact,
	layer int,
	maxSize int64,
) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.readArtifactLayer(ctx, artifact, layer, maxSize)
}

func (s *Store) readArtifactLayer(
	ctx context.Context,
	artifact *Artifact,
	layer int,
	maxSize int64,
) ([]byte, error) {
	if layer < 0 || layer >= len(artifact.Manifest.Layers) {
		return nil, fmt.Errorf("%w: no artifact layer %d", ErrInvalidArtifact, layer)
	}

	source, err := s.artifactSource(artifact)
	if err != nil {
		return nil, err
	}

	desc := &artifact.Manifest.Layers[layer]
	if maxSize <= 0 || desc.Size < 0 || desc.Size > maxSize {
		return nil, fmt.Errorf("%w: artifact layer exceeds its size limit", ErrInvalidArtifact)
	}

	file, err := openBlob(source.root, source.blobPath(desc.Digest), desc.Size)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(contextReader{ctx: ctx, Reader: file}, desc.Size+1))
	if err != nil {
		return nil, err
	}

	if int64(len(data)) != desc.Size || digest.FromBytes(data) != desc.Digest {
		return nil, fmt.Errorf("%w: artifact layer digest or size mismatch", ErrInvalidArtifact)
	}

	return data, nil
}

func (s *Store) markArtifact(desc *oci.Descriptor, blobs map[string]bool) error {
	source := artifactSource{root: s.root, indexPath: indexPath}
	load := func(d *oci.Descriptor, value any) error {
		if err := source.readBlob(d, value); err != nil {
			return err
		}

		blobs[d.Digest.Encoded()] = true

		return nil
	}

	platform, manifest, err := resolveContentManifest(desc, load, storedPlatform)
	if err != nil {
		return err
	}

	if !manifestIsArtifact(platform, manifest) {
		return ErrArtifactIsImage
	}

	for _, child := range artifactBlobs(manifest) {
		if err := validateDigest(child.Digest); err != nil {
			return err
		}

		blobs[child.Digest.Encoded()] = true
	}

	return nil
}

func (s *Store) checkArtifact(desc *oci.Descriptor) error {
	return s.checkArtifactIn(s.root, desc)
}

func (s *Store) checkArtifactIn(root *os.Root, desc *oci.Descriptor) error {
	source := artifactSource{root: root, indexPath: indexPath}

	artifact, err := s.loadArtifact(source, desc, artifactOwnerOf(desc))
	if err != nil {
		return err
	}

	for _, blob := range artifactBlobs(artifact.Manifest) {
		file, err := openBlob(source.root, source.blobPath(blob.Digest), blob.Size)
		if err != nil {
			return err
		}

		if err := file.Close(); err != nil {
			return err
		}
	}

	return nil
}

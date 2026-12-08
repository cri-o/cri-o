package native

import (
	"context"
	_ "crypto/sha256" // Register OCI's SHA-256 digest algorithm.
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/containerd/platforms"
	encconfig "github.com/containers/ocicrypt/config"
	"github.com/distribution/reference"
	"github.com/klauspost/compress/zstd"
	"github.com/klauspost/pgzip"
	archive "github.com/moby/go-archive"
	"github.com/moby/go-archive/chrootarchive"
	"github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/cpu"
	"golang.org/x/sys/unix"
)

const (
	dockerImageManifest = "application/vnd.docker.distribution.manifest.v2+json"
	dockerImageIndex    = "application/vnd.docker.distribution.manifest.list.v2+json"
	dockerImageConfig   = "application/vnd.docker.container.image.v1+json"
	dockerImageLayer    = "application/vnd.docker.image.rootfs.diff.tar.gzip"
	maxMetadataSize     = 16 << 20
	platformPath        = "io.cri-o.native.platform-path"
)

// Import copies a single-platform OCI layout or tar archive into this store. The index is
// published only after the referenced metadata and unpacked layers are durable.
func (s *Store) Import(ctx context.Context, path, repository string) ([]string, error) {
	return s.importImages(ctx, path, repository, nil)
}

func (s *Store) importImages(
	ctx context.Context,
	path, repository string,
	beforePublication func(),
) (_ []string, retErr error) {
	stage, err := s.beginStagedPull()
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, stage.close()) }()

	staging := stage.root

	source, err := openLayout(ctx, path, staging)
	if err != nil {
		return nil, fmt.Errorf("open OCI layout: %w", err)
	}
	defer source.Close()

	var layout oci.ImageLayout
	if err := readJSON(source, oci.ImageLayoutFile, &layout); err != nil {
		return nil, fmt.Errorf("read source OCI layout: %w", err)
	}

	if layout.Version != oci.ImageLayoutVersion {
		return nil, fmt.Errorf("unsupported source OCI layout version %q", layout.Version)
	}

	input, err := readIndex(source, oci.ImageIndexFile)
	if err != nil {
		return nil, fmt.Errorf("read source index: %w", err)
	}

	fetch := layoutBlobSource(source)

	for i := range input.Manifests {
		delete(input.Manifests[i].Annotations, artifactOwnerAnnotation)
		setImageMetadataOnly(&input.Manifests[i], false)
	}

	images, attachments, err := importLayoutReferences(input, repository, fetch)
	if err != nil {
		return nil, err
	}

	var names []string

	for _, image := range images {
		attach := func(platform *oci.Descriptor) error {
			key := signatureImportKey{repository: image.repository, subject: platform.Digest}

			attachment := attachments[key]
			if attachment == nil {
				return nil
			}

			set, err := importLayoutSignatures(ctx, fetch, key, attachment)
			if err != nil {
				return fmt.Errorf("import signatures for %s: %w", image.refs[0], err)
			}

			if err := storeSignatures(staging, image.desc, set); err != nil {
				return err
			}

			return nil
		}
		if err := importImage(
			ctx,
			func(context.Context) blobSource { return fetch },
			staging,
			image.desc,
			attach,
			nil,
			nil,
			nil,
			0,
			false,
		); err != nil {
			return nil, fmt.Errorf("import %s: %w", image.refs[0], err)
		}

		names = append(names, image.refs[0])
	}

	synced, err := syncImageStage(ctx, staging)
	if err != nil {
		return nil, err
	}

	if beforePublication != nil {
		beforePublication()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	output, err := readIndex(s.root, indexPath)
	if err != nil {
		return nil, fmt.Errorf("read native index: %w", err)
	}

	published := make([]*oci.Descriptor, 0, len(images))
	for _, image := range images {
		s.retainSignatureAliases(output, image.desc, image.refs)
		setImageRefs(output, image.desc, image.refs)
		published = append(published, image.desc)
	}

	if err := s.commitImages(ctx, synced, output, published...); err != nil {
		return nil, err
	}

	return names, nil
}

func (s *Store) createStaging() (*os.Root, error) {
	stagingPath, err := os.MkdirTemp(filepath.Join(s.root.Name(), "staging"), "image-")
	if err != nil {
		return nil, fmt.Errorf("create image staging directory: %w", err)
	}

	staging, err := os.OpenRoot(stagingPath)
	if err != nil {
		return nil, errors.Join(err, os.Remove(stagingPath))
	}

	return staging, nil
}

func closeStaging(staging *os.Root) error {
	return errors.Join(staging.Close(), os.RemoveAll(staging.Name()))
}

func setImageRefs(index *oci.Index, desc *oci.Descriptor, refs []string) {
	setContentRefs(index, desc, refs, "")
}

func setContentRefs(index *oci.Index, desc *oci.Descriptor, refs []string, owner ArtifactOwner) {
	for _, ref := range refs {
		index.Manifests = slices.DeleteFunc(
			index.Manifests, func(existing oci.Descriptor) bool {
				return existing.Annotations[oci.AnnotationRefName] == ref &&
					artifactOwnerOf(&existing) == owner
			},
		)
		entry := *desc

		entry.Annotations = maps.Clone(desc.Annotations)
		if entry.Annotations == nil {
			entry.Annotations = make(map[string]string)
		}

		entry.Annotations[oci.AnnotationRefName] = ref
		if owner != "" {
			entry.Annotations[artifactOwnerAnnotation] = string(owner)
		} else {
			delete(entry.Annotations, artifactOwnerAnnotation)
		}

		index.Manifests = append(index.Manifests, entry)
	}
}

func (s *Store) commitImages(
	ctx context.Context,
	staging syncedImageStage,
	output *oci.Index,
	published ...*oci.Descriptor,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := clearPublishedMasks(staging.root, output, published); err != nil {
		return fmt.Errorf("clear native image masks: %w", err)
	}

	if err := s.publishSynced(staging, layersDirectory, imageBlobsDirectory); err != nil {
		return err
	}

	if err := s.writeIndex(output); err != nil {
		return fmt.Errorf("publish native index: %w", err)
	}

	return nil
}

func readIndex(root *os.Root, path string) (*oci.Index, error) {
	index := new(oci.Index)
	if err := readJSON(root, path, index); err != nil {
		return nil, err
	}

	if index.SchemaVersion != 2 || index.Manifests == nil {
		return nil, errors.New("invalid OCI index")
	}

	return index, nil
}

func importReferences(desc *oci.Descriptor, repository string) ([]string, error) {
	if err := validateDigest(desc.Digest); err != nil {
		return nil, err
	}

	name := desc.Annotations[oci.AnnotationRefName]

	ref, err := reference.ParseNamed(name)
	if err != nil && repository != "" && !strings.ContainsAny(name, "/:@") {
		repo, repoErr := reference.ParseNamed(repository)
		if repoErr != nil || !reference.IsNameOnly(repo) {
			return nil, fmt.Errorf("invalid fully qualified repository %q", repository)
		}

		if name == "" {
			ref, err = reference.WithDigest(repo, desc.Digest)
		} else {
			ref, err = reference.WithTag(repo, name)
		}
	}

	if err != nil || reference.IsNameOnly(ref) {
		return nil, fmt.Errorf(
			"OCI layout reference %q needs a fully qualified tag or digest; use --repository for bare tags",
			name,
		)
	}

	digested, err := reference.WithDigest(reference.TrimNamed(ref), desc.Digest)
	if err != nil {
		return nil, err
	}

	if canonical, ok := ref.(reference.Canonical); ok {
		if canonical.Digest() != desc.Digest {
			return nil, fmt.Errorf("reference %q does not match descriptor %s", name, desc.Digest)
		}

		return []string{digested.String()}, nil
	}

	return []string{ref.String(), digested.String()}, nil
}

type blobSource func(*oci.Descriptor) (io.ReadCloser, error)

func layoutBlobSource(source *os.Root) blobSource {
	return func(desc *oci.Descriptor) (io.ReadCloser, error) {
		return openBlob(source, blobPath(desc.Digest), desc.Size)
	}
}

func importImage(
	ctx context.Context,
	blobSourceFor func(context.Context) blobSource,
	staging *os.Root,
	desc *oci.Descriptor,
	verify func(*oci.Descriptor) error,
	decryption *encconfig.DecryptConfig,
	reuse func(*oci.Descriptor, digest.Digest, digest.Digest, digest.Digest) bool,
	transfer func(context.Context, string, *PullWork) error,
	parallelLayers int,
	metadataOnly bool,
) error {
	fetch := blobSourceFor(ctx)
	load := func(d *oci.Descriptor, value any) error { return stageMetadata(fetch, staging, d, value) }

	platform, manifest, err := resolvePlatformManifest(desc, load, recordPlatform)
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}

	if verify != nil {
		if err := verify(platform); err != nil {
			return err
		}
	}

	if manifest.Config.MediaType != oci.MediaTypeImageConfig &&
		manifest.Config.MediaType != dockerImageConfig {
		return fmt.Errorf(
			"unsupported image configuration media type %q",
			manifest.Config.MediaType,
		)
	}

	var config oci.Image
	if err := stageMetadata(fetch, staging, &manifest.Config, &config); err != nil {
		return fmt.Errorf("read config: %w", err)
	}

	if config.RootFS.Type != "layers" || len(config.RootFS.DiffIDs) != len(manifest.Layers) {
		return errors.New("manifest layers do not match image rootfs")
	}

	for i := range manifest.Layers {
		if err := validateDigest(config.RootFS.DiffIDs[i]); err != nil {
			return fmt.Errorf("invalid diffID: %w", err)
		}

		if err := validateDigest(manifest.Layers[i].Digest); err != nil {
			return fmt.Errorf("invalid layer digest: %w", err)
		}
	}

	if metadataOnly {
		return nil
	}

	missing := make([]LayerWork, 0, len(manifest.Layers))

	var chain digest.Digest

	for i := range manifest.Layers {
		diffID := config.RootFS.DiffIDs[i]
		parent := chain
		next := nextChain(parent, diffID)
		layer := &manifest.Layers[i]

		chain = next
		if reuse != nil && reuse(layer, diffID, parent, next) {
			continue
		}

		missing = append(missing, LayerWork{Descriptor: *layer, DiffID: diffID, Parent: parent})
	}

	if len(missing) == 0 {
		return nil
	}

	if transfer != nil {
		return transfer(ctx, staging.Name(), &PullWork{Layers: missing})
	}

	return unpackLayers(ctx, blobSourceFor, staging, missing, decryption, parallelLayers)
}

func resolveManifest(
	desc *oci.Descriptor,
	load func(*oci.Descriptor, any) error,
) (*oci.Manifest, error) {
	_, manifest, err := resolvePlatformManifest(desc, load, storedPlatform)

	return manifest, err
}

func resolvePlatformManifest(
	desc *oci.Descriptor,
	load func(*oci.Descriptor, any) error,
	selection platformSelection,
) (selected *oci.Descriptor, result *oci.Manifest, retErr error) {
	selected, result, err := resolveContentManifest(desc, load, selection)
	if err != nil {
		return nil, nil, err
	}

	if manifestIsArtifact(selected, result) {
		return nil, nil, ErrArtifactManifest
	}

	return selected, result, nil
}

var errInvalidManifestSchema = errors.New("expected a schema 2 manifest")

type platformSelection int

const (
	preferredPlatform platformSelection = iota
	recordPlatform
	storedPlatform
)

var errNoPlatformManifest = errors.New("image index has no matching manifest")

func resolveContentManifest(
	top *oci.Descriptor,
	load func(*oci.Descriptor, any) error,
	selection platformSelection,
) (*oci.Descriptor, *oci.Manifest, error) {
	host := nativePlatform()

	var recorded []string
	if path := top.Annotations[platformPath]; selection == storedPlatform && path != "" {
		recorded = strings.Split(path, "/")
	}

	desc, manifest, selected, err := walkContentManifest(top, load, &host, selection, recorded, 0)
	if errors.Is(err, errNoPlatformManifest) {
		return nil, nil, fmt.Errorf(
			"image index has no manifest for %s: %w",
			platforms.Format(host),
			err,
		)
	}

	if err == nil && selection == recordPlatform {
		setPlatformPath(top, strings.Join(selected, "/"))
	}

	return desc, manifest, err
}

func walkContentManifest(
	desc *oci.Descriptor,
	load func(*oci.Descriptor, any) error,
	host *oci.Platform,
	selection platformSelection,
	recorded []string,
	depth int,
) (*oci.Descriptor, *oci.Manifest, []string, error) {
	const maxIndexes = 4

	switch desc.MediaType {
	case oci.MediaTypeImageManifest, dockerImageManifest:
		manifest := new(oci.Manifest)
		if err := load(desc, manifest); err != nil {
			return nil, nil, nil, err
		}

		if manifest.SchemaVersion != 2 {
			return nil, nil, nil, errInvalidManifestSchema
		}

		if recorded != nil && depth != len(recorded) {
			return nil, nil, nil, errors.New("invalid recorded image platform path")
		}

		return desc, manifest, nil, nil
	case oci.MediaTypeImageIndex, dockerImageIndex:
		if depth == maxIndexes {
			return nil, nil, nil, errors.New("too many nested image indexes")
		}
	default:
		return nil, nil, nil, fmt.Errorf("unsupported image manifest media type %q", desc.MediaType)
	}

	var index oci.Index
	if err := load(desc, &index); err != nil {
		return nil, nil, nil, err
	}

	if index.SchemaVersion != 2 {
		return nil, nil, nil, errors.New("expected a schema 2 image index")
	}

	candidates, err := platformCandidates(index.Manifests, host, selection, recorded, depth)
	if err != nil {
		return nil, nil, nil, err
	}

	for _, candidate := range candidates {
		leaf, manifest, path, err := walkContentManifest(
			candidate,
			load,
			host,
			selection,
			recorded,
			depth+1,
		)
		if errors.Is(err, errNoPlatformManifest) && recorded == nil {
			continue
		}

		if err != nil {
			return nil, nil, nil, err
		}

		return leaf, manifest, append([]string{candidate.Digest.String()}, path...), nil
	}

	return nil, nil, nil, errNoPlatformManifest
}

func platformCandidates(
	manifests []oci.Descriptor,
	host *oci.Platform,
	selection platformSelection,
	recorded []string,
	depth int,
) ([]*oci.Descriptor, error) {
	var candidates, unqualifiedIndexes []*oci.Descriptor

	if recorded != nil && depth >= len(recorded) {
		return nil, errors.New("incomplete recorded image platform path")
	}

	normalized := platforms.Normalize(*host)
	matcher := platforms.Only(normalized)

	for i := range manifests {
		entry := &manifests[i]
		isIndex := entry.MediaType == oci.MediaTypeImageIndex || entry.MediaType == dockerImageIndex
		matches := entry.Platform != nil &&
			platforms.Normalize(
				*entry.Platform,
			).Architecture == normalized.Architecture && matcher.Match(*entry.Platform)

		switch {
		case recorded != nil:
			if entry.Digest.String() == recorded[depth] &&
				(matches || isIndex && entry.Platform == nil) {
				return []*oci.Descriptor{entry}, nil
			}
		case entry.Platform == nil && isIndex:
			unqualifiedIndexes = append(unqualifiedIndexes, entry)
		case selection == storedPlatform:
			// Older stores kept the first matching OS and architecture.
			if entry.Platform != nil && entry.Platform.OS == host.OS &&
				entry.Platform.Architecture == host.Architecture {
				candidates = append(candidates, entry)
			}
		case matches:
			candidates = append(candidates, entry)
		}
	}

	if recorded != nil {
		return nil, fmt.Errorf(
			"recorded platform manifest %s is unavailable for %s",
			recorded[depth],
			platforms.Format(*host),
		)
	}

	if selection != storedPlatform {
		slices.SortStableFunc(candidates, func(a, b *oci.Descriptor) int {
			if matcher.Less(*a.Platform, *b.Platform) {
				return -1
			}

			if matcher.Less(*b.Platform, *a.Platform) {
				return 1
			}

			return 0
		})
	}

	return append(candidates, unqualifiedIndexes...), nil
}

func setPlatformPath(desc *oci.Descriptor, path string) {
	if desc.Annotations[platformPath] == path {
		return
	}

	desc.Annotations = maps.Clone(desc.Annotations)
	if path == "" {
		delete(desc.Annotations, platformPath)

		return
	}

	if desc.Annotations == nil {
		desc.Annotations = make(map[string]string)
	}

	desc.Annotations[platformPath] = path
}

func nativePlatform() oci.Platform {
	host := platforms.DefaultSpec()
	if host.Architecture == "amd64" {
		host.Variant = amd64Variant()
	}

	return host
}

// amd64Variant uses the available CPU and OS state to select the psABI level.
func amd64Variant() string {
	x86 := &cpu.X86
	if !x86.HasCX16 || !x86.HasLAHF || !x86.HasPOPCNT || !x86.HasSSE3 ||
		!x86.HasSSSE3 || !x86.HasSSE41 || !x86.HasSSE42 {
		return "v1"
	}

	if !x86.HasAVX || !x86.HasAVX2 || !x86.HasBMI1 || !x86.HasBMI2 ||
		!x86.HasF16C || !x86.HasFMA || !x86.HasLZCNT || !x86.HasMOVBE || !x86.HasOSXSAVE {
		return "v2"
	}

	if !x86.HasAVX512F || !x86.HasAVX512BW || !x86.HasAVX512CD ||
		!x86.HasAVX512DQ || !x86.HasAVX512VL {
		return "v3"
	}

	return "v4"
}

func validateDigest(id digest.Digest) error {
	if err := id.Validate(); err != nil {
		return err
	}

	if id.Algorithm() != digest.SHA256 {
		return fmt.Errorf("unsupported digest algorithm %q", id.Algorithm())
	}

	return nil
}

func nextChain(chain, diffID digest.Digest) digest.Digest {
	if chain == "" {
		return diffID
	}

	return digest.FromString(chain.String() + " " + diffID.String())
}

func blobPath(id digest.Digest) string {
	return filepath.Join("blobs", "sha256", id.Encoded())
}

func readMetadata(fetch blobSource, desc *oci.Descriptor, value any) ([]byte, error) {
	if err := validateDigest(desc.Digest); err != nil {
		return nil, err
	}

	if desc.Size < 0 || desc.Size > maxMetadataSize {
		return nil, fmt.Errorf("invalid metadata size %d", desc.Size)
	}

	file, err := fetch(desc)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, desc.Size+1))
	if err != nil {
		return nil, err
	}

	if int64(len(data)) != desc.Size || digest.FromBytes(data) != desc.Digest {
		return nil, fmt.Errorf("metadata blob does not match %s (%d bytes)", desc.Digest, desc.Size)
	}

	return data, json.Unmarshal(data, value)
}

func stageMetadata(fetch blobSource, staging *os.Root, desc *oci.Descriptor, value any) error {
	data, err := readMetadata(fetch, desc, value)
	if err != nil {
		return err
	}

	destination := filepath.Join("store", blobPath(desc.Digest))
	if err := staging.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}

	return staging.WriteFile(destination, data, 0o600)
}

func openBlob(root *os.Root, path string, size int64) (*os.File, error) {
	file, err := root.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}

	info, err := file.Stat()
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}

	if !info.Mode().IsRegular() || info.Size() != size {
		return nil, errors.Join(
			fmt.Errorf("expected a regular blob of %d bytes: %s", size, path),
			file.Close(),
		)
	}

	return file, nil
}

type layerMetadata struct {
	DiffID        digest.Digest    `json:"diffID"`
	Parent        digest.Digest    `json:"parent,omitempty"`
	Blob          digest.Digest    `json:"blob,omitempty"`
	Size          int64            `json:"size,omitempty"`
	Type          string           `json:"type,omitempty"`
	VerifiedBlobs []layerBlobProof `json:"verifiedBlobs,omitempty"`
}

type layerBlobProof struct {
	Digest    digest.Digest `json:"digest"`
	Size      int64         `json:"size"`
	MediaType string        `json:"mediaType"`
}

func isPlainLayer(mediaType string) bool {
	switch mediaType {
	case oci.MediaTypeImageLayer,
		oci.MediaTypeImageLayerGzip,
		oci.MediaTypeImageLayerZstd,
		dockerImageLayer:
		return true
	default:
		return false
	}
}

func (layer *layerMetadata) originalProof() layerBlobProof {
	return layerBlobProof{Digest: layer.Blob, Size: layer.Size, MediaType: layer.Type}
}

func (layer *layerMetadata) hasProof(proof layerBlobProof) bool {
	return layer.originalProof() == proof || slices.Contains(layer.VerifiedBlobs, proof)
}

func (s *Store) reusePlainLayer(desc *oci.Descriptor, diffID, parent, chain digest.Digest) bool {
	if !isPlainLayer(desc.MediaType) {
		return false
	}

	path := filepath.Join(layersDirectory, chain.Encoded())

	var stored layerMetadata
	if err := readJSON(s.root, filepath.Join(path, "meta.json"), &stored); err != nil {
		return false
	}

	proof := layerBlobProof{Digest: desc.Digest, Size: desc.Size, MediaType: desc.MediaType}
	if stored.DiffID != diffID || stored.Parent != parent || !stored.hasProof(proof) {
		return false
	}

	info, err := s.root.Lstat(filepath.Join(path, diffDirectory))

	return err == nil && info.IsDir()
}

// rememberPlainLayerProof adds the staged transport descriptor after unpackLayer
// has verified both the blob and the uncompressed layer. The caller has already
// checked that the published chain contains the same layer and parent.
func (s *Store) rememberPlainLayerProof(path string, staged *layerMetadata) error {
	proof := staged.originalProof()
	if !isPlainLayer(proof.MediaType) {
		return nil
	}

	file := filepath.Join(path, "meta.json")

	var stored layerMetadata
	if err := readJSON(s.root, file, &stored); err != nil {
		return err
	}

	if stored.hasProof(proof) {
		return nil
	}

	stored.VerifiedBlobs = append(stored.VerifiedBlobs, proof)

	s.cachedLayerUsage.Store(nil)

	return writeJSON(s.root, file, &stored)
}

func unpackLayer(
	ctx context.Context,
	fetch blobSource,
	staging *os.Root,
	desc *oci.Descriptor,
	diffID, parent, chain digest.Digest,
	decryption *encconfig.DecryptConfig,
) error {
	if err := validateDigest(desc.Digest); err != nil {
		return err
	}

	if desc.Size < 0 {
		return fmt.Errorf("invalid layer size %d", desc.Size)
	}

	file, err := fetch(desc)
	if err != nil {
		return err
	}
	defer file.Close()

	compressed := desc.Digest.Verifier()
	limited := &io.LimitedReader{R: file, N: desc.Size}

	input := io.TeeReader(contextReader{Reader: limited, ctx: ctx}, compressed)

	stream, err := decryptLayerStream(input, desc, decryption)
	if err != nil {
		return err
	}

	uncompressed, err := decompressLayer(stream.reader, stream.mediaType)
	if err != nil {
		return err
	}
	defer uncompressed.Close()

	diff := diffID.Verifier()
	tar := io.TeeReader(contextReader{Reader: uncompressed, ctx: ctx}, diff)

	tmp, err := os.MkdirTemp(staging.Name(), "layer-")
	if err != nil {
		return err
	}

	if err := chrootarchive.UntarUncompressed(tar, filepath.Join(tmp, "diff"), &archive.TarOptions{
		WhiteoutFormat: archive.OverlayWhiteoutFormat,
		ExcludeXattr:   excludeLayerXattr,
	}); err != nil {
		return err
	}

	if _, err := io.Copy(io.Discard, tar); err != nil {
		return err
	}

	if err := stream.verify(); err != nil {
		return fmt.Errorf("verify layer stream: %w", err)
	}

	if limited.N != 0 || !compressed.Verified() || !diff.Verified() {
		return fmt.Errorf(
			"layer data does not match blob digest %s and diffID %s",
			desc.Digest,
			diffID,
		)
	}

	tmpDir := filepath.Base(tmp)

	metadata, err := json.Marshal(&layerMetadata{
		DiffID: diffID,
		Parent: parent,
		Blob:   desc.Digest,
		Size:   desc.Size,
		Type:   desc.MediaType,
	})
	if err != nil {
		return err
	}

	// The stage is private. The filesystem is synced when the image is published.
	if err := staging.WriteFile(filepath.Join(tmpDir, "meta.json"), metadata, 0o600); err != nil {
		return err
	}

	if err := staging.MkdirAll(layersDirectory, 0o700); err != nil {
		return err
	}

	if err := staging.Rename(tmpDir, filepath.Join(layersDirectory, chain.Encoded())); err != nil &&
		!errors.Is(err, unix.ENOTEMPTY) && !errors.Is(err, fs.ErrExist) {
		return err
	}

	return nil
}

func decompressLayer(reader io.Reader, mediaType string) (io.ReadCloser, error) {
	switch mediaType {
	case oci.MediaTypeImageLayer:
		return io.NopCloser(reader), nil
	case dockerImageLayer, oci.MediaTypeImageLayerGzip:
		return pgzip.NewReaderN(reader, 256<<10, 4)
	case oci.MediaTypeImageLayerZstd:
		decoder, err := zstd.NewReader(reader, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil, err
		}

		return decoder.IOReadCloser(), nil
	default:
		return nil, fmt.Errorf("unsupported image layer media type %q", mediaType)
	}
}

type contextReader struct {
	io.Reader

	ctx context.Context
}

func (r contextReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}

	return r.Reader.Read(buffer)
}

func (s *Store) publish(staging *os.Root, directory string) error {
	entries, err := fs.ReadDir(staging.FS(), directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	if err := s.root.MkdirAll(directory, 0o700); err != nil {
		return err
	}

	for _, entry := range entries {
		path := filepath.Join(directory, entry.Name())

		staged := filepath.Join(stagingDirectory, filepath.Base(staging.Name()), path)
		if directory != layersDirectory {
			if err := s.publishBlob(staged, path); err != nil {
				return fmt.Errorf("publish %s: %w", path, err)
			}

			continue
		}

		err := s.root.Rename(staged, path)
		// An existing unpacked layer is immutable and already has the same chainID.
		if entry.IsDir() && (errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, fs.ErrExist)) {
			var metadata layerMetadata
			if err := readJSON(staging, filepath.Join(path, "meta.json"), &metadata); err != nil {
				return err
			}

			if err := s.checkLayer(path, metadata.DiffID, metadata.Parent); err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					return fmt.Errorf("cannot reuse %s: %w", path, err)
				}

				if err := s.replaceMissingLayer(staged, path, entry.Name()); err != nil {
					return fmt.Errorf("repair native layer %s: %w", path, err)
				}

				continue
			}

			if err := s.rememberPlainLayerProof(path, &metadata); err != nil {
				return fmt.Errorf("remember verified blob for %s: %w", path, err)
			}

			continue
		}

		if err != nil {
			return fmt.Errorf("publish %s: %w", path, err)
		}

		s.cachedLayerUsage.Store(nil)
	}

	return nil
}

package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"

	"github.com/distribution/reference"
	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/cri-o/cri-o/internal/log"
)

// CachedArtifact checks a digest-pinned profile without registry access and
// records the requested reference under the profile owner on success.
func (s *Store) CachedArtifact(
	ctx context.Context,
	ref string,
	policy *Policy,
	options ArtifactOptions,
) (*Artifact, error) {
	if err := options.normalize(); err != nil {
		return nil, err
	}

	if options.Owner != ArtifactSecurityProfile {
		return nil, ErrArtifactUnknown
	}

	named, err := reference.ParseNamed(ref)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidArtifact, err)
	}

	canonical, ok := named.(reference.Canonical)
	if !ok {
		return nil, fmt.Errorf(
			"%w: a security profile reference must include a digest",
			ErrInvalidArtifact,
		)
	}

	alias, err := options.profileAlias(canonical)
	if err != nil {
		return nil, err
	}

	ref = canonical.String()
	if policy != nil {
		if err := policy.CheckReference(ref); err != nil {
			return nil, err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	source := artifactSource{root: s.root, indexPath: indexPath}

	var selected *Artifact

	for _, owner := range []ArtifactOwner{options.Owner, ArtifactGeneral} {
		for _, lookup := range []string{alias, canonical.Digest().String()} {
			asset, err := s.artifactFromSource(ctx, source, lookup, owner)
			if errors.Is(err, ErrArtifactUnknown) {
				continue
			}

			if err != nil {
				return nil, err
			}

			if err := asset.Validate(options); err != nil {
				return nil, err
			}

			if _, err := s.readArtifactLayer(ctx, asset, 0, options.MaxSize); err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}

				return nil, err
			}

			if policy != nil {
				if err := s.verifyArtifactLocked(ctx, policy, ref, asset); err != nil {
					if errors.Is(err, ErrPolicyDenied) {
						continue
					}

					return nil, err
				}
			}

			selected = asset

			break
		}

		if selected != nil {
			break
		}
	}

	if selected == nil {
		return nil, ErrArtifactUnknown
	}

	if selected.Owner == options.Owner &&
		selected.Descriptor.Annotations[oci.AnnotationRefName] == alias {
		return selected, nil
	}

	index, err := readIndex(s.root, indexPath)
	if err != nil {
		return nil, err
	}

	previous, err := reference.ParseNamed(selected.Descriptor.Annotations[oci.AnnotationRefName])
	if err != nil || previous.Name() != canonical.Name() {
		selected.Descriptor.Annotations = maps.Clone(selected.Descriptor.Annotations)
		delete(selected.Descriptor.Annotations, signatureSetDigest)
		delete(selected.Descriptor.Annotations, signatureSetSize)
	}

	setContentRefs(index, &selected.Descriptor, []string{alias}, options.Owner)

	if err := s.writeIndex(index); err != nil {
		return nil, err
	}

	return s.artifactFromSource(ctx, source, alias, options.Owner)
}

// PullArtifactFrom resolves the specified endpoint, enforces policy for the
// logical reference, and records the selected owner in the shared store.
func (s *Store) PullArtifactFrom(
	ctx context.Context,
	logical, source string,
	pullOptions *PullOptions,
	options ArtifactOptions,
) (result *Artifact, cached bool, retErr error) {
	if err := options.normalize(); err != nil {
		return nil, false, err
	}

	if options.Owner == ArtifactSecurityProfile {
		var policy *Policy
		if pullOptions != nil {
			policy = pullOptions.Policy
		}

		asset, err := s.CachedArtifact(ctx, logical, policy, options)
		if !errors.Is(err, ErrArtifactUnknown) {
			return asset, err == nil, err
		}
	}

	pull, err := preparePull(ctx, logical, source, pullOptions)
	if err != nil {
		return nil, false, err
	}

	asset, err := s.pullArtifact(ctx, pull, &options)

	return asset, false, err
}

func (s *Store) pullArtifact(
	ctx context.Context,
	pull *preparedPull,
	options *ArtifactOptions,
) (_ *Artifact, retErr error) {
	if err := options.validateDescriptor(&pull.descriptor); err != nil {
		return nil, err
	}

	refs, err := artifactReferences(pull.logical, pull.descriptor.Digest)
	if err != nil {
		return nil, err
	}

	if options.Owner == ArtifactSecurityProfile {
		canonical, ok := pull.logical.(reference.Canonical)
		if !ok {
			return nil, fmt.Errorf("%w: profile reference lacks a digest", ErrInvalidArtifact)
		}

		alias, err := options.profileAlias(canonical)
		if err != nil {
			return nil, err
		}

		refs = []string{alias}
	}

	stage, err := s.beginStagedPull()
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, stage.close()) }()

	fetch := remoteBlobSourceWithProgress(ctx, pull.registry, pull.options)
	load := func(desc *oci.Descriptor, value any) error { return stageMetadata(fetch, stage.root, desc, value) }

	platform, manifest, err := resolveContentManifest(&pull.descriptor, load, recordPlatform)
	if err != nil {
		_, syntaxError := errors.AsType[*json.SyntaxError](err)
		_, typeError := errors.AsType[*json.UnmarshalTypeError](err)

		if syntaxError || typeError || errors.Is(err, errInvalidManifestSchema) {
			return nil, errors.Join(ErrInvalidArtifact, err)
		}

		return nil, err
	}

	if !manifestIsArtifact(platform, manifest) {
		return nil, ErrArtifactIsImage
	}

	if _, err := validateArtifactManifest(manifest, options); err != nil {
		return nil, err
	}

	if err := pull.stageSignatures(ctx, stage.root, platform.Digest); err != nil {
		return nil, err
	}

	blobs, err := stage.missingArtifactBlobs(ctx, artifactBlobs(manifest))
	if err != nil {
		return nil, err
	}

	if pull.options.Transfer != nil && len(blobs) != 0 {
		if err := pull.options.Transfer(
			ctx, stage.root.Name(), &PullWork{Blobs: blobs},
		); err != nil {
			return nil, err
		}
	} else if err := transferArtifactBlobs(ctx, fetch, stage.root, blobs); err != nil {
		return nil, err
	}

	if pull.descriptor.Annotations == nil {
		pull.descriptor.Annotations = make(map[string]string)
	}

	pull.descriptor.Annotations[artifactOwnerAnnotation] = string(options.Owner)
	setImageMetadataOnly(&pull.descriptor, false)

	synced, err := syncImageStage(ctx, stage.root)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	index, err := readIndex(s.root, indexPath)
	if err != nil {
		return nil, err
	}

	s.retainSignatureAliases(index, &pull.descriptor, refs)
	setContentRefs(index, &pull.descriptor, refs, options.Owner)

	if err := s.commitImages(ctx, synced, index); err != nil {
		return nil, err
	}

	source := artifactSource{root: s.root, indexPath: indexPath}

	return s.artifactFromSource(ctx, source, pull.logical.String(), options.Owner)
}

func (o *ArtifactOptions) profileAlias(ref reference.Canonical) (string, error) {
	if o.RequestedRef == "" {
		return ref.String(), nil
	}

	alias, err := reference.ParseNamed(o.RequestedRef)
	if err != nil {
		return "", fmt.Errorf("%w: parse profile alias: %w", ErrInvalidArtifact, err)
	}

	digested, ok := alias.(reference.Canonical)
	if !ok || alias.Name() != ref.Name() || digested.Digest() != ref.Digest() {
		return "", fmt.Errorf(
			"%w: profile alias %q differs from %s", ErrInvalidArtifact, alias, ref,
		)
	}

	return o.RequestedRef, nil
}

func (pull *preparedPull) stageSignatures(
	ctx context.Context,
	staging *os.Root,
	subject digest.Digest,
) error {
	delete(pull.descriptor.Annotations, signatureSetDigest)
	delete(pull.descriptor.Annotations, signatureSetSize)

	ref := pull.logical.String()

	set, fetchErr := fetchSignatures(ctx, pull.registry, pull.logical.Name(), subject)
	if policy := pull.options.Policy; policy != nil {
		if err := policy.verifySignatures(ctx, ref, set); err != nil {
			return errors.Join(err, fetchErr)
		}
	}

	if fetchErr != nil {
		log.Warnf(ctx, "Unable to fetch optional cosign signatures for %s: %v", ref, fetchErr)
	}

	return storeSignatures(staging, &pull.descriptor, set)
}

func artifactReferences(named reference.Named, id digest.Digest) ([]string, error) {
	manifest, err := reference.WithDigest(reference.TrimNamed(named), id)
	if err != nil {
		return nil, err
	}

	refs := []string{manifest.String()}

	if _, ok := named.(reference.Canonical); !ok {
		refs = append(refs, named.String())
	}

	return refs, nil
}

func (p *stagedPull) missingArtifactBlobs(
	ctx context.Context,
	blobs []*oci.Descriptor,
) ([]*oci.Descriptor, error) {
	missing := make([]*oci.Descriptor, 0, len(blobs))

	for _, desc := range blobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		reused, err := p.reuseArtifactBlob(ctx, desc)
		if err != nil {
			return nil, err
		}

		if !reused {
			missing = append(missing, desc)
		}
	}

	return missing, nil
}

func (p *stagedPull) reuseArtifactBlob(ctx context.Context, desc *oci.Descriptor) (bool, error) {
	if desc.Size == math.MaxInt64 {
		return false, nil
	}

	path := filepath.Join("store", blobPath(desc.Digest))
	if err := p.root.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}

	staged := filepath.Join(stagingDirectory, filepath.Base(p.root.Name()), path)

	// Take a private link while the published name is protected from GC.
	// Check the linked bytes with no store lock held.
	p.store.mu.RLock()
	linkErr := p.store.root.Link(path, staged)
	p.store.mu.RUnlock()

	if linkErr != nil && !errors.Is(linkErr, fs.ErrExist) {
		return false, nil
	}

	file, err := openBlob(p.root, path, desc.Size)
	if err == nil {
		verifier := desc.Digest.Verifier()
		reader := io.LimitReader(contextReader{ctx: ctx, Reader: file}, desc.Size+1)
		size, readErr := io.Copy(verifier, reader)

		if errors.Join(readErr, file.Close()) == nil && size == desc.Size && verifier.Verified() {
			// A hardlink shares its mode with the published inode. Leave
			// mode changes to the existing download and mount paths.
			return true, nil
		}
	}

	if err := p.root.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("discard invalid staged artifact blob %s: %w", desc.Digest, err)
	}

	return false, ctx.Err()
}

func transferArtifactBlobs(
	ctx context.Context,
	fetch blobSource,
	staging *os.Root,
	blobs []*oci.Descriptor,
) error {
	for _, desc := range blobs {
		if err := copyArtifactBlob(ctx, fetch, staging, desc); err != nil {
			return fmt.Errorf("stage artifact blob %s: %w", desc.Digest, err)
		}
	}

	return nil
}

func copyArtifactBlob(
	ctx context.Context,
	fetch blobSource,
	staging *os.Root,
	desc *oci.Descriptor,
) (retErr error) {
	if desc.Size < 0 || desc.Size == math.MaxInt64 {
		return fmt.Errorf("%w: invalid blob size for %s", ErrInvalidArtifact, desc.Digest)
	}

	path := filepath.Join("store", blobPath(desc.Digest))
	if err := staging.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	file, err := staging.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		existing, err := openBlob(staging, path, desc.Size)
		if err != nil {
			return err
		}

		return existing.Close()
	}

	if err != nil {
		return err
	}

	defer func() { retErr = errors.Join(retErr, file.Close()) }()

	blob, err := fetch(desc)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, blob.Close()) }()

	verifier := desc.Digest.Verifier()
	reader := io.LimitReader(contextReader{ctx: ctx, Reader: blob}, desc.Size+1)

	written, err := io.Copy(io.MultiWriter(file, verifier), reader)
	if err != nil {
		return err
	}

	if written != desc.Size || !verifier.Verified() {
		return fmt.Errorf(
			"%w: artifact blob does not match expected digest and size",
			ErrInvalidArtifact,
		)
	}

	return file.Chmod(0o444)
}

// VerifyArtifactRecord checks the already selected record against a scoped policy.
func (s *Store) VerifyArtifactRecord(
	ctx context.Context,
	policy *Policy,
	ref string,
	artifact *Artifact,
) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.verifyArtifactLocked(ctx, policy, ref, artifact)
}

func (s *Store) verifyArtifactLocked(
	ctx context.Context,
	policy *Policy,
	ref string,
	artifact *Artifact,
) error {
	if artifact == nil || policy == nil {
		return ErrPolicyDenied
	}

	reqs, err := policy.requirementsForReference(ref)
	if err != nil {
		return err
	}

	named, err := referenceMatchesManifest(ref, artifact.Descriptor.Digest)
	if err != nil {
		return err
	}

	if allowsWithoutSignatures(reqs) {
		return nil
	}

	if err := policy.CheckReference(ref); err != nil {
		return err
	}

	source, err := s.artifactSource(artifact)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPolicyDenied, err)
	}

	platform, _, err := resolveContentManifest(
		&artifact.Descriptor,
		source.readBlob,
		source.platformSelection(),
	)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPolicyDenied, err)
	}

	var set *signatureSet
	if source.plain {
		set, err = readLayoutArtifactSignatures(ctx, source.root, named.Name(), platform.Digest)
	} else {
		set, err = readArtifactSignatureSet(source, artifact)
	}

	if err != nil {
		return fmt.Errorf("%w: read stored artifact signatures: %w", ErrPolicyDenied, err)
	}

	if set != nil && set.Subject != platform.Digest {
		return fmt.Errorf(
			"%w: stored cosign signatures belong to a different artifact manifest",
			ErrPolicyDenied,
		)
	}

	return policy.verifySignatures(ctx, ref, set)
}

func readArtifactSignatureSet(source artifactSource, artifact *Artifact) (*signatureSet, error) {
	desc, err := storedSignatureDescriptor(&artifact.Descriptor)
	if err != nil || desc == nil {
		return nil, err
	}

	set := new(signatureSet)
	if err := source.readBlob(desc, set); err != nil {
		return nil, err
	}

	return set, nil
}

func readLayoutArtifactSignatures(
	ctx context.Context,
	root *os.Root,
	repository string,
	subject digest.Digest,
) (*signatureSet, error) {
	index, err := readIndex(root, oci.ImageIndexFile)
	if err != nil {
		return nil, err
	}

	key := signatureImportKey{repository: repository, subject: subject}

	for i := range index.Manifests {
		desc := &index.Manifests[i]

		named, err := reference.ParseNamed(desc.Annotations[oci.AnnotationRefName])
		if err != nil || named.Name() != repository || cosignAttachmentSubject(named) != subject {
			continue
		}

		return importLayoutSignatures(ctx, layoutBlobSource(root), key, desc)
	}

	return nil, nil
}

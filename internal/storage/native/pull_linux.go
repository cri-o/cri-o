package native

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	encconfig "github.com/containers/ocicrypt/config"
	"github.com/distribution/reference"
	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sirupsen/logrus"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/retry"

	"github.com/cri-o/cri-o/internal/log"
)

// PullOptions holds connection settings for the requested registry.
type PullOptions struct {
	Credentials      auth.Credential
	Client           *http.Client
	TokenClient      *http.Client
	Policy           *Policy
	Decryption       *encconfig.DecryptConfig
	PlainHTTP        bool
	Progress         func(PullProgress)
	ProgressInterval time.Duration
	SandboxID        string
	MetadataOnly     bool
	Transfer         func(context.Context, string, *PullWork) error
	ParallelLayers   int
}

// Pull streams an image's layers directly into the store. A registry that
// advertises byte ranges can resume an interrupted blob read.
func (s *Store) Pull(ctx context.Context, image string, options *PullOptions) (string, error) {
	return s.PullFrom(ctx, image, image, options)
}

// PullFrom fetches an image from the selected registry endpoint and publishes it
// under the user's logical reference. Mirror endpoints never become aliases.
func (s *Store) PullFrom(
	ctx context.Context,
	image, source string,
	options *PullOptions,
) (string, error) {
	pull, err := preparePull(ctx, image, source, options)
	if err != nil {
		return "", err
	}

	return s.pullResolved(ctx, pull.registry, pull.logical, &pull.descriptor, pull.options)
}

type preparedPull struct {
	registry   *remote.Repository
	logical    reference.Named
	descriptor oci.Descriptor
	options    *PullOptions
}

func preparePull(
	ctx context.Context,
	image, source string,
	options *PullOptions,
) (*preparedPull, error) {
	logical, err := reference.ParseNamed(image)
	if err != nil {
		return nil, fmt.Errorf("parse fully qualified image name %q: %w", image, err)
	}

	logical = reference.TagNameOnly(logical)

	if options == nil {
		options = &PullOptions{}
	}

	if options.MetadataOnly {
		if err := validContainerID(options.SandboxID); err != nil {
			return nil, fmt.Errorf("metadata-only image requires a native sandbox: %w", err)
		}
	}

	if options.Policy != nil {
		if err := options.Policy.CheckReference(logical.String()); err != nil {
			return nil, err
		}
	}

	physical, err := reference.ParseNamed(source)
	if err != nil {
		return nil, fmt.Errorf("parse fully qualified image endpoint %q: %w", source, err)
	}

	physical = reference.TagNameOnly(physical)
	if requested, ok := logical.(reference.Canonical); ok {
		actual, ok := physical.(reference.Canonical)
		if !ok || requested.Digest() != actual.Digest() {
			return nil, fmt.Errorf(
				"endpoint %s does not preserve requested digest %s",
				physical,
				requested.Digest(),
			)
		}
	}

	registry, err := pullRepository(physical, options)
	if err != nil {
		return nil, err
	}

	var selector string

	switch typed := physical.(type) {
	case reference.Canonical:
		selector = typed.Digest().String()
	case reference.NamedTagged:
		selector = typed.Tag()
	default:
		return nil, fmt.Errorf("image endpoint %q needs a tag or digest", source)
	}

	desc, err := registry.Resolve(ctx, selector)
	if err != nil {
		return nil, fmt.Errorf("resolve image %s: %w", physical, err)
	}

	if requested, ok := physical.(reference.Canonical); ok && requested.Digest() != desc.Digest {
		return nil, fmt.Errorf(
			"resolved digest %s differs from endpoint digest %s",
			desc.Digest,
			requested.Digest(),
		)
	}

	return &preparedPull{
		registry:   registry,
		logical:    logical,
		descriptor: desc,
		options:    options,
	}, nil
}

func pullRepository(physical reference.Named, options *PullOptions) (*remote.Repository, error) {
	registry, err := remote.NewRepository(reference.TrimNamed(physical).Name())
	if err != nil {
		return nil, err
	}

	httpClient := retry.DefaultClient
	if options.Client != nil {
		httpClient = options.Client
	}

	registry.PlainHTTP = options.PlainHTTP
	registry.Client = &auth.Client{
		Client:      httpClient,
		TokenClient: options.TokenClient,
		Credential:  auth.StaticCredential(registry.Reference.Registry, options.Credentials),
		Cache:       auth.NewCache(),
		Header:      http.Header{"User-Agent": []string{"CRI-O"}},
	}

	return registry, nil
}

func (s *Store) pullResolved(
	ctx context.Context,
	registry *remote.Repository,
	named reference.Named,
	desc *oci.Descriptor,
	options *PullOptions,
) (_ string, retErr error) {
	if err := validateDigest(desc.Digest); err != nil {
		return "", err
	}

	canonical := desc.Digest
	if requested, ok := named.(reference.Canonical); ok && requested.Digest() != canonical {
		return "", fmt.Errorf(
			"resolved digest %s differs from requested digest %s",
			canonical,
			requested.Digest(),
		)
	}

	digested, err := reference.WithDigest(reference.TrimNamed(named), canonical)
	if err != nil {
		return "", err
	}

	delete(desc.Annotations, signatureSetDigest)
	delete(desc.Annotations, signatureSetSize)
	delete(desc.Annotations, artifactOwnerAnnotation)
	setImageMetadataOnly(desc, options.MetadataOnly)

	var verifiedSubject digest.Digest

	var evidence *signatureSet

	verify := func(subject digest.Digest) (*signatureSet, error) {
		if verifiedSubject == subject {
			return evidence, nil
		}

		ref := named.String()

		set, fetchErr := fetchSignatures(ctx, registry, named.Name(), subject)
		if options.Policy != nil {
			if err := options.Policy.verifySignatures(ctx, ref, set); err != nil {
				return nil, errors.Join(err, fetchErr)
			}
		}

		if fetchErr != nil {
			log.Warnf(ctx, "Unable to fetch optional cosign signatures for %s: %v", ref, fetchErr)
		}

		verifiedSubject, evidence = subject, set

		return evidence, nil
	}

	refs := []string{digested.String()}

	if ref, ok := named.(reference.NamedTagged); ok {
		tagged, err := reference.WithTag(reference.TrimNamed(named), ref.Tag())
		if err != nil {
			return "", err
		}

		refs = append(refs, tagged.String())
	}

	if !options.MetadataOnly {
		warm, err := s.tryWarmPull(ctx, desc, refs, verify)
		if err != nil {
			return "", fmt.Errorf("pull %s: %w", named, err)
		}

		if warm {
			return digested.String(), nil
		}
	}

	pull, err := s.beginStagedPull()
	if err != nil {
		return "", err
	}
	defer func() {
		if err := pull.close(); err != nil {
			if retErr != nil {
				retErr = errors.Join(retErr, err)
			} else {
				logrus.WithError(err).Warn("Cleaning up native pull staging after publication")
			}
		}
	}()

	if err := importImage(
		ctx,
		func(ctx context.Context) blobSource { return remoteBlobSourceWithProgress(ctx, registry, options) },
		pull.root,
		desc,
		func(platform *oci.Descriptor) error {
			set, err := verify(platform.Digest)
			if err != nil {
				return err
			}

			return storeSignatures(pull.root, desc, set)
		},
		options.Decryption,
		pull.reusePlainLayer,
		options.Transfer,
		options.ParallelLayers,
		options.MetadataOnly,
	); err != nil {
		return "", fmt.Errorf("pull %s: %w", named, err)
	}

	synced, err := syncImageStage(ctx, pull.root)
	if err != nil {
		return "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if options.MetadataOnly {
		if err := s.commitRuntimePull(ctx, synced, desc, refs, options.SandboxID); err != nil {
			return "", err
		}

		return digested.String(), nil
	}

	output, err := readIndex(s.root, indexPath)
	if err != nil {
		return "", fmt.Errorf("read native index: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return "", err
	}

	if !s.indexSyncPending && pull.alreadyPublished(output, desc, refs) {
		return digested.String(), nil
	}

	s.retainSignatureAliases(output, desc, refs)
	setImageRefs(output, desc, refs)

	if err := s.commitImages(ctx, synced, output, desc); err != nil {
		return "", err
	}

	return digested.String(), nil
}

func remoteBlobSource(ctx context.Context, repo *remote.Repository) blobSource {
	return func(desc *oci.Descriptor) (io.ReadCloser, error) {
		body, err := repo.Fetch(ctx, *desc)
		if err != nil {
			return nil, err
		}

		seekable, ok := body.(io.ReadSeekCloser)
		if !ok {
			return body, nil
		}

		return &resumableBlob{
			ReadSeekCloser: seekable,
			ctx:            ctx,
			size:           desc.Size,
		}, nil
	}
}

type resumableBlob struct {
	io.ReadSeekCloser

	ctx      context.Context
	size     int64
	offset   int64
	attempts int
}

func (b *resumableBlob) Read(p []byte) (int, error) {
	const maxResumes = 3

	for {
		n, err := b.ReadSeekCloser.Read(p)
		b.offset += int64(n)

		if err == nil || b.offset >= b.size || b.ctx.Err() != nil || b.attempts >= maxResumes {
			return n, err
		}

		b.attempts++
		if resumeErr := b.resume(); resumeErr != nil {
			return n, fmt.Errorf(
				"resume image download at byte %d: %w",
				b.offset,
				errors.Join(err, resumeErr),
			)
		}

		if n > 0 {
			return n, nil
		}
	}
}

func (b *resumableBlob) resume() error {
	// ORAS leaves a seek to the current offset in place. Seeking to the
	// end first closes the exhausted response without sending a request.
	if _, err := b.Seek(0, io.SeekEnd); err != nil {
		return err
	}

	_, err := b.Seek(b.offset, io.SeekStart)

	return err
}

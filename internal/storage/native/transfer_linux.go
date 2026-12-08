package native

import (
	"context"
	"errors"
	"fmt"
	"os"

	encconfig "github.com/containers/ocicrypt/config"
	"github.com/distribution/reference"
	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"
)

// PullWork is the content a pull still needs after inspecting local layers.
type PullWork struct {
	Layers []LayerWork       `json:"layers,omitempty"`
	Blobs  []*oci.Descriptor `json:"blobs,omitempty"`
}

// LayerWork records the verified metadata needed to unpack a requested layer.
type LayerWork struct {
	Descriptor oci.Descriptor `json:"descriptor"`
	DiffID     digest.Digest  `json:"diffID"`
	Parent     digest.Digest  `json:"parent,omitempty"`
}

// TransferPullWork downloads and validates the requested content in the
// private staging directory owned by the daemon.
func TransferPullWork(
	ctx context.Context,
	path, physical string,
	work *PullWork,
	options *PullOptions,
) (retErr error) {
	named, err := reference.ParseNamed(physical)
	if err != nil {
		return err
	}

	repo, err := pullRepository(named, options)
	if err != nil {
		return err
	}

	staging, err := os.OpenRoot(path)
	if err != nil {
		return err
	}

	defer func() { retErr = errors.Join(retErr, staging.Close()) }()

	source := func(ctx context.Context) blobSource {
		return remoteBlobSourceWithProgress(ctx, repo, options)
	}

	if err := unpackLayers(
		ctx, source, staging, work.Layers, options.Decryption, options.ParallelLayers,
	); err != nil {
		return err
	}

	return transferArtifactBlobs(ctx, source(ctx), staging, work.Blobs)
}

func unpackLayers(
	ctx context.Context,
	source func(context.Context) blobSource,
	staging *os.Root,
	layers []LayerWork,
	decryption *encconfig.DecryptConfig,
	parallelLayers int,
) error {
	if parallelLayers <= 0 {
		parallelLayers = 3
	}

	group, layerCtx := errgroup.WithContext(ctx)
	group.SetLimit(parallelLayers)

	fetch := source(layerCtx)

	for i := range layers {
		layer := &layers[i]

		group.Go(func() error {
			if err := layerCtx.Err(); err != nil {
				return err
			}

			chain := nextChain(layer.Parent, layer.DiffID)
			if err := unpackLayer(
				layerCtx, fetch, staging, &layer.Descriptor,
				layer.DiffID, layer.Parent, chain, decryption,
			); err != nil {
				return fmt.Errorf("unpack layer %s: %w", layer.Descriptor.Digest, err)
			}

			return nil
		})
	}

	return group.Wait()
}

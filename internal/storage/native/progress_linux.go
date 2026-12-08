package native

import (
	"context"
	"errors"
	"io"
	"time"

	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote"
)

// PullProgress reports reads from a registry object before any decryption.
type PullProgress struct {
	Descriptor *oci.Descriptor
	Offset     uint64
	Bytes      uint64
	Done       bool
}

func remoteBlobSourceWithProgress(
	ctx context.Context,
	repo *remote.Repository,
	options *PullOptions,
) blobSource {
	fetch := remoteBlobSource(ctx, repo)
	if options.Progress == nil || options.ProgressInterval <= 0 {
		return fetch
	}

	return func(desc *oci.Descriptor) (io.ReadCloser, error) {
		body, err := fetch(desc)
		if err != nil {
			return nil, err
		}

		wrapped := &pullProgressReader{
			ReadCloser: body,
			desc:       desc,
			progress:   options.Progress,
			interval:   options.ProgressInterval,
		}
		wrapped.report(false)

		return wrapped, nil
	}
}

type pullProgressReader struct {
	io.ReadCloser

	desc       *oci.Descriptor
	progress   func(PullProgress)
	interval   time.Duration
	reportedAt time.Time
	offset     uint64
	reported   uint64
	done       bool
}

func (r *pullProgressReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.offset += uint64(n)

	switch {
	case r.done:
	case errors.Is(err, io.EOF) && r.offset == uint64(r.desc.Size):
		r.report(true)
	case n > 0 && time.Since(r.reportedAt) >= r.interval:
		r.report(false)
	}

	return n, err
}

func (r *pullProgressReader) Close() error {
	if !r.done && (r.offset == uint64(r.desc.Size) || r.offset != r.reported) {
		r.report(r.offset == uint64(r.desc.Size))
	}

	return r.ReadCloser.Close()
}

func (r *pullProgressReader) report(done bool) {
	r.progress(PullProgress{
		Descriptor: r.desc,
		Offset:     r.offset,
		Bytes:      r.offset - r.reported,
		Done:       done,
	})
	r.reportedAt = time.Now()
	r.reported = r.offset
	r.done = done
}

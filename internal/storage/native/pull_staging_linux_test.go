package native

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestConcurrentPullKeepsReusedLayerDuringImageRemoval(t *testing.T) {
	t.Parallel()

	warm := oci.Descriptor{
		MediaType: oci.MediaTypeImageLayer,
		Digest:    digest.FromString("warm"),
		Size:      4,
	}
	cold := oci.Descriptor{
		MediaType: oci.MediaTypeImageLayer,
		Digest:    digest.FromString("cold"),
		Size:      4,
	}
	fixtures := make(map[string]http.HandlerFunc)
	addConcurrentPullImage(t, fixtures, "base", warm)
	addConcurrentPullImage(t, fixtures, "blocked", warm, cold)
	addConcurrentPullImage(t, fixtures, "other")

	layerRequested := make(chan struct{}, 1)
	releaseLayer := make(chan struct{})

	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/v2/test/image/")
		if path == "blobs/"+cold.Digest.String() {
			select {
			case layerRequested <- struct{}{}:
			default:
			}

			select {
			case <-releaseLayer:
				http.NotFound(w, r)
			case <-r.Context().Done():
			}

			return
		}

		if handler := fixtures[path]; handler != nil {
			handler(w, r)

			return
		}

		http.NotFound(w, r)
	}))
	defer registry.Close()

	store, err := Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	layerPath := filepath.Join(layersDirectory, warm.Digest.Encoded())
	if err := store.root.MkdirAll(filepath.Join(layerPath, diffDirectory), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := writeJSON(store.root, filepath.Join(layerPath, "meta.json"), &layerMetadata{
		DiffID: warm.Digest, Blob: warm.Digest, Type: warm.MediaType, Size: warm.Size,
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	repository := strings.TrimPrefix(registry.URL, "http://") + "/test/image:"
	options := &PullOptions{PlainHTTP: true}

	if _, err := store.Pull(ctx, repository+"base", options); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)

	go func() {
		_, err := store.Pull(ctx, repository+"blocked", options)
		done <- err
	}()

	select {
	case <-layerRequested:
	case err := <-done:
		t.Fatalf("warm layer was not reused before fetching the cold layer: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	if _, err := store.Pull(ctx, repository+"other", options); err != nil {
		t.Fatalf("a pull blocked on an unrelated read: %v", err)
	}

	if err := store.RemoveImage(ctx, repository+"base"); err != nil {
		t.Fatal(err)
	}

	if _, err := store.ImageStatus(ctx, repository+"base"); !errors.Is(err, ErrImageUnknown) {
		t.Fatalf("base image was not removed: %v", err)
	}

	if _, err := store.root.Stat(layerPath); err != nil {
		t.Fatalf("GC removed an active layer lease: %v", err)
	}

	close(releaseLayer)

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("pull published a missing layer")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	if _, err := store.root.Lstat(layerPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("GC retained the layer after its final lease was released: %v", err)
	}

	if _, err := store.ImageStatus(ctx, repository+"other"); err != nil {
		t.Fatalf("concurrent catalog publication was lost: %v", err)
	}
}

func addConcurrentPullImage(
	t *testing.T,
	fixtures map[string]http.HandlerFunc,
	tag string,
	layers ...oci.Descriptor,
) {
	t.Helper()

	diffIDs := make([]digest.Digest, 0, len(layers))
	for i := range layers {
		diffIDs = append(diffIDs, layers[i].Digest)
	}

	config, configData := fixtureDescriptor(t, oci.MediaTypeImageConfig, &oci.Image{
		RootFS: oci.RootFS{Type: "layers", DiffIDs: diffIDs},
	})
	manifest, manifestData := fixtureDescriptor(t, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Config:    config,
		Layers:    layers,
	})
	serveManifest := func(w http.ResponseWriter, r *http.Request) {
		serveFixture(t, w, r, &manifest, manifestData)
	}
	fixtures["manifests/"+tag] = serveManifest
	fixtures["manifests/"+manifest.Digest.String()] = serveManifest
	fixtures["blobs/"+config.Digest.String()] = func(w http.ResponseWriter, r *http.Request) {
		serveFixture(t, w, r, &config, configData)
	}
}

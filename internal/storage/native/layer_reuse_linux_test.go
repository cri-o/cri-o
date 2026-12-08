package native

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestPullRemembersVerifiedGzipForAnUncompressedChain(t *testing.T) {
	t.Parallel()

	if os.Geteuid() != 0 {
		t.Skip("layer extraction requires root")
	}

	const repository = "registry.example/test/layers"

	data := checkpointFixtureLayer(t)
	diffID := digest.FromBytes(data)

	var encoded bytes.Buffer

	gzipWriter := gzip.NewWriter(&encoded)
	if _, err := gzipWriter.Write(data); err != nil {
		t.Fatal(err)
	}

	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}

	layer := oci.Descriptor{
		MediaType: oci.MediaTypeImageLayerGzip,
		Digest:    digest.FromBytes(encoded.Bytes()),
		Size:      int64(encoded.Len()),
	}
	config, configData := fixtureDescriptor(t, oci.MediaTypeImageConfig, &oci.Image{
		RootFS: oci.RootFS{Type: "layers", DiffIDs: []digest.Digest{diffID}},
	})
	manifest, manifestData := fixtureDescriptor(t, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Config:    config,
		Layers:    []oci.Descriptor{layer},
	})

	var fetched atomic.Int64

	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/v2/test/layers/") {
		case "manifests/first", "manifests/second", "manifests/" + manifest.Digest.String():
			serveFixture(t, w, r, &manifest, manifestData)
		case "blobs/" + config.Digest.String():
			serveFixture(t, w, r, &config, configData)
		case "blobs/" + layer.Digest.String():
			fetched.Add(1)
			serveFixture(t, w, r, &layer, encoded.Bytes())
		default:
			http.NotFound(w, r)
		}
	}))
	defer registry.Close()

	path := t.TempDir()

	store, err := Open(path, "", true)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.Import(t.Context(), layoutWithLayer(t, data), repository); err != nil {
		t.Fatal(err)
	}

	remote := strings.TrimPrefix(registry.URL, "http://") + "/test/layers"
	options := &PullOptions{PlainHTTP: true}

	if _, err := store.PullFrom(
		t.Context(),
		repository+":first",
		remote+":first",
		options,
	); err != nil {
		t.Fatal(err)
	}

	if fetched.Load() != 1 {
		t.Fatal("pull reused the chain before verifying the gzip transport")
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = Open(path, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if _, err := store.PullFrom(
		t.Context(),
		repository+":second",
		remote+":second",
		options,
	); err != nil {
		t.Fatal(err)
	}

	if fetched.Load() != 1 {
		t.Fatal("pull downloaded the already verified gzip transport again")
	}

	image, err := store.ImageStatus(t.Context(), repository+":second")
	if err != nil || image.Descriptor.Digest != manifest.Digest {
		t.Fatalf("second pull did not publish its tag: %v, %v", image, err)
	}

	original := oci.Descriptor{
		MediaType: oci.MediaTypeImageLayer,
		Digest:    diffID,
		Size:      int64(len(data)),
	}
	if !store.reusePlainLayer(&original, diffID, "", diffID) {
		t.Fatal("remembering gzip discarded the original transport proof")
	}
}

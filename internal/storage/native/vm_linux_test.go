package native

import (
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestMetadataOnlyPullsStayInSandboxState(t *testing.T) {
	t.Parallel()

	state, run, images := t.TempDir(), t.TempDir(), t.TempDir()
	store := openFixtureRuntime(t, state, run, images)

	const infra = "registry.example/test/infra"

	if _, err := store.Import(t.Context(), scratchLayout(t), infra); err != nil {
		t.Fatal(err)
	}

	sandboxImage, err := store.ImageStatus(t.Context(), infra+":test")
	if err != nil {
		t.Fatal(err)
	}

	one := digest.FromString("sandbox-one").Encoded()
	two := digest.FromString("sandbox-two").Encoded()

	for _, sandboxID := range []string{one, two} {
		if _, err := store.CreateContainerFromImage(
			t.Context(),
			sandboxID,
			sandboxImage,
			[]string{sandboxID},
			nil,
		); err != nil {
			t.Fatal(err)
		}
	}

	layer := oci.Descriptor{
		MediaType: oci.MediaTypeImageLayer,
		Digest:    digest.FromString("guest file"),
		Size:      10,
	}
	config, configData := fixtureDescriptor(t, oci.MediaTypeImageConfig, &oci.Image{
		RootFS: oci.RootFS{Type: "layers", DiffIDs: []digest.Digest{layer.Digest}},
	})
	manifest, manifestData := fixtureDescriptor(t, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Config:    config,
		Layers:    []oci.Descriptor{layer},
	})
	manifest.Platform = &oci.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH}
	index, indexData := fixtureDescriptor(t, oci.MediaTypeImageIndex, &oci.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []oci.Descriptor{manifest},
	})

	var layerRequested atomic.Bool

	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/test/guest/manifests/test", "/v2/test/guest/manifests/" + index.Digest.String():
			serveFixture(t, w, r, &index, indexData)
		case "/v2/test/guest/manifests/" + manifest.Digest.String():
			serveFixture(t, w, r, &manifest, manifestData)
		case "/v2/test/guest/manifests/direct":
			serveFixture(t, w, r, &manifest, manifestData)
		case "/v2/test/guest/blobs/" + config.Digest.String():
			serveFixture(t, w, r, &config, configData)
		case "/v2/test/guest/blobs/" + layer.Digest.String():
			layerRequested.Store(true)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer registry.Close()

	repository := strings.TrimPrefix(registry.URL, "http://") + "/test/guest"
	ref := repository + ":test"

	for _, sandboxID := range []string{one, two} {
		digestRef, err := store.Pull(t.Context(), ref, &PullOptions{
			PlainHTTP: true, MetadataOnly: true, SandboxID: sandboxID,
		})
		if err != nil {
			t.Fatal(err)
		}

		if digestRef != repository+"@"+index.Digest.String() {
			t.Fatalf("pulled VM reference = %s", digestRef)
		}
	}

	direct := repository + ":direct"
	if _, err := store.Pull(t.Context(), direct, &PullOptions{
		PlainHTTP: true, MetadataOnly: true, SandboxID: one,
	}); err != nil {
		t.Fatal(err)
	}

	if layerRequested.Load() {
		t.Fatal("VM pull attempted to download an image layer")
	}

	if _, err := store.ImageStatus(t.Context(), ref); !errors.Is(err, ErrImageUnknown) {
		t.Fatalf("VM registration leaked to global image status: %v", err)
	}

	vm, err := store.ImageStatusForSandbox(t.Context(), one, ref)
	if err != nil {
		t.Fatal(err)
	}

	if !vm.MetadataOnly() || vm.ID() != manifest.Digest || vm.Descriptor.Digest != index.Digest {
		t.Fatalf("unexpected scoped manifest, ID %s, descriptor %s", vm.ID(), vm.Descriptor.Digest)
	}

	if err := store.Check(t.Context()); err != nil {
		t.Fatal(err)
	}

	configPath := filepath.Join("store", blobPath(config.Digest))
	if err := store.root.Remove(configPath); err != nil {
		t.Fatal(err)
	}

	if err := store.Check(t.Context()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("check missed a missing sandbox image config: %v", err)
	}

	if err := store.root.WriteFile(configPath, configData, 0o600); err != nil {
		t.Fatal(err)
	}

	child := digest.FromString("guest container").Encoded()
	if _, err := store.CreateContainerFromImage(
		t.Context(),
		child,
		vm,
		[]string{"guest"},
		nil,
	); err != nil {
		t.Fatal(err)
	}

	if err := store.RemoveSandboxImage(t.Context(), one, ref); !errors.Is(err, ErrImageInUse) {
		t.Fatalf("expected same-sandbox image lease, got %v", err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openFixtureRuntime(t, state, run, images)
	defer store.Close()

	if err := store.DeleteContainer(child); err != nil {
		t.Fatal(err)
	}

	if err := store.RemoveSandboxImage(t.Context(), one, vm.ID().String()); err != nil {
		t.Fatal(err)
	}

	for _, alias := range []string{ref, direct, vm.ID().String()} {
		if _, err := store.ImageStatusForSandbox(
			t.Context(),
			one,
			alias,
		); !errors.Is(
			err,
			ErrImageUnknown,
		) {
			t.Fatalf("removed sandbox image alias %q still exists: %v", alias, err)
		}
	}

	list, err := store.ListSandboxImages(t.Context(), two)
	if err != nil {
		t.Fatal(err)
	}

	if len(list) != 1 || list[0].ID() != manifest.Digest {
		t.Fatal("first sandbox removal removed the second sandbox image")
	}

	if err := store.DeleteContainer(two); err != nil {
		t.Fatal(err)
	}

	if _, err := store.loadImage(&index); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("want metadata for an unreferenced VM image reclaimed, got %v", err)
	}
}

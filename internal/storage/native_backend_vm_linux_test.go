package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"go.podman.io/image/v5/types"

	"github.com/cri-o/cri-o/internal/storage/native"
	"github.com/cri-o/cri-o/pkg/config"
)

type defaultNativeVMSandbox string

func (s defaultNativeVMSandbox) ID() string           { return string(s) }
func (defaultNativeVMSandbox) RuntimeHandler() string { return "" }

func TestNativeVMImagePullUsesScopedPersistentMetadata(t *testing.T) {
	t.Parallel()

	const repository = "local.example/test/pause"

	state, run, images := t.TempDir(), t.TempDir(), t.TempDir()
	store := openNativeVMStore(t, state, run, images)

	importNativeImageForUse(t, store, repository, "0", "pause")

	pause, err := store.ImageStatus(t.Context(), repository+":test")
	if err != nil {
		t.Fatal(err)
	}

	podIDs := []string{
		digest.FromString("sandbox-one").Encoded(),
		digest.FromString("sandbox-two").Encoded(),
	}
	for _, podID := range podIDs {
		metadata, err := json.Marshal(&RuntimeContainerMetadata{Pod: true, PodID: podID})
		if err != nil {
			t.Fatal(err)
		}

		if _, err := store.CreateContainerFromImage(
			t.Context(),
			podID,
			pause,
			[]string{podID},
			metadata,
		); err != nil {
			t.Fatal(err)
		}
	}

	registry, index, manifest, layerRequests := nativeVMRegistry(t)
	defer registry.Close()

	hostname := strings.TrimPrefix(registry.URL, "http://")
	logical := mustNativeReference(t, hostname+"/test/image:test")
	name := logical.StringForOutOfProcessConsumptionOnly()

	configDir := t.TempDir()
	registryConfig := filepath.Join(configDir, "registries.conf")
	policyPath := filepath.Join(configDir, "policy.json")
	registryData := fmt.Appendf(nil, "[[registry]]\nlocation = %q\ninsecure = true\n", hostname)

	if err := os.WriteFile(registryConfig, registryData, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(
		policyPath,
		[]byte(`{"default":[{"type":"insecureAcceptAnything"}]}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	sys := &types.SystemContext{
		SignaturePolicyPath:         policyPath,
		SystemRegistriesConfPath:    registryConfig,
		SystemRegistriesConfDirPath: filepath.Join(configDir, "drop-ins"),
	}
	backend := &nativeImages{ctx: t.Context(), store: store, policyPath: policyPath}
	manager := &ImageServiceManager{
		imageService: backend,
		serverConfig: &config.Config{
			RootConfig: config.RootConfig{ImageBackend: config.ImageBackendNative},
			RuntimeConfig: config.RuntimeConfig{
				DefaultRuntime: "vm",
				Runtimes:       config.Runtimes{"vm": {RuntimePullImage: true}},
			},
		},
	}

	for _, podID := range podIDs {
		view, err := manager.GetImageService(defaultNativeVMSandbox(podID))
		if err != nil {
			t.Fatal(err)
		}

		ref, err := view.PullImage(t.Context(), logical, &ImageCopyOptions{SourceCtx: sys})
		if err != nil {
			t.Fatal(err)
		}

		if want := hostname + "/test/image@" + index.Digest.String(); ref.StringForOutOfProcessConsumptionOnly() != want {
			t.Fatalf("VM image reference %q, want %q", ref, want)
		}

		status, err := view.ImageStatusByName(sys, ref)
		if err != nil {
			t.Fatal(err)
		}

		wantSource := hostname + "/test/image@" + manifest.Digest.String()
		if status.SomeNameOfThisImage == nil ||
			status.SomeNameOfThisImage.StringForOutOfProcessConsumptionOnly() != wantSource {
			t.Fatalf(
				"guest image source %v does not identify %s",
				status.SomeNameOfThisImage,
				wantSource,
			)
		}
	}

	if _, err := store.ImageStatus(t.Context(), name); !errors.Is(err, native.ErrImageUnknown) {
		t.Fatalf("metadata-only alias leaked into the host image index: %v", err)
	}

	hostManifest, _ := importNativeImageForUse(
		t,
		store,
		hostname+"/test/image",
		"123",
		"host image",
	)

	host, err := backend.ImageStatusByName(sys, logical)
	if err != nil {
		t.Fatal(err)
	}

	if host.Digest != hostManifest.Digest || host.Digest == index.Digest {
		t.Fatal("host pull view did not retain its own tag")
	}

	containerID := digest.FromString("native-vm-container").Encoded()
	rootfs := &nativeRootfs{images: backend, store: store}

	vmID := newExactStorageImageID(manifest.Digest.Encoded())

	info, err := rootfs.CreateNativeContainer(t.Context(), sys, &NativeContainerSpec{
		PodID:        podIDs[1],
		PodName:      "vm",
		Name:         "vm-container",
		ID:           containerID,
		ImageRef:     name,
		PolicyRef:    name,
		ImageID:      vmID,
		Manifest:     index.Digest,
		MetadataOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	if info.Config == nil || info.Config.Config.User != "456" {
		t.Fatal("runtime-managed container did not acquire the guest image config")
	}

	if err := store.DeleteContainer(podIDs[0]); err != nil {
		t.Fatal(err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	restarted := openNativeVMStore(t, state, run, images)
	t.Cleanup(func() {
		if err := restarted.Close(); err != nil {
			t.Error(err)
		}
	})

	backend = &nativeImages{ctx: t.Context(), store: restarted, policyPath: policyPath}

	vm, err := ImageServerForRuntimePull(backend, podIDs[1]).ImageStatusByID(sys, vmID)
	if err != nil {
		t.Fatal(err)
	}

	if vm.Digest != index.Digest || vm.ID != vmID || layerRequests.Load() != 0 {
		t.Fatal("sandbox restart lost metadata or the daemon fetched VM image layers")
	}
}

func openNativeVMStore(t *testing.T, state, run, images string) *native.Store {
	t.Helper()

	store, err := native.OpenRuntime(state, run, images)
	if err != nil {
		t.Fatal(err)
	}

	return store
}

func nativeVMRegistry(
	t *testing.T,
) (server *httptest.Server, index, manifest oci.Descriptor, requests *atomic.Int32) {
	t.Helper()

	layer := oci.Descriptor{
		Digest:    digest.FromString("VM runtime owns these bytes"),
		MediaType: oci.MediaTypeImageLayerGzip,
		Size:      26,
	}
	imageConfig, configData := nativeRegistryFixture(t, oci.MediaTypeImageConfig, &oci.Image{
		RootFS: oci.RootFS{
			Type:    "layers",
			DiffIDs: []digest.Digest{digest.FromString("invalid fixture tar")},
		},
		Config: oci.ImageConfig{User: "456"},
	})
	manifest, manifestData := nativeRegistryFixture(t, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Config:    imageConfig,
		Layers:    []oci.Descriptor{layer},
	})

	manifest.Platform = &oci.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH}
	index, indexData := nativeRegistryFixture(t, oci.MediaTypeImageIndex, &oci.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []oci.Descriptor{manifest},
	})

	requests = new(atomic.Int32)
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/test/image/manifests/test",
			"/v2/test/image/manifests/" + index.Digest.String():
			serveNativeRegistryFixture(t, w, r, &index, indexData)
		case "/v2/test/image/manifests/" + manifest.Digest.String():
			serveNativeRegistryFixture(t, w, r, &manifest, manifestData)
		case "/v2/test/image/blobs/" + imageConfig.Digest.String():
			serveNativeRegistryFixture(t, w, r, &imageConfig, configData)
		case "/v2/test/image/blobs/" + layer.Digest.String():
			requests.Add(1)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))

	return server, index, manifest, requests
}

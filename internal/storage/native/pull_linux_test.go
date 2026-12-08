package native

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote/auth"
)

func TestPullResumesAuthenticatedDownload(t *testing.T) {
	t.Parallel()

	image, configData := fixtureDescriptor(t, oci.MediaTypeImageConfig, &oci.Image{
		RootFS: oci.RootFS{Type: "layers"},
		Config: oci.ImageConfig{Labels: map[string]string{"fixture": strings.Repeat("x", 4096)}},
	})
	manifest, manifestData := fixtureDescriptor(t, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Config:    image,
	})
	manifest.Platform = &oci.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH}
	index, indexData := fixtureDescriptor(t, oci.MediaTypeImageIndex, &oci.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []oci.Descriptor{manifest},
	})

	cut := len(configData) / 2
	wantRange := fmt.Sprintf("bytes=%d-%d", cut, len(configData)-1)

	var resumed atomic.Bool

	var resolutions, metadataReads, signatureLookups atomic.Int64

	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		username, password, ok := r.BasicAuth()
		if !ok || username != "fixture" || password != "test-secret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="fixture"`)
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		switch r.URL.Path {
		case "/v2/test/image/manifests/latest", "/v2/test/image/manifests/" + index.Digest.String():
			if r.Method == http.MethodHead {
				resolutions.Add(1)
			} else {
				metadataReads.Add(1)
			}

			serveFixture(t, w, r, &index, indexData)
		case "/v2/test/image/manifests/" + manifest.Digest.String():
			metadataReads.Add(1)
			serveFixture(t, w, r, &manifest, manifestData)
		case "/v2/test/image/blobs/" + image.Digest.String():
			metadataReads.Add(1)
			w.Header().Set("Accept-Ranges", "bytes")

			if r.Header.Get("Range") == wantRange {
				resumed.Store(true)
				w.Header().
					Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", cut, len(configData)-1, len(configData)))
				w.WriteHeader(http.StatusPartialContent)

				if _, err := w.Write(configData[cut:]); err != nil {
					t.Error(err)
				}

				return
			}

			// A short HTTP response simulates a dropped connection after
			// the advertised number of bytes becomes known.
			w.Header().Set("Content-Length", strconv.Itoa(len(configData)))

			if _, err := w.Write(configData[:cut]); err != nil {
				t.Error(err)
			}
		default:
			if strings.HasSuffix(r.URL.Path, ".sig") {
				signatureLookups.Add(1)
			}

			http.NotFound(w, r)
		}
	}))
	defer registry.Close()

	store, err := Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})

	repository := strings.TrimPrefix(registry.URL, "http://") + "/test/image"

	logical := "source.example.test/ns/image"
	options := &PullOptions{
		Credentials: auth.Credential{Username: "fixture", Password: "test-secret"},
		PlainHTTP:   true,
	}

	imageRef, err := store.PullFrom(
		t.Context(),
		logical+":latest",
		repository+":latest",
		options,
	)
	if err != nil {
		t.Fatal(err)
	}

	if want := logical + "@" + index.Digest.String(); imageRef != want {
		t.Fatalf("pull returned %q, want %q", imageRef, want)
	}

	if !resumed.Load() {
		t.Fatal("pull did not resume the interrupted download")
	}

	if err := store.Check(t.Context()); err != nil {
		t.Fatal(err)
	}

	local, err := readIndex(store.root, indexPath)
	if err != nil {
		t.Fatal(err)
	}

	if len(local.Manifests) != 2 {
		t.Fatalf("expected the tag and digest aliases, got %v", local.Manifests)
	}

	for _, alias := range local.Manifests {
		if !strings.HasPrefix(alias.Annotations[oci.AnnotationRefName], logical) {
			t.Errorf("published a physical source alias %v", alias.Annotations)
		}
	}

	unrelated := digest.FromString("masked fixture outside this pull")
	setImageMask(local, unrelated)

	if err := writeJSON(store.root, indexPath, local); err != nil {
		t.Fatal(err)
	}

	before, err := store.root.Stat(indexPath)
	if err != nil {
		t.Fatal(err)
	}

	resolves, reads, lookups := resolutions.Load(), metadataReads.Load(), signatureLookups.Load()

	stamp := time.Unix(1, 0)
	if err := os.Chtimes(filepath.Join(store.root.Name(), "staging"), stamp, stamp); err != nil {
		t.Fatal(err)
	}

	if _, err := store.PullFrom(
		t.Context(),
		logical+":latest",
		repository+":latest",
		options,
	); err != nil {
		t.Fatal(err)
	}

	after, err := store.root.Stat(indexPath)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("unchanged warm pull rewrote the catalog: %v", err)
	}

	if resolutions.Load() != resolves+1 || signatureLookups.Load() != lookups+1 ||
		metadataReads.Load() != reads {
		t.Fatal(
			"warm pull should resolve the tag and check signatures while reusing local metadata",
		)
	}

	staging, err := store.root.Stat("staging")
	if err != nil || !staging.ModTime().Equal(stamp) {
		t.Fatalf("unchanged warm pull touched staging: %v", err)
	}

	setImageMask(local, image.Digest)

	if err := writeJSON(store.root, indexPath, local); err != nil {
		t.Fatal(err)
	}

	if _, err := store.PullFrom(
		t.Context(),
		logical+":latest",
		repository+":latest",
		options,
	); err != nil {
		t.Fatal(err)
	}

	local, err = readIndex(store.root, indexPath)
	if err != nil {
		t.Fatal(err)
	}

	if imageMasked(local, image.Digest) || !imageMasked(local, unrelated) {
		t.Fatalf("pull updated the wrong removal masks: %v", local.Annotations)
	}

	configPath := filepath.Join("store", blobPath(image.Digest))
	if err := store.root.WriteFile(
		configPath,
		[]byte("damaged local manifest config"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	if _, err := store.PullFrom(
		t.Context(),
		logical+":latest",
		repository+":latest",
		options,
	); err != nil {
		t.Fatal(err)
	}

	if err := store.Check(t.Context()); err != nil {
		t.Fatalf("warm pull did not repair corrupted local metadata: %v", err)
	}
}

func TestPullDoesNotForwardRegistryCredentialsOnRedirect(t *testing.T) {
	t.Parallel()

	var received atomic.Bool

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("redirect forwarded registry credentials to another origin")
		}

		received.Store(true)
		w.Header().Set("WWW-Authenticate", `Basic realm="redirect"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer target.Close()

	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		username, password, ok := r.BasicAuth()
		if !ok || username != "fixture" || password != "test-secret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="fixture"`)
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer registry.Close()

	store, err := Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})

	repository := strings.TrimPrefix(registry.URL, "http://") + "/test/image"

	if _, err := store.Pull(t.Context(), repository+":latest", &PullOptions{
		Credentials: auth.Credential{Username: "fixture", Password: "test-secret"},
		PlainHTTP:   true,
	}); err == nil {
		t.Fatal("pull succeeded despite an unauthorized redirect")
	}

	if !received.Load() {
		t.Fatal("registry redirect was never attempted")
	}
}

func TestPullRejectsDifferentDigestAfterMirrorRewrite(t *testing.T) {
	t.Parallel()

	requested := "source.test/team/image@" + digest.FromString("requested").String()
	endpoint := "mirror.test/image@" + digest.FromString("changed").String()
	store := &Store{}

	if _, err := store.PullFrom(t.Context(), requested, endpoint, nil); err == nil ||
		!strings.Contains(err.Error(), "does not preserve requested digest") {
		t.Fatalf("expected mirror rewrite to reject changing the digest, got %v", err)
	}
}

func fixtureDescriptor(
	t *testing.T,
	mediaType string,
	value any,
) (desc oci.Descriptor, encoded []byte) {
	t.Helper()

	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}

	return oci.Descriptor{
		MediaType: mediaType,
		Digest:    digest.FromBytes(data),
		Size:      int64(len(data)),
	}, data
}

func serveFixture(
	t *testing.T,
	w http.ResponseWriter,
	r *http.Request,
	desc *oci.Descriptor,
	data []byte,
) {
	t.Helper()

	w.Header().Set("Content-Type", desc.MediaType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Docker-Content-Digest", desc.Digest.String())

	if r.Method != http.MethodHead {
		if _, err := w.Write(data); err != nil {
			t.Error(err)
		}
	}
}

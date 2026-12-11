//go:build test

// Package datastoretest provides a fake registry for tests which pull image
// manifests and configs through the datastore.
package datastoretest

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
)

// servedManifest is a manifest served by Registry.
type servedManifest struct {
	mediaType string
	body      []byte
}

// Registry serves image manifests and a config blob, which is all a
// runtime pull fetches. The single image manifest is served for the "latest"
// tag and by digest, and an OCI index referencing it as the linux/amd64
// instance is served for the "multi" tag. The "invalid-index",
// "invalid-manifest" and "other-platform" tags serve an index and a manifest
// which do not parse and an index without a linux/amd64 instance, and the
// "invalid-config" tag a manifest whose config does not parse.
type Registry struct {
	Server        *httptest.Server
	Manifest      []byte
	Index         []byte
	Config        []byte
	ConfigDigest  digest.Digest
	ConfigFetches atomic.Int32
	manifests     map[string]servedManifest

	// TamperConfig makes the registry serve a config blob of the expected
	// size which does not match the digest in the manifest.
	TamperConfig atomic.Bool
}

// MismatchedDigest is a digest for which Registry serves a manifest that
// does not match it.
var MismatchedDigest = digest.FromString("mismatched")

// NewRegistry starts a TLS registry serving an image of repo. The caller has
// to close its Server.
func NewRegistry(repo string) *Registry {
	r := &Registry{}

	var err error

	r.Config, err = json.Marshal(v1.Image{
		Platform: v1.Platform{Architecture: "amd64", OS: "linux"},
		RootFS:   v1.RootFS{Type: "layers", DiffIDs: []digest.Digest{digest.FromString("layer")}},
	})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	r.ConfigDigest = digest.FromBytes(r.Config)

	r.Manifest, err = json.Marshal(v1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: v1.MediaTypeImageManifest,
		Config: v1.Descriptor{
			MediaType: v1.MediaTypeImageConfig,
			Digest:    r.ConfigDigest,
			Size:      int64(len(r.Config)),
		},
		Layers: []v1.Descriptor{{
			MediaType: v1.MediaTypeImageLayerGzip,
			Digest:    digest.FromString("layer"),
			Size:      5,
		}},
	})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	r.Index, err = json.Marshal(v1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: v1.MediaTypeImageIndex,
		Manifests: []v1.Descriptor{
			{
				MediaType: v1.MediaTypeImageManifest,
				Digest:    digest.FromString("other platform"),
				Size:      5,
				Platform:  &v1.Platform{Architecture: "s390x", OS: "linux"},
			},
			{
				MediaType: v1.MediaTypeImageManifest,
				Digest:    digest.FromBytes(r.Manifest),
				Size:      int64(len(r.Manifest)),
				Platform:  &v1.Platform{Architecture: "amd64", OS: "linux"},
			},
		},
	})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	image := servedManifest{mediaType: v1.MediaTypeImageManifest, body: r.Manifest}
	r.manifests = map[string]servedManifest{
		"latest":                              image,
		digest.FromBytes(r.Manifest).String(): image,
		MismatchedDigest.String():             image,
		"multi":                               {mediaType: v1.MediaTypeImageIndex, body: r.Index},
		"invalid-index": {
			mediaType: v1.MediaTypeImageIndex,
			body:      []byte("{"),
		},
		"invalid-manifest": {
			mediaType: v1.MediaTypeImageManifest,
			body:      []byte(`{"schemaVersion":2,"config":"invalid"}`),
		},
	}

	otherPlatform, err := json.Marshal(v1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: v1.MediaTypeImageIndex,
		Manifests: []v1.Descriptor{{
			MediaType: v1.MediaTypeImageManifest,
			Digest:    digest.FromString("other platform"),
			Size:      5,
			Platform:  &v1.Platform{Architecture: "s390x", OS: "linux"},
		}},
	})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	r.manifests["other-platform"] = servedManifest{
		mediaType: v1.MediaTypeImageIndex,
		body:      otherPlatform,
	}

	// A config blob which matches its digest but does not parse.
	invalidConfig := []byte("{")
	invalidConfigDigest := digest.FromBytes(invalidConfig)

	invalidConfigManifest, err := json.Marshal(v1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: v1.MediaTypeImageManifest,
		Config: v1.Descriptor{
			MediaType: v1.MediaTypeImageConfig,
			Digest:    invalidConfigDigest,
			Size:      int64(len(invalidConfig)),
		},
	})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	r.manifests["invalid-config"] = servedManifest{
		mediaType: v1.MediaTypeImageManifest, body: invalidConfigManifest,
	}

	manifestsPrefix := "/v2/" + repo + "/manifests/"

	r.Server = httptest.NewTLSServer(
		http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			switch {
			case req.URL.Path == "/v2/":
				w.WriteHeader(http.StatusOK)
			case strings.HasPrefix(req.URL.Path, manifestsPrefix):
				m, ok := r.manifests[strings.TrimPrefix(req.URL.Path, manifestsPrefix)]
				if !ok {
					w.WriteHeader(http.StatusNotFound)

					return
				}

				w.Header().Set("Content-Type", m.mediaType)
				writeResponse(w, m.body)
			case req.URL.Path == "/v2/"+repo+"/blobs/"+r.ConfigDigest.String():
				r.ConfigFetches.Add(1)

				config := r.Config
				if r.TamperConfig.Load() {
					config = bytes.Replace(config, []byte("amd64"), []byte("arm64"), 1)
				}

				writeResponse(w, config)
			case req.URL.Path == "/v2/"+repo+"/blobs/"+invalidConfigDigest.String():
				writeResponse(w, invalidConfig)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}),
	)

	return r
}

func writeResponse(w http.ResponseWriter, body []byte) {
	if _, err := w.Write(body); err != nil {
		ginkgo.GinkgoWriter.Printf("Unable to write response: %v\n", err)
	}
}

// WritePolicy writes a signature policy with a single default requirement
// of the given type to path and returns the path.
func WritePolicy(path, requirementType string) string {
	gomega.Expect(os.WriteFile(
		path,
		[]byte(`{"default":[{"type":"`+requirementType+`"}]}`),
		0o644,
	)).To(gomega.Succeed())

	return path
}

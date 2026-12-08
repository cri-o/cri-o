package storage

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	specs "github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"go.podman.io/image/v5/types"
	crierrors "k8s.io/cri-api/pkg/errors"

	"github.com/cri-o/cri-o/internal/storage/native"
)

func TestNativeSecurityProfileTracksAliasesAndEnforcesNamespacePolicy(t *testing.T) {
	t.Parallel()

	const mediaType = "application/vnd.cncf.seccomp-profile.config.v1+json"

	config, configData := nativeRegistryFixture(t, mediaType, map[string]string{})
	layer, layerData := nativeRegistryFixture(t, "application/json",
		map[string]string{"defaultAction": "SCMP_ACT_ERRNO"},
	)
	layer.Annotations = map[string]string{oci.AnnotationTitle: "profile.json"}
	manifest, manifestData := nativeRegistryFixture(t, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned:    specs.Versioned{SchemaVersion: 2},
		ArtifactType: mediaType,
		Config:       config,
		Layers:       []oci.Descriptor{layer},
	})

	var requests atomic.Int64

	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)

		if !checkNativeTestCredentials(t, w, r, "profile") {
			return
		}

		switch r.URL.Path {
		case "/v2/test/profile/manifests/release",
			"/v2/test/profile/manifests/" + manifest.Digest.String():
			serveNativeRegistryFixture(t, w, r, &manifest, manifestData)
		case "/v2/test/profile/blobs/" + config.Digest.String():
			serveNativeRegistryFixture(t, w, r, &config, configData)
		case "/v2/test/profile/blobs/" + layer.Digest.String():
			serveNativeRegistryFixture(t, w, r, &layer, layerData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer registry.Close()

	dir := t.TempDir()
	policy, rejecting := filepath.Join(dir, "allow.json"), filepath.Join(dir, "reject.json")
	registries := filepath.Join(dir, "registries.conf")
	host := strings.TrimPrefix(registry.URL, "http://")

	for path, content := range map[string]string{
		policy:     `{"default":[{"type":"insecureAcceptAnything"}]}`,
		rejecting:  `{"default":[{"type":"reject"}]}`,
		registries: fmt.Sprintf("[[registry]]\nlocation = %q\ninsecure = true\n", host),
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	store, err := native.Open(filepath.Join(dir, "store"), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	service := &nativeImages{ctx: t.Context(), store: store, policyPath: policy}
	ctx := t.Context()
	sys := &types.SystemContext{
		SystemRegistriesConfPath:    registries,
		SystemRegistriesConfDirPath: filepath.Join(dir, "registries.conf.d"),
		DockerAuthConfig: &types.DockerAuthConfig{
			Username: "profile",
			Password: "profile",
		},
	}

	const maxSize, maxManifestSize = 4096, 64 << 10

	ref := host + "/test/profile@" + manifest.Digest.String()
	requested := host + "/test/profile:release@" + manifest.Digest.String()

	data, err := service.PullNativeSecurityProfile(
		ctx,
		ref,
		requested,
		mediaType,
		maxSize,
		maxManifestSize,
		sys,
	)
	if err != nil || !bytes.Equal(data, layerData) {
		t.Fatalf("profile pull returned %q, %v", data, err)
	}

	online := requests.Load()

	data, cached, err := service.CachedNativeSecurityProfile(
		ctx,
		ref,
		ref,
		mediaType,
		maxSize,
		maxManifestSize,
		nil,
	)
	if err != nil || !cached || !bytes.Equal(data, layerData) || requests.Load() != online {
		t.Fatalf("profile cache lookup returned %q, cached %t, %v", data, cached, err)
	}

	profiles, err := service.ListNativeSecurityProfiles(ctx)
	if err != nil || len(profiles) != 1 ||
		!slices.Equal(profiles[0].GetRefs(), []string{requested, ref}) {
		t.Fatalf(
			"listed profiles did not preserve both requested references: %v, %v",
			profiles,
			err,
		)
	}

	if _, _, err := service.ReadNativeSecurityProfile(ctx, ref, mediaType, maxSize, maxManifestSize,
		&types.SystemContext{SignaturePolicyPath: rejecting},
	); !errors.Is(err, crierrors.ErrSignatureValidationFailed) {
		t.Fatalf("rejecting namespace policy allowed using a cached profile: %v", err)
	}

	tag := host + "/test/profile:release"

	data, err = service.PullNativeSeccompAnnotation(ctx, tag, maxSize, maxManifestSize, sys)
	if err != nil || !bytes.Equal(data, layerData) {
		t.Fatalf("tagged seccomp annotation returned %q, %v", data, err)
	}

	if err := service.RemoveNativeSecurityProfile(ctx, manifest.Digest); err != nil {
		t.Fatal(err)
	}

	if _, found, err := service.ReadNativeSecurityProfile(
		ctx,
		ref,
		mediaType,
		maxSize,
		maxManifestSize,
		nil,
	); found ||
		err != nil {
		t.Fatalf("removed profile returned found %t, %v", found, err)
	}

	if _, err := store.ArtifactStatus(ctx, tag, native.ArtifactGeneral); err != nil {
		t.Fatalf("profile removal deleted the artifact used by the annotation: %v", err)
	}
}

package native

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestAdditionalArtifactListsAllAliasesAndVerifiesMountedBlob(t *testing.T) {
	t.Parallel()

	const repository = "logical.example.test/team/artifact"

	config, configData := fixtureDescriptor(t, oci.MediaTypeEmptyJSON, map[string]string{})
	layer, layerData := fixtureDescriptor(
		t,
		"application/json",
		map[string]string{"fixture": "value"},
	)
	layer.Annotations = map[string]string{oci.AnnotationTitle: "asset"}

	manifest, manifestData := fixtureDescriptor(t, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned:    specs.Versioned{SchemaVersion: 2},
		ArtifactType: "application/vnd.cri-o.artifact.fixture",
		Config:       config,
		Layers:       []oci.Descriptor{layer},
	})
	blobs := map[digest.Digest][]byte{
		manifest.Digest: manifestData,
		config.Digest:   configData,
		layer.Digest:    layerData,
	}

	aliases := []string{repository + ":first", repository + ":second"}
	roots := make([]string, 0, len(aliases))

	for _, alias := range aliases {
		root := t.TempDir()
		layout := filepath.Join(root, "artifacts")

		if err := os.Mkdir(layout, 0o700); err != nil {
			t.Fatal(err)
		}

		manifest.Annotations = map[string]string{oci.AnnotationRefName: alias}
		writeLayoutFixture(t, layout, []oci.Descriptor{manifest}, blobs)

		roots = append(roots, root)
	}

	store := openFixtureRuntime(t, t.TempDir(), t.TempDir(), "")
	defer store.Close()

	if err := store.ConfigureArtifactStores(roots); err != nil {
		t.Fatal(err)
	}

	assets, err := store.ListArtifacts(t.Context(), ArtifactGeneral)
	if err != nil || len(assets) != 1 || !slices.Equal(assets[0].References, aliases) {
		t.Fatalf("artifact listing failed to join aliases across stores: %v, %v", assets, err)
	}

	asset, err := store.ArtifactStatus(t.Context(), aliases[0], ArtifactGeneral)
	if err != nil {
		t.Fatal(err)
	}

	const base = "registry.example/test/artifact-volume"
	if _, err := store.Import(t.Context(), scratchLayout(t), base); err != nil {
		t.Fatal(err)
	}

	image, err := store.ImageStatus(t.Context(), base+":test")
	if err != nil {
		t.Fatal(err)
	}

	id := digest.FromString(t.Name()).Encoded()
	if _, err := store.CreateContainerFromImage(t.Context(), id, image, nil, nil); err != nil {
		t.Fatal(err)
	}

	raw := filepath.Join(asset.origin, blobPath(layer.Digest))
	if err := os.Chmod(raw, 0o600); err != nil {
		t.Fatal(err)
	}

	mounts, err := store.ArtifactMountPaths(t.Context(), id, asset)
	if err != nil || len(mounts) != 1 {
		t.Fatalf("unexpected mounts for intact artifact: %v, %v", mounts, err)
	}

	mounted := mounts[0].SourcePath

	info, err := os.Stat(mounted)
	if err != nil || info.Mode().Perm() != 0o444 || mounted == raw {
		t.Fatalf(
			"external artifact did not get a separate readable mount source: %s (%v)",
			mounted,
			err,
		)
	}

	info, err = os.Stat(raw)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("external source permissions changed: %v, %v", info, err)
	}

	if err := os.WriteFile(
		raw,
		bytes.Repeat([]byte{'x'}, len(layerData)),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	if _, err := store.ArtifactMountPaths(
		t.Context(),
		id,
		asset,
	); !errors.Is(
		err,
		ErrInvalidArtifact,
	) {
		t.Fatalf("corrupted external artifact was accepted: %v", err)
	}
}

func TestArtifactStoreSeparatesOwnersAndReusesVerifiedProfile(t *testing.T) {
	t.Parallel()

	const repository = "logical.example.test/team/artifact"

	config, configData := fixtureDescriptor(t, oci.MediaTypeEmptyJSON, map[string]any{})
	layer, layerData := fixtureDescriptor(
		t,
		"application/json",
		map[string]string{"defaultAction": "SCMP_ACT_ERRNO"},
	)
	layer.Annotations = map[string]string{artifactModelFilePath: "model/profile.json"}

	const profileMediaType = "application/vnd.cncf.seccomp-profile.config.v1+json"

	manifest, manifestData := fixtureDescriptor(t, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned:    specs.Versioned{SchemaVersion: 2},
		ArtifactType: profileMediaType,
		Config:       config,
		Layers:       []oci.Descriptor{layer},
	})

	var requests, blobGETs atomic.Int64

	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)

		switch strings.TrimPrefix(r.URL.Path, "/v2/rewrite/artifact/") {
		case "manifests/latest", "manifests/" + manifest.Digest.String():
			serveFixture(t, w, r, &manifest, manifestData)
		case "blobs/" + config.Digest.String():
			if r.Method == http.MethodGet {
				blobGETs.Add(1)
			}

			serveFixture(t, w, r, &config, configData)
		case "blobs/" + layer.Digest.String():
			if r.Method == http.MethodGet {
				blobGETs.Add(1)
			}

			serveFixture(t, w, r, &layer, layerData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer registry.Close()

	store, err := Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	endpoint := strings.TrimPrefix(registry.URL, "http://") + "/rewrite/artifact"
	pull := &PullOptions{PlainHTTP: true}

	var workerBlobs [][]digest.Digest

	pull.Transfer = func(ctx context.Context, path string, work *PullWork) error {
		ids := make([]digest.Digest, 0, len(work.Blobs))
		for _, desc := range work.Blobs {
			ids = append(ids, desc.Digest)
		}

		workerBlobs = append(workerBlobs, ids)

		// During the repair pull, unlink the reused primary config as GC
		// could after staged verification. The stage must still publish it.
		if len(workerBlobs) == 2 {
			configPath := filepath.Join("store", blobPath(config.Digest))
			if err := store.root.Remove(configPath); err != nil {
				return err
			}
		}

		return TransferPullWork(ctx, path, endpoint+":latest", work, &PullOptions{PlainHTTP: true})
	}

	if _, err := store.PullFrom(
		t.Context(),
		repository+":latest",
		endpoint+":latest",
		pull,
	); !errors.Is(
		err,
		ErrArtifactManifest,
	) {
		t.Fatalf("image pull did not identify artifact manifest: %v", err)
	}

	asset, cached, err := store.PullArtifactFrom(
		t.Context(),
		repository+":latest",
		endpoint+":latest",
		pull,
		ArtifactOptions{},
	)
	if err != nil || cached {
		t.Fatalf("first artifact pull returned cached %t and %v", cached, err)
	}

	if len(workerBlobs) != 1 ||
		!slices.Equal(workerBlobs[0], []digest.Digest{config.Digest, layer.Digest}) ||
		blobGETs.Load() != 2 {
		t.Fatalf(
			"first pull did not transfer both blobs: %v, %d GETs",
			workerBlobs,
			blobGETs.Load(),
		)
	}

	paths, err := store.ArtifactMountPaths(t.Context(), "", asset)
	if err != nil || len(paths) != 1 || paths[0].Name != "model/profile.json" {
		t.Fatalf("artifact mounted with incorrect names: %v, %v", paths, err)
	}

	if err := os.Chmod(paths[0].SourcePath, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := store.PullArtifactFrom(
		t.Context(), repository+":latest", endpoint+":latest", pull, ArtifactOptions{},
	); err != nil {
		t.Fatal(err)
	}

	if len(workerBlobs) != 1 || blobGETs.Load() != 2 {
		t.Fatalf(
			"warm artifact invoked the worker or downloaded blobs: %v, %d GETs",
			workerBlobs,
			blobGETs.Load(),
		)
	}

	if info, err := os.Stat(paths[0].SourcePath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("warm pull unexpectedly changed the published blob mode: %v, %v", info, err)
	}

	if _, err := store.ArtifactMountPaths(t.Context(), "", asset); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(paths[0].SourcePath)
	if err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("previously published artifact mode was not upgraded: %v, %v", info, err)
	}

	onDisk, err := os.ReadFile(paths[0].SourcePath)
	if err != nil || !bytes.Equal(onDisk, layerData) {
		t.Fatalf("mount source had wrong contents: %q, %v", onDisk, err)
	}

	if err := os.Chmod(paths[0].SourcePath, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(paths[0].SourcePath, make([]byte, len(layerData)), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := store.PullArtifactFrom(
		t.Context(), repository+":latest", endpoint+":latest", pull, ArtifactOptions{},
	); err != nil {
		t.Fatal(err)
	}

	if len(workerBlobs) != 2 || !slices.Equal(workerBlobs[1], []digest.Digest{layer.Digest}) ||
		blobGETs.Load() != 3 {
		t.Fatalf(
			"repair did not transfer only the damaged blob: %v, %d GETs",
			workerBlobs,
			blobGETs.Load(),
		)
	}

	profile := ArtifactOptions{
		Owner:             ArtifactSecurityProfile,
		ExpectedMediaType: profileMediaType,
		MaxSize:           1024,
	}

	before := requests.Load()

	logicalDigest := repository + "@" + manifest.Digest.String()
	endpointDigest := endpoint + "@" + manifest.Digest.String()

	security, cached, err := store.PullArtifactFrom(
		t.Context(),
		logicalDigest,
		endpointDigest,
		pull,
		profile,
	)
	if err != nil || !cached || requests.Load() != before {
		t.Fatalf(
			"verified digest-pinned profile made a registry request or failed: cached %t, %v",
			cached,
			err,
		)
	}

	if security.Owner != ArtifactSecurityProfile || asset.Owner != ArtifactGeneral {
		t.Fatal("artifact and security profile were published under one owner")
	}

	images, err := store.ListImages(t.Context())
	if err != nil || len(images) != 0 {
		t.Fatalf("artifact leaked into image listing: %v, %v", images, err)
	}

	if err := store.RemoveArtifact(
		t.Context(),
		logicalDigest,
		ArtifactSecurityProfile,
	); err != nil {
		t.Fatal(err)
	}

	if _, err := store.ArtifactStatus(
		t.Context(),
		logicalDigest,
		ArtifactSecurityProfile,
	); !errors.Is(
		err,
		ErrArtifactUnknown,
	) {
		t.Fatalf("security profile remained listed after removal: %v", err)
	}

	content, err := store.ReadArtifactLayer(t.Context(), asset, 0, 1024)
	if err != nil || !bytes.Equal(content, layerData) {
		t.Fatalf("removing the profile damaged the general artifact: %q, %v", content, err)
	}

	if err := store.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestSecurityProfileRejectsExternalBlobsBeforeFetching(t *testing.T) {
	t.Parallel()

	config, _ := fixtureDescriptor(t, oci.MediaTypeEmptyJSON, map[string]any{})
	layer, _ := fixtureDescriptor(
		t,
		"application/json",
		map[string]string{"defaultAction": "SCMP_ACT_ERRNO"},
	)
	layer.URLs = []string{"https://untrusted.example.test/blob"}

	const profileMediaType = "application/vnd.cncf.seccomp-profile.config.v1+json"

	manifest, manifestData := fixtureDescriptor(t, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned:    specs.Versioned{SchemaVersion: 2},
		ArtifactType: profileMediaType,
		Config:       config,
		Layers:       []oci.Descriptor{layer},
	})

	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/blobs/") {
			t.Errorf("started fetching a blob before validating the manifest: %s", r.URL)
		}

		serveFixture(t, w, r, &manifest, manifestData)
	}))
	defer registry.Close()

	store, err := Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	ref := strings.TrimPrefix(registry.URL, "http://") + "/test/profile@" + manifest.Digest.String()
	profile := ArtifactOptions{
		Owner:             ArtifactSecurityProfile,
		ExpectedMediaType: profileMediaType,
		MaxSize:           1024,
	}

	_, _, err = store.PullArtifactFrom(
		context.Background(),
		ref,
		ref,
		&PullOptions{PlainHTTP: true},
		profile,
	)
	if !errors.Is(err, ErrInvalidArtifact) {
		t.Fatalf("profile descriptor with external URLs was accepted: %v", err)
	}
}

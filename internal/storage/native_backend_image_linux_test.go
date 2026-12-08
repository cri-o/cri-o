package storage

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	specs "github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/cri-o/cri-o/internal/storage/native"
)

func TestNativeImageForUseResolvesRetainedDigestAfterRetag(t *testing.T) {
	t.Parallel()

	const repository = "registry.example/test/image"

	store, err := native.Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})

	policy := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(
		policy,
		[]byte(`{"default":[{"type":"insecureAcceptAnything"}]}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	service := &nativeImages{ctx: t.Context(), store: store, policyPath: policy}
	older, oldID := importNativeImageForUse(t, store, repository, "old", "first")
	current, _ := importNativeImageForUse(t, store, repository, "current", "second")

	if older.Digest == current.Digest {
		t.Fatal("test images must have distinct manifests")
	}

	id := newExactStorageImageID(oldID.Digest.Encoded())
	idString := id.IDStringForOutOfProcessConsumptionOnly()
	policyRef := repository + ":test"

	result, err := NativeImageForUse(t.Context(), service, policyRef, idString, id)
	if err != nil {
		t.Fatal(err)
	}

	if result.Digest != older.Digest {
		t.Fatalf("got manifest %s for the old ID, want %s", result.Digest, older.Digest)
	}

	image, _, err := service.imageForUse(
		t.Context(),
		nil,
		idString,
		policyRef,
		id,
		result.Digest,
		"",
	)
	if err != nil {
		t.Fatal(err)
	}

	if image.Descriptor.Digest != older.Digest {
		t.Fatal("provisioning discarded the pinned manifest")
	}

	if _, err := NativeImageForUse(
		t.Context(), service, "other.example/test/image:test",
		repository+"@"+older.Digest.String(), id,
	); err == nil {
		t.Fatal("accepted a policy reference from an unrelated repository")
	}

	if _, _, err := service.imageForUse(
		t.Context(), nil, idString, repository+"@"+current.Digest.String(), id, older.Digest, "",
	); err == nil {
		t.Fatal("accepted a manifest different from the digest named by policy")
	}

	if _, _, err := service.imageForUse(
		t.Context(), nil, repository+"@"+current.Digest.String(), policyRef, id, older.Digest, "",
	); err == nil {
		t.Fatal("accepted a manifest different from the requested digest")
	}

	importNativeImageForUse(t, store, repository, "old", "distinct manifest with the old config")
	importNativeImageForUse(t, store, repository, "current", "second")

	if _, err := NativeImageForUse(t.Context(), service, policyRef, idString, id); err == nil {
		t.Fatal("unexpectedly chose an arbitrary historical manifest for a shared config ID")
	}
}

func TestNativeImageUseRequiresPolicyIdentity(t *testing.T) {
	t.Parallel()

	const repository = "registry.example/test/image"

	store, err := native.Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}

	defer store.Close()

	policy := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(
		policy,
		[]byte(
			`{"default":[{"type":"insecureAcceptAnything"}],"transports":{"docker":{"excluded.example":[{"type":"reject"}]}}}`,
		),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	service := &nativeImages{ctx: t.Context(), store: store, policyPath: policy}
	manifest, config := importNativeImageForUse(t, store, repository, "0", "policy identity")
	id := newExactStorageImageID(config.Digest.Encoded())

	ref := repository + ":test"
	if _, _, err := service.imageForUse(
		t.Context(),
		nil,
		ref,
		ref,
		id,
		manifest.Digest,
		"",
	); err != nil {
		t.Fatal(err)
	}

	if _, _, err := service.imageForUse(
		t.Context(),
		nil,
		ref,
		"",
		id,
		manifest.Digest,
		"",
	); !errors.Is(
		err,
		native.ErrPolicyDenied,
	) {
		t.Fatalf("create without a policy identity returned %v", err)
	}
}

func importNativeImageForUse(
	t *testing.T,
	store *native.Store,
	repository, user, imageNote string,
) (manifest, config oci.Descriptor) {
	t.Helper()

	layout := t.TempDir()
	blobDir := filepath.Join(layout, oci.ImageBlobsDir, "sha256")

	if err := os.MkdirAll(blobDir, 0o700); err != nil {
		t.Fatal(err)
	}

	config, configData := nativeRegistryFixture(t, oci.MediaTypeImageConfig, &oci.Image{
		RootFS: oci.RootFS{Type: "layers"},
		Config: oci.ImageConfig{User: user},
	})
	manifest, manifestData := nativeRegistryFixture(t, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned:   specs.Versioned{SchemaVersion: 2},
		Config:      config,
		Annotations: map[string]string{"fixture": imageNote},
	})
	manifest.Annotations = map[string]string{oci.AnnotationRefName: "test"}

	index, err := json.Marshal(&oci.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []oci.Descriptor{manifest},
	})
	if err != nil {
		t.Fatal(err)
	}

	for path, data := range map[string][]byte{
		filepath.Join(blobDir, config.Digest.Encoded()):   configData,
		filepath.Join(blobDir, manifest.Digest.Encoded()): manifestData,
		filepath.Join(layout, oci.ImageIndexFile):         index,
		filepath.Join(layout, oci.ImageLayoutFile):        []byte(`{"imageLayoutVersion":"1.0.0"}`),
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := store.Import(t.Context(), layout, repository); err != nil {
		t.Fatal(err)
	}

	return manifest, config
}

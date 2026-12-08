package native

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	archive "github.com/moby/go-archive"
	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestNativeRootfsChanges(t *testing.T) {
	if os.Getenv("CRIO_TEST_NATIVE_OVERLAY") != "1" {
		t.Skip("run in a privileged mount namespace with CRIO_TEST_NATIVE_OVERLAY=1")
	}

	store := openFixtureRuntime(t, t.TempDir(), t.TempDir(), t.TempDir())
	defer store.Close()

	const repository = "registry.example/test/checkpoint"

	layer := checkpointFixtureLayer(t)
	layout := layoutWithLayer(t, layer)

	if _, err := store.Import(t.Context(), layout, repository); err != nil {
		t.Fatal(err)
	}

	image, err := store.ImageStatus(t.Context(), repository+":test")
	if err != nil {
		t.Fatal(err)
	}

	id := digest.FromString("checkpoint").Encoded()
	if _, err := store.CreateContainerFromImage(
		t.Context(),
		id,
		image,
		[]string{"test"},
		nil,
	); err != nil {
		t.Fatal(err)
	}

	root, err := store.MountContainer(id, "")
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := store.DeleteContainer(id); err != nil {
			t.Error(err)
		}
	}()

	if err := os.Remove(filepath.Join(root, "removed")); err != nil {
		t.Fatal(err)
	}

	opaque := filepath.Join(root, "opaque")
	if err := os.RemoveAll(opaque); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(opaque, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(opaque, "added"), []byte("added"), 0o600); err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(root, "same-time")

	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(file, []byte("XYZ"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A copied-up file can have intentionally preserved metadata and size.
	if err := os.Chtimes(file, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}

	changes, err := store.RootfsChanges(id)
	if err != nil {
		t.Fatal(err)
	}

	actual := make(map[string]archive.ChangeType, len(changes))
	for _, change := range changes {
		actual[change.Path] = change.Kind
	}

	for path, want := range map[string]archive.ChangeType{
		"/removed":      archive.ChangeDelete,
		"/opaque/old":   archive.ChangeDelete,
		"/opaque/new":   archive.ChangeDelete,
		"/opaque/added": archive.ChangeAdd,
		"/same-time":    archive.ChangeModify,
	} {
		if got, ok := actual[path]; !ok || got != want {
			t.Errorf("change for %s = %v (present %t), want %v", path, got, ok, want)
		}
	}

	if _, changed := actual["/untouched"]; changed {
		t.Fatal("untouched file appeared in checkpoint changes")
	}
}

func TestNativeCheckpointMountLeasesImage(t *testing.T) {
	if os.Getenv("CRIO_TEST_NATIVE_OVERLAY") != "1" {
		t.Skip("run in a privileged mount namespace with CRIO_TEST_NATIVE_OVERLAY=1")
	}

	store := openFixtureRuntime(t, t.TempDir(), t.TempDir(), t.TempDir())
	defer store.Close()

	const repo = "registry.example/test/checkpoint"

	layout := layoutWithLayer(t, checkpointFixtureLayer(t))
	if _, err := store.Import(t.Context(), layout, repo); err != nil {
		t.Fatal(err)
	}

	image, err := store.ImageStatus(t.Context(), repo+":test")
	if err != nil {
		t.Fatal(err)
	}

	mounted, release, err := store.MountCheckpointImage(image)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	}()

	if err := store.RemoveImage(t.Context(), repo+":test"); !errors.Is(err, ErrImageInUse) {
		t.Fatalf("image mounted for checkpoint can be removed: %v", err)
	}

	assertVolumeReadOnly(t, mounted)

	if err := store.resetIndex(); err != nil {
		t.Fatal(err)
	}

	if err := store.collectGarbage(); err != nil {
		t.Fatal(err)
	}

	content, err := os.ReadFile(filepath.Join(mounted, "untouched"))
	if err != nil || string(content) != "abc" {
		t.Fatalf("leased rootfs not readable after GC: %q, %v", content, err)
	}

	if err := release(); err != nil {
		t.Fatal(err)
	}

	if _, err := store.loadImage(&image.Descriptor); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("checkpoint image retained after releasing last lease: %v", err)
	}
}

func checkpointFixtureLayer(t *testing.T) []byte {
	t.Helper()

	var data bytes.Buffer

	writer := tar.NewWriter(&data)

	for _, path := range []string{"removed", "opaque/", "opaque/old", "opaque/new", "same-time", "untouched"} {
		header := &tar.Header{
			Name:    path,
			Mode:    0o644,
			Size:    3,
			ModTime: time.Unix(1, 0),
		}

		if strings.HasSuffix(path, "/") {
			header.Typeflag, header.Size, header.Mode = tar.TypeDir, 0, 0o755
		}

		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}

		if header.Size != 0 {
			if _, err := writer.Write([]byte("abc")); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	return data.Bytes()
}

func layoutWithLayer(t *testing.T, data []byte) string {
	t.Helper()

	dir := t.TempDir()

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	if err := root.MkdirAll(filepath.Join("blobs", "sha256"), 0o700); err != nil {
		t.Fatal(err)
	}

	layer := oci.Descriptor{
		MediaType: oci.MediaTypeImageLayer,
		Digest:    digest.FromBytes(data),
		Size:      int64(len(data)),
	}
	config, configData := fixtureDescriptor(t, oci.MediaTypeImageConfig, &oci.Image{
		RootFS: oci.RootFS{Type: "layers", DiffIDs: []digest.Digest{layer.Digest}},
	})
	manifest, manifestData := fixtureDescriptor(t, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Config:    config,
		Layers:    []oci.Descriptor{layer},
	})
	manifest.Annotations = map[string]string{oci.AnnotationRefName: "test"}

	for id, content := range map[digest.Digest][]byte{
		layer.Digest: data, config.Digest: configData, manifest.Digest: manifestData,
	} {
		if err := root.WriteFile(blobPath(id), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := writeJSON(
		root,
		oci.ImageLayoutFile,
		&oci.ImageLayout{Version: oci.ImageLayoutVersion},
	); err != nil {
		t.Fatal(err)
	}

	index := oci.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []oci.Descriptor{manifest},
	}
	if err := writeJSON(root, oci.ImageIndexFile, &index); err != nil {
		t.Fatal(err)
	}

	return dir
}

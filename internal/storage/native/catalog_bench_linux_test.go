package native

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"

	digest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

func BenchmarkPublishedImageStatusByID(b *testing.B) {
	for _, size := range []int{1, 100, 500} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			store, err := Open(b.TempDir(), "", true)
			if err != nil {
				b.Fatal(err)
			}
			defer store.Close()

			descriptors := make([]oci.Descriptor, 0, size)

			var last oci.Descriptor

			for i := range size {
				label := strconv.Itoa(i)
				last = writeCatalogConfig(b, store, label)
				descriptors = append(
					descriptors,
					writeCatalogManifest(b, store, &last, "registry.example/catalog:"+label),
				)
			}

			writeCatalogIndex(b, store, descriptors...)

			prefix := last.Digest.Encoded()[:12]
			if _, err := store.ImageStatus(b.Context(), prefix); err != nil {
				b.Fatal(err)
			}

			b.ReportAllocs()

			for b.Loop() {
				if _, err := store.ImageStatus(b.Context(), prefix); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func writeCatalogIndex(t testing.TB, store *Store, manifests ...oci.Descriptor) {
	t.Helper()

	index := &oci.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: oci.MediaTypeImageIndex,
		Manifests: manifests,
	}

	if err := writeJSON(store.root, indexPath, index); err != nil {
		t.Fatal(err)
	}
}

func writeCatalogConfig(t testing.TB, store *Store, label string) oci.Descriptor {
	t.Helper()

	return writeCatalogBlob(t, store, oci.MediaTypeImageConfig, &oci.Image{
		Config: oci.ImageConfig{Labels: map[string]string{"fixture": label}},
		RootFS: oci.RootFS{Type: "layers"},
	})
}

func writeCatalogManifest(
	t testing.TB, store *Store, config *oci.Descriptor, name string,
) oci.Descriptor {
	t.Helper()

	desc := writeCatalogBlob(t, store, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned:   specs.Versioned{SchemaVersion: 2},
		MediaType:   oci.MediaTypeImageManifest,
		Config:      *config,
		Annotations: map[string]string{"fixture": name},
	})
	desc.Annotations = map[string]string{oci.AnnotationRefName: name}

	return desc
}

func writeCatalogBlob(t testing.TB, store *Store, mediaType string, value any) oci.Descriptor {
	t.Helper()

	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}

	id := digest.FromBytes(data)
	path := filepath.Join("store", blobPath(id))

	if err := store.root.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := store.root.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(fmt.Errorf("write image blob %s: %w", id, err))
	}

	return oci.Descriptor{MediaType: mediaType, Digest: id, Size: int64(len(data))}
}

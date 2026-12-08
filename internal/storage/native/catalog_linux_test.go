package native

import (
	"errors"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestNamedImageStatusIgnoresUnnamedAliases(t *testing.T) {
	t.Parallel()

	store, err := Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const repository = "registry.example/test/catalog"
	if _, err := store.Import(t.Context(), scratchLayout(t), repository); err != nil {
		t.Fatal(err)
	}

	index, err := readIndex(store.root, indexPath)
	if err != nil {
		t.Fatal(err)
	}

	unnamed := index.Manifests[0]
	unnamed.Annotations = nil
	index.Manifests = append(index.Manifests, unnamed)

	if err := writeJSON(store.root, indexPath, index); err != nil {
		t.Fatal(err)
	}

	ref := repository + ":test"

	image, err := store.ImageStatus(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}

	if slices.Contains(image.References, "") || !slices.Contains(image.References, ref) {
		t.Fatalf("unexpected named image aliases: %q", image.References)
	}
}

func TestPublishedImageCatalogTracksChanges(t *testing.T) {
	t.Parallel()

	store, err := Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const (
		firstName = "registry.example/catalog:first"
		aliasName = "registry.example/catalog:alias"
		lastName  = "registry.example/catalog:last"
	)

	config := writeCatalogConfig(t, store, "same config")
	first := writeCatalogManifest(t, store, &config, firstName)
	last := writeCatalogManifest(t, store, &config, lastName)
	alias := first
	alias.Annotations = maps.Clone(first.Annotations)
	alias.Annotations[oci.AnnotationRefName] = aliasName

	writeCatalogIndex(t, store, first, last, alias)

	idPrefix := config.Digest.Encoded()[:12]

	image, err := store.ImageStatus(t.Context(), idPrefix)
	if err != nil {
		t.Fatal(err)
	}

	if image.Descriptor.Digest != last.Digest ||
		!slices.Equal(image.References, []string{lastName}) {
		t.Fatalf("last distinct manifest did not win the config ID collision: %+v", image)
	}

	named, err := store.ImageStatus(t.Context(), firstName)
	if err != nil {
		t.Fatal(err)
	}

	if named.Descriptor.Digest != first.Digest ||
		!slices.Equal(named.References, []string{firstName, aliasName}) {
		t.Fatalf("exact reference did not retain both aliases: %+v", named)
	}

	named.References[0] = "changed"
	named.Descriptor.Annotations[oci.AnnotationRefName] = "changed"

	named, err = store.ImageStatus(t.Context(), firstName)
	if err != nil || named.Descriptor.Annotations[oci.AnnotationRefName] != firstName ||
		named.References[0] != firstName {
		t.Fatalf("caller mutated the published catalog: %+v, %v", named, err)
	}

	if err := store.root.Remove(filepath.Join("store", blobPath(first.Digest))); err != nil {
		t.Fatal(err)
	}

	id, err := store.ImageID(t.Context(), idPrefix)
	if err != nil || id != config.Digest {
		t.Fatalf("unchanged generation reloaded unrelated metadata: %s, %v", id, err)
	}

	if err := store.root.Remove(filepath.Join("store", blobPath(last.Digest))); err != nil {
		t.Fatal(err)
	}

	if _, err := store.ImageStatus(t.Context(), idPrefix); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("lookup did not verify matched metadata: %v", err)
	}

	nextConfig := writeCatalogConfig(t, store, "replacement")
	next := writeCatalogManifest(t, store, &nextConfig, firstName)
	writeCatalogIndex(t, store, next)

	if _, err := store.ImageID(t.Context(), idPrefix); !errors.Is(err, ErrImageUnknown) {
		t.Fatalf("lookup kept a removed image ID: %v", err)
	}

	named, err = store.ImageStatus(t.Context(), firstName)
	if err != nil || named.ID() != nextConfig.Digest {
		t.Fatalf("lookup did not see the replaced index: %+v, %v", named, err)
	}
}

func TestPublishedImageCatalogMasksCachedAdditionalIDs(t *testing.T) {
	t.Parallel()

	additional := t.TempDir()

	provisioned, err := Open(additional, "", true)
	if err != nil {
		t.Fatal(err)
	}

	first, second := catalogPrefixCollision(t, provisioned)
	writeCatalogIndex(t, provisioned, first.manifest, second.manifest)

	if err := provisioned.Close(); err != nil {
		t.Fatal(err)
	}

	store := openAdditionalFixture(t, t.TempDir(), t.TempDir(), additional)
	defer store.Close()

	prefix := first.config.Digest.Encoded()[:1]
	if _, err := store.ImageStatus(t.Context(), prefix); err == nil ||
		!strings.Contains(err.Error(), "ambiguous image ID prefix") {
		t.Fatalf("expected ambiguity in the additional catalog, got %v", err)
	}

	index, err := readIndex(store.root, indexPath)
	if err != nil {
		t.Fatal(err)
	}

	setImageMask(index, first.config.Digest)

	if err := writeJSON(store.root, indexPath, index); err != nil {
		t.Fatal(err)
	}

	image, err := store.ImageStatus(t.Context(), prefix)
	if err != nil || image.ID() != second.config.Digest || !image.FromAdditionalStore() {
		t.Fatalf("expected remaining additional match after masking first, got %+v, %v", image, err)
	}

	named := first.manifest.Annotations[oci.AnnotationRefName]
	primaryConfig := writeCatalogConfig(t, store, "primary")
	primary := writeCatalogManifest(t, store, &primaryConfig, named)
	writeCatalogIndex(t, store, primary)

	image, err = store.ImageStatus(t.Context(), named)
	if err != nil || image.Descriptor.Digest != primary.Digest || image.FromAdditionalStore() {
		t.Fatalf("primary exact ref did not take precedence: %+v, %v", image, err)
	}
}

type catalogFixture struct {
	config, manifest oci.Descriptor
}

func catalogPrefixCollision(t *testing.T, store *Store) (first, second catalogFixture) {
	t.Helper()

	seen := make(map[byte]catalogFixture)

	for i := range 17 {
		label := strconv.Itoa(i)
		config := writeCatalogConfig(t, store, label)
		manifest := writeCatalogManifest(t, store, &config, "registry.example/catalog:"+label)
		candidate := catalogFixture{config: config, manifest: manifest}

		prefix := config.Digest.Encoded()[0]
		if previous, ok := seen[prefix]; ok {
			return previous, candidate
		}

		seen[prefix] = candidate
	}

	t.Fatal("expected two IDs sharing one hex prefix")

	return catalogFixture{}, catalogFixture{}
}

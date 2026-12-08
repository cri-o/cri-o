package native

import (
	"encoding/json"
	"errors"
	"io/fs"
	"testing"

	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestBestPlatformManifest(t *testing.T) {
	t.Parallel()

	descriptor := func(osName, arch, variant string) oci.Descriptor {
		return oci.Descriptor{
			Digest:   digest.FromString(osName + "/" + arch + "/" + variant),
			Platform: &oci.Platform{OS: osName, Architecture: arch, Variant: variant},
		}
	}

	for _, test := range []struct {
		name       string
		host       oci.Platform
		manifests  []oci.Descriptor
		wantDigest digest.Digest
	}{
		{
			name: "prefers the best compatible amd64 level",
			host: oci.Platform{OS: "linux", Architecture: "amd64", Variant: "v3"},
			manifests: []oci.Descriptor{
				descriptor("linux", "amd64", "v4"),
				descriptor("linux", "amd64", "v2"),
				descriptor("windows", "amd64", "v3"),
				descriptor("linux", "amd64", "v3"),
			},
			wantDigest: descriptor("linux", "amd64", "v3").Digest,
		},
		{
			name: "accepts a compatible older arm variant",
			host: oci.Platform{OS: "linux", Architecture: "arm", Variant: "v7"},
			manifests: []oci.Descriptor{
				descriptor("linux", "arm", "v8"),
				descriptor("linux", "armel", ""),
			},
			wantDigest: descriptor("linux", "armel", "").Digest,
		},
		{
			name: "rejects other architectures and incompatible variants",
			host: oci.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"},
			manifests: []oci.Descriptor{
				{},
				descriptor("linux", "arm64", "v9"),
				descriptor("linux", "arm", "v7"),
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var chosen digest.Digest

			candidates, err := platformCandidates(
				test.manifests,
				&test.host,
				preferredPlatform,
				nil,
				0,
			)
			if err != nil {
				t.Fatal(err)
			}

			if len(candidates) != 0 {
				chosen = candidates[0].Digest
			}

			if chosen != test.wantDigest {
				t.Fatalf("selected digest = %s, want %s", chosen, test.wantDigest)
			}
		})
	}
}

func TestStoredPlatformManifestPath(t *testing.T) {
	t.Parallel()

	const mediaType = oci.MediaTypeImageManifest

	host := nativePlatform()
	version := specs.Versioned{SchemaVersion: 2}
	imageConfig := oci.Descriptor{MediaType: oci.MediaTypeImageConfig}
	first, firstData := fixtureDescriptor(t, mediaType, &oci.Manifest{
		Versioned: version, Config: imageConfig, Annotations: map[string]string{"fixture": "first"},
	})
	second, secondData := fixtureDescriptor(t, mediaType, &oci.Manifest{
		Versioned:   version,
		Config:      imageConfig,
		Annotations: map[string]string{"fixture": "second"},
	})
	first.Platform = &host
	second.Platform = &host

	child, childData := fixtureDescriptor(t, oci.MediaTypeImageIndex, &oci.Index{
		Versioned: version, Manifests: []oci.Descriptor{first, second},
	})
	child.Platform = &host

	top, topData := fixtureDescriptor(t, oci.MediaTypeImageIndex, &oci.Index{
		Versioned: version, Manifests: []oci.Descriptor{child},
	})

	data := map[digest.Digest][]byte{
		top.Digest: topData, child.Digest: childData,
		first.Digest: firstData, second.Digest: secondData,
	}
	load := func(desc *oci.Descriptor, value any) error {
		blob := data[desc.Digest]
		if blob == nil {
			return fs.ErrNotExist
		}

		return json.Unmarshal(blob, value)
	}

	setPlatformPath(&top, "untrusted fixture annotation")

	selected, _, err := resolvePlatformManifest(&top, load, recordPlatform)
	if err != nil || selected.Digest != first.Digest ||
		top.Annotations[platformPath] != child.Digest.String()+"/"+first.Digest.String() {
		t.Fatalf(
			"recorded selection = %v, %v; path is %q",
			selected,
			err,
			top.Annotations[platformPath],
		)
	}

	setPlatformPath(&top, child.Digest.String()+"/"+second.Digest.String())

	selected, _, err = resolvePlatformManifest(&top, load, storedPlatform)
	if err != nil || selected.Digest != second.Digest {
		t.Fatalf("stored selection = %v, %v; want second manifest", selected, err)
	}

	delete(data, second.Digest)

	if _, _, err := resolvePlatformManifest(
		&top,
		load,
		storedPlatform,
	); !errors.Is(
		err,
		fs.ErrNotExist,
	) {
		t.Fatalf("expected a missing selected manifest to prevent fallback, got %v", err)
	}

	setPlatformPath(&top, "")

	selected, _, err = resolvePlatformManifest(&top, load, storedPlatform)
	if err != nil || selected.Digest != first.Digest {
		t.Fatalf("legacy stored selection = %v, %v; want first manifest", selected, err)
	}
}

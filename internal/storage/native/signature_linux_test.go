package native

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestPublishingSignatureEvidencePreservesOtherAliases(t *testing.T) {
	t.Parallel()

	store, err := Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const repository = "logical.example.test/team/image"
	if _, err := store.Import(t.Context(), scratchLayout(t), repository); err != nil {
		t.Fatal(err)
	}

	index, err := readIndex(store.root, indexPath)
	if err != nil {
		t.Fatal(err)
	}

	stable := &index.Manifests[0]
	stable.Annotations[oci.AnnotationRefName] = repository + ":stable"

	set := &signatureSet{
		Subject: stable.Digest, Repository: repository, Objects: []cosignObject{{}},
	}
	if err := storeSignatures(store.root, stable, set); err != nil {
		t.Fatal(err)
	}

	previous := stable.Annotations[signatureSetDigest]

	incoming := *stable
	incoming.Annotations = map[string]string{
		signatureSetDigest: "new evidence",
	}
	next := []string{repository + ":candidate"}
	store.retainSignatureAliases(index, &incoming, next)
	setImageRefs(index, &incoming, next)

	if got := index.Manifests[0].Annotations[signatureSetDigest]; got != previous {
		t.Fatalf("stable evidence = %q, want %q", got, previous)
	}

	if got := index.Manifests[len(index.Manifests)-1].Annotations[signatureSetDigest]; got != "new evidence" {
		t.Fatalf("candidate evidence = %q", got)
	}
}

func TestPermissiveImagePolicyStillRequiresTheRequestedManifest(t *testing.T) {
	t.Parallel()

	store := new(Store)
	image := &Image{Descriptor: oci.Descriptor{Digest: digest.FromString("actual manifest")}}

	policy, err := parsePolicy([]byte(`{"default":[{"type":"insecureAcceptAnything"}]}`))
	if err != nil {
		t.Fatal(err)
	}

	const repository = "logical.example.test/team/image"

	differentManifest := repository + "@" + digest.FromString("requested manifest").String()
	if err := store.VerifyImageRecord(
		t.Context(),
		policy,
		differentManifest,
		image,
	); !errors.Is(
		err,
		ErrPolicyDenied,
	) {
		t.Fatalf("permissive policy accepted the wrong manifest: %v", err)
	}

	ref := repository + "@" + image.Descriptor.Digest.String()
	if err := store.VerifyImageRecord(t.Context(), policy, ref, image); err != nil {
		t.Fatalf("permissive policy rejected the requested manifest: %v", err)
	}
}

func TestCosignSignaturesPersistForTheExactPlatformManifest(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"static key", "Fulcio", "private PKI"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			checkCosignSignaturePersistence(t, mode)
		})
	}
}

func checkCosignSignaturePersistence(t *testing.T, mode string) {
	t.Helper()

	const (
		repository = "logical.example.test/team/image"
		issuer     = "https://issuer.example.com"
		email      = "release@example.com"
	)

	key := newP256Key(t)
	fields := map[string]any{"keyData": publicKeyPEM(t, key)}
	signedTime := time.Now()

	var certificate []byte

	var logKey *ecdsa.PrivateKey

	if mode != "static key" {
		ca, issuerKey := fixtureCA(t, signedTime)
		pemCA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})

		from, until := signedTime.Add(-time.Minute), signedTime.Add(time.Hour)

		if mode == "Fulcio" {
			logKey = newP256Key(t)
			signedTime = signedTime.Add(-time.Hour)
			from, until = signedTime.Add(-time.Minute), signedTime.Add(time.Minute)
			fields = map[string]any{
				"fulcio": map[string]any{
					"caData":       pemCA,
					"oidcIssuer":   issuer,
					"subjectEmail": email,
				},
				"rekorPublicKeyData": publicKeyPEM(t, logKey),
			}
		} else {
			fields = map[string]any{
				"pki": map[string]any{"caRootsData": pemCA, "subjectEmail": email},
			}
		}

		certificate = fixtureLeaf(t, ca, issuerKey, key, issuer, email, "", from, until)
	}

	policy := fixtureSignaturePolicy(t, fields)

	config, configData := fixtureDescriptor(t, oci.MediaTypeImageConfig, &oci.Image{
		RootFS: oci.RootFS{Type: "layers"},
	})
	manifest, manifestData := fixtureDescriptor(t, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Config:    config,
	})
	other, otherData := fixtureDescriptor(t, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned:   specs.Versioned{SchemaVersion: 2},
		Config:      config,
		Annotations: map[string]string{"fixture": "different manifest with the same config"},
	})
	manifest.Platform = &oci.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH}
	index, indexData := fixtureDescriptor(t, oci.MediaTypeImageIndex, &oci.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Manifests: []oci.Descriptor{manifest},
	})
	wrongSubject, wrongPayload := cosignFixture(t, key, repository+":signed", index.Digest)
	valid, validPayload := cosignFixture(t, key, repository+":signed", manifest.Digest)

	if len(certificate) != 0 {
		valid.Annotations[cosignCertificate] = string(certificate)
	}

	if logKey != nil {
		valid.Annotations[cosignBundle] = fixtureRekorEntry(
			t, logKey, &cosignObject{Layer: valid, Payload: validPayload}, signedTime, certificate,
		)
	}

	attachment, attachmentData := fixtureDescriptor(t, oci.MediaTypeImageManifest, &oci.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		Layers:    []oci.Descriptor{wrongSubject, valid},
	})

	type fixture struct {
		descriptor *oci.Descriptor
		data       []byte
	}

	signedTag := strings.Replace(manifest.Digest.String(), ":", "-", 1) + ".sig"
	unsignedTag := strings.Replace(other.Digest.String(), ":", "-", 1) + ".sig"
	fixtures := map[string]fixture{
		"manifests/signed":                      {&index, indexData},
		"manifests/unsigned":                    {&other, otherData},
		"manifests/" + index.Digest.String():    {&index, indexData},
		"manifests/" + manifest.Digest.String(): {&manifest, manifestData},
		"manifests/" + other.Digest.String():    {&other, otherData},
		"manifests/" + signedTag:                {&attachment, attachmentData},
		"manifests/" + unsignedTag: {
			&attachment,
			attachmentData,
		}, // Same signatures must still fail.
		"blobs/" + config.Digest.String():       {&config, configData},
		"blobs/" + wrongSubject.Digest.String(): {&wrongSubject, wrongPayload},
		"blobs/" + valid.Digest.String():        {&valid, validPayload},
	}

	var attached, moved atomic.Bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, ok := strings.CutPrefix(r.URL.Path, "/v2/rewrite/image/")
		if path == "manifests/"+signedTag && !attached.Load() {
			http.NotFound(w, r)

			return
		}

		if path == "manifests/mutable" {
			path = "manifests/signed"
			if moved.Load() {
				path = "manifests/unsigned"
			}
		}

		if object, found := fixtures[path]; ok && found {
			serveFixture(t, w, r, object.descriptor, object.data)

			return
		}

		http.NotFound(w, r)
	}))

	dir := t.TempDir()

	store, err := Open(dir, "", true)
	if err != nil {
		t.Fatal(err)
	}

	endpoint := strings.TrimPrefix(server.URL, "http://") + "/rewrite/image"
	options := &PullOptions{PlainHTTP: true, Policy: policy}

	// Publish before the attachment exists. The next pull must see and
	// persist the new evidence even though the image bytes are unchanged.
	if _, err := store.PullFrom(
		t.Context(), repository+":signed", endpoint+":signed", &PullOptions{PlainHTTP: true},
	); err != nil {
		t.Fatal(err)
	}

	attached.Store(true)

	if _, err := store.PullFrom(
		t.Context(),
		repository+":signed",
		endpoint+":signed",
		options,
	); err != nil {
		t.Fatal(err)
	}

	for _, expected := range []digest.Digest{index.Digest, other.Digest} {
		got, err := store.PullFrom(
			t.Context(), repository+":mutable", endpoint+":mutable", &PullOptions{PlainHTTP: true},
		)
		if want := repository + "@" + expected.String(); err != nil || got != want {
			t.Fatalf("pull after resolving movable tag = %q, %v; want %q", got, err, want)
		}

		moved.Store(true)
	}

	if _, err := store.PullFrom(
		t.Context(),
		repository+":unsigned",
		endpoint+":unsigned",
		options,
	); !errors.Is(
		err,
		ErrPolicyDenied,
	) {
		t.Fatalf(
			"signature should not authorize an unsigned manifest with the same configuration: %v",
			err,
		)
	}

	if _, err := store.ImageStatus(
		t.Context(),
		repository+":unsigned",
	); !errors.Is(
		err,
		ErrImageUnknown,
	) {
		t.Fatalf("denied image gained a published alias: %v", err)
	}

	// Import a second manifest with the same config under a policy that
	// allows it at pull, then evaluate the stricter policy at use.
	if _, err := store.PullFrom(
		t.Context(),
		repository+":unsigned",
		endpoint+":unsigned",
		&PullOptions{PlainHTTP: true},
	); err != nil {
		t.Fatal(err)
	}

	server.Close()

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	stored, err := Open(dir, "", false)
	if err != nil {
		t.Fatal(err)
	}

	defer stored.Close()

	signed, err := stored.ImageStatus(t.Context(), repository+":signed")
	if err != nil {
		t.Fatal(err)
	}

	unsigned, err := stored.ImageStatus(t.Context(), repository+":unsigned")
	if err != nil {
		t.Fatal(err)
	}

	if signed.ID() != unsigned.ID() {
		t.Fatal("fixture did not create two manifests with the same config")
	}

	if err := stored.VerifyImageRecord(
		t.Context(),
		policy,
		repository+":signed",
		signed,
	); err != nil {
		t.Fatalf("offline verification failed: %v", err)
	}

	for _, tt := range []struct {
		ref   string
		image *Image
	}{
		{repository + ":unsigned", unsigned},
		{repository + ":otherTag", signed},
		{"other.example.test/team/image:signed", signed},
		{repository + "@" + other.Digest.String(), signed},
		{"", signed},
	} {
		if err := stored.VerifyImageRecord(
			t.Context(),
			policy,
			tt.ref,
			tt.image,
		); !errors.Is(
			err,
			ErrPolicyDenied,
		) {
			t.Errorf("offline verification accepted %s: %v", tt.ref, err)
		}
	}

	layout := t.TempDir()
	index.Annotations = map[string]string{oci.AnnotationRefName: repository + ":signed"}
	attachment.Annotations = map[string]string{oci.AnnotationRefName: repository + ":" + signedTag}
	foreign := attachment
	foreign.Annotations = map[string]string{
		oci.AnnotationRefName: "foreign.example.test/team/image:" + unsignedTag,
	}
	other.Annotations = map[string]string{
		oci.AnnotationRefName: repository + ":unsigned",
		signatureSetDigest:    signed.Descriptor.Annotations[signatureSetDigest],
		signatureSetSize:      signed.Descriptor.Annotations[signatureSetSize],
	}
	writeLayoutFixture(
		t,
		layout,
		[]oci.Descriptor{index, other, attachment, foreign},
		map[digest.Digest][]byte{
			config.Digest:       configData,
			manifest.Digest:     manifestData,
			other.Digest:        otherData,
			index.Digest:        indexData,
			attachment.Digest:   attachmentData,
			wrongSubject.Digest: wrongPayload,
			valid.Digest:        validPayload,
		},
	)

	importRoot := t.TempDir()

	disconnected, err := Open(importRoot, "", true)
	if err != nil {
		t.Fatal(err)
	}

	defer disconnected.Close()

	names, err := disconnected.Import(t.Context(), layout, "")
	if err != nil {
		t.Fatal(err)
	}

	if len(names) != 2 {
		t.Fatalf("signature attachments were published as images: %v", names)
	}

	imported, err := disconnected.ImageStatus(t.Context(), repository+":signed")
	if err != nil {
		t.Fatal(err)
	}

	if err := disconnected.VerifyImageRecord(
		t.Context(),
		policy,
		repository+":signed",
		imported,
	); err != nil {
		t.Fatalf("offline layout signature did not survive import: %v", err)
	}

	imported, err = disconnected.ImageStatus(t.Context(), repository+":unsigned")
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := imported.Descriptor.Annotations[signatureSetDigest]; ok {
		t.Fatal("foreign attachment or reserved annotation survived import")
	}

	if err := disconnected.VerifyImageRecord(
		t.Context(),
		policy,
		repository+":unsigned",
		imported,
	); !errors.Is(
		err,
		ErrPolicyDenied,
	) {
		t.Fatalf("unsigned layout image passed verification: %v", err)
	}

	if err := disconnected.Close(); err != nil {
		t.Fatal(err)
	}

	withAdditional, err := OpenRuntimeWithAdditional(
		t.TempDir(),
		t.TempDir(),
		"",
		[]string{importRoot},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer withAdditional.Close()

	imported, err = withAdditional.ImageStatus(t.Context(), repository+":signed")
	if err != nil {
		t.Fatal(err)
	}

	if err := withAdditional.VerifyImageRecord(
		t.Context(),
		policy,
		repository+":signed",
		imported,
	); err != nil {
		t.Fatalf("verification could not find the read-only store's signatures: %v", err)
	}
}

func writeLayoutFixture(
	t *testing.T,
	dir string,
	entries []oci.Descriptor,
	blobs map[digest.Digest][]byte,
) {
	t.Helper()

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	if err := root.MkdirAll(filepath.Join("blobs", "sha256"), 0o700); err != nil {
		t.Fatal(err)
	}

	for id, blob := range blobs {
		if err := root.WriteFile(blobPath(id), blob, 0o600); err != nil {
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

	index := oci.Index{Versioned: specs.Versioned{SchemaVersion: 2}, Manifests: entries}
	if err := writeJSON(root, oci.ImageIndexFile, &index); err != nil {
		t.Fatal(err)
	}
}

func cosignFixture(
	t *testing.T,
	key crypto.Signer,
	ref string,
	subject digest.Digest,
) (layer oci.Descriptor, payload []byte) {
	t.Helper()

	desc, data := fixtureDescriptor(t, signatureMediaType, map[string]any{
		"critical": map[string]any{
			"type":     "cosign container image signature",
			"identity": map[string]any{"docker-reference": ref},
			"image":    map[string]any{"docker-manifest-digest": subject},
		},
		"optional": nil,
	})

	var hash crypto.SignerOpts = crypto.SHA256

	sum := sha256.Sum256(data)
	message := sum[:]

	if _, ok := key.Public().(ed25519.PublicKey); ok {
		hash = crypto.Hash(0)
		message = data
	}

	signed, err := key.Sign(rand.Reader, message, hash)
	if err != nil {
		t.Fatal(err)
	}

	desc.Annotations = map[string]string{cosignSignature: base64.StdEncoding.EncodeToString(signed)}

	return desc, data
}

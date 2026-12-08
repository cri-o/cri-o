package native

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/containers/ocicrypt"
	"github.com/containers/ocicrypt/blockcipher"
	encconfig "github.com/containers/ocicrypt/config"
	digest "github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
)

const publicCipherOptions = "org.opencontainers.image.enc.pubopts"

type encryptedFixture struct {
	plaintext  []byte
	ciphertext []byte
	plain      oci.Descriptor
	encrypted  oci.Descriptor
	diffID     digest.Digest
	keys       *encconfig.DecryptConfig
}

func TestEncryptedLayerAuthenticatesFullStream(t *testing.T) {
	t.Parallel()

	fixture := newEncryptedFixture(t)

	stream, err := decryptLayerStream(
		bytes.NewReader(fixture.ciphertext),
		&fixture.encrypted,
		fixture.keys,
	)
	if err != nil {
		t.Fatal(err)
	}

	plaintext, err := io.ReadAll(stream.reader)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(plaintext, fixture.plaintext) || stream.mediaType != fixture.plain.MediaType {
		t.Fatal("encrypted layer did not restore original gzip bytes")
	}

	if err := stream.verify(); err != nil {
		t.Fatal(err)
	}

	malformed := corruptCipherOptions(t, &fixture.encrypted)

	stream, err = decryptLayerStream(bytes.NewReader(fixture.ciphertext), &malformed, fixture.keys)
	if err != nil {
		t.Fatalf("the key must unwrap before the MAC is checked: %v", err)
	}

	if err := stream.verify(); err == nil {
		t.Fatal("authentication accepted the layer with a modified MAC")
	}
}

func TestEncryptedPullValidatesWarmAndConcurrentLayers(t *testing.T) {
	t.Parallel()

	if os.Geteuid() != 0 {
		t.Skip("requires root to unpack OCI layers")
	}

	fixture := newEncryptedFixture(t)

	registry, encryptedRequests := serveEncryptedFixture(t, fixture)
	defer registry.Close()

	store, err := Open(t.TempDir(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	name := strings.TrimPrefix(registry.URL, "http://") + "/test/image:"
	good := &PullOptions{PlainHTTP: true, Decryption: fixture.keys}
	anonymous := &PullOptions{PlainHTTP: true}

	if _, err := store.Pull(t.Context(), name+"encrypted", anonymous); err == nil {
		t.Fatal("encrypted pull accepted a cold layer without decryption keys")
	}

	if _, err := store.Pull(t.Context(), name+"plain", anonymous); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Pull(t.Context(), name+"encrypted", good); err != nil {
		t.Fatalf("encrypted pull did not validate and reuse an existing plaintext layer: %v", err)
	}

	if _, err := store.Pull(t.Context(), name+"invalid", good); err == nil {
		t.Fatal("encrypted pull reused validated plaintext despite modified descriptor annotations")
	}

	if _, err := store.ImageStatus(t.Context(), name+"invalid"); !errors.Is(err, ErrImageUnknown) {
		t.Fatalf("failed pull published an alias: %v", err)
	}

	validResult, invalidResult := make(chan error, 1), make(chan error, 1)

	go func() {
		_, err := store.Pull(t.Context(), name+"encrypted", good)
		validResult <- err
	}()

	go func() {
		_, err := store.Pull(t.Context(), name+"encrypted", anonymous)
		invalidResult <- err
	}()

	validErr, invalidErr := <-validResult, <-invalidResult
	if validErr != nil || invalidErr == nil {
		t.Fatalf(
			"concurrent encrypted pulls: valid error %v, invalid error %v",
			validErr,
			invalidErr,
		)
	}

	if count := encryptedRequests.Load(); count != 5 {
		t.Fatalf("expected all five encrypted attempts to request the blob, got %d", count)
	}
}

func newEncryptedFixture(t *testing.T) *encryptedFixture {
	t.Helper()

	var uncompressed bytes.Buffer

	archive := tar.NewWriter(&uncompressed)
	body := []byte("native encrypted layer fixture")

	if err := archive.WriteHeader(
		&tar.Header{Name: "example", Mode: 0o644, Size: int64(len(body))},
	); err != nil {
		t.Fatal(err)
	}

	if _, err := archive.Write(body); err != nil {
		t.Fatal(err)
	}

	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}

	var compressed bytes.Buffer

	zipper := gzip.NewWriter(&compressed)
	if _, err := zipper.Write(uncompressed.Bytes()); err != nil {
		t.Fatal(err)
	}

	if err := zipper.Close(); err != nil {
		t.Fatal(err)
	}

	plain := oci.Descriptor{
		MediaType: oci.MediaTypeImageLayerGzip,
		Digest:    digest.FromBytes(compressed.Bytes()),
		Size:      int64(compressed.Len()),
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	public := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	private := pem.EncodeToMemory(
		&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)},
	)

	encrypt, err := encconfig.EncryptWithJwe([][]byte{public})
	if err != nil {
		t.Fatal(err)
	}

	decrypt, err := encconfig.DecryptWithPrivKeys([][]byte{private}, [][]byte{nil})
	if err != nil {
		t.Fatal(err)
	}

	reader, finalize, err := ocicrypt.EncryptLayer(
		encrypt.EncryptConfig,
		bytes.NewReader(compressed.Bytes()),
		plain,
	)
	if err != nil {
		t.Fatal(err)
	}

	ciphertext, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}

	annotations, err := finalize()
	if err != nil {
		t.Fatal(err)
	}

	return &encryptedFixture{
		plaintext:  compressed.Bytes(),
		ciphertext: ciphertext,
		plain:      plain,
		diffID:     digest.FromBytes(uncompressed.Bytes()),
		keys:       decrypt.DecryptConfig,
		encrypted: oci.Descriptor{
			MediaType:   plain.MediaType + "+encrypted",
			Digest:      digest.FromBytes(ciphertext),
			Size:        int64(len(ciphertext)),
			Annotations: annotations,
		},
	}
}

func corruptCipherOptions(t *testing.T, desc *oci.Descriptor) oci.Descriptor {
	t.Helper()

	blob, err := base64.StdEncoding.DecodeString(desc.Annotations[publicCipherOptions])
	if err != nil {
		t.Fatal(err)
	}

	var options blockcipher.PublicLayerBlockCipherOptions
	if err := json.Unmarshal(blob, &options); err != nil {
		t.Fatal(err)
	}

	options.Hmac[0] ^= 1

	blob, err = json.Marshal(&options)
	if err != nil {
		t.Fatal(err)
	}

	result := *desc
	result.Annotations = maps.Clone(desc.Annotations)
	result.Annotations[publicCipherOptions] = base64.StdEncoding.EncodeToString(blob)

	return result
}

func serveEncryptedFixture(
	t *testing.T,
	fixture *encryptedFixture,
) (registry *httptest.Server, count *atomic.Int32) {
	t.Helper()

	config, configData := fixtureDescriptor(t, oci.MediaTypeImageConfig, &oci.Image{
		RootFS: oci.RootFS{Type: "layers", DiffIDs: []digest.Digest{fixture.diffID}},
	})
	bad := corruptCipherOptions(t, &fixture.encrypted)

	type entry struct {
		desc oci.Descriptor
		body []byte
	}

	objects := map[string]entry{
		"/v2/test/image/blobs/" + config.Digest.String(): {
			desc: config,
			body: configData,
		},
		"/v2/test/image/blobs/" + fixture.plain.Digest.String(): {
			desc: fixture.plain,
			body: fixture.plaintext,
		},
		"/v2/test/image/blobs/" + fixture.encrypted.Digest.String(): {
			desc: fixture.encrypted,
			body: fixture.ciphertext,
		},
	}

	for tag, layer := range map[string]*oci.Descriptor{
		"encrypted": &fixture.encrypted, "plain": &fixture.plain, "invalid": &bad,
	} {
		desc, body := fixtureDescriptor(t, oci.MediaTypeImageManifest, &oci.Manifest{
			Versioned: specs.Versioned{SchemaVersion: 2},
			Config:    config,
			Layers:    []oci.Descriptor{*layer},
		})
		payload := entry{desc: desc, body: body}
		objects["/v2/test/image/manifests/"+tag] = payload
		objects["/v2/test/image/manifests/"+desc.Digest.String()] = payload
	}

	count = new(atomic.Int32)
	registry = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		object, ok := objects[r.URL.Path]
		if !ok {
			http.NotFound(w, r)

			return
		}

		if r.Method == http.MethodGet && object.desc.Digest == fixture.encrypted.Digest {
			count.Add(1)
		}

		serveFixture(t, w, r, &object.desc, object.body)
	}))

	return registry, count
}

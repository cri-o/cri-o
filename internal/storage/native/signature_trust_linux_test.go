package native

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/cyberphone/json-canonicalization/go/src/webpki.org/jsoncanonicalizer"
	digest "github.com/opencontainers/go-digest"
	"github.com/sigstore/fulcio/pkg/certificate"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
)

func TestCosignCertificateAndRekorPolicies(t *testing.T) {
	t.Parallel()

	const (
		repository = "logical.example.test/team/image"
		imageRef   = repository + ":test"
		issuer     = "https://issuer.example.test"
		email      = "builder@example.test"
		hostname   = "signer.example.test"
	)

	now := time.Now()
	signedTime := now.Add(-time.Hour)
	subject := digest.FromString("platform")
	signer := newP256Key(t)
	logKey := newP256Key(t)
	otherLogKey := newP256Key(t)
	trustedLog := publicKeyPEM(t, logKey)
	untrustedLog := publicKeyPEM(t, otherLogKey)

	ca, issuerKey := fixtureCA(t, now)
	liveLeaf := fixtureLeaf(
		t,
		ca,
		issuerKey,
		signer,
		issuer,
		email,
		hostname,
		now.Add(-time.Minute),
		now.Add(time.Hour),
	)
	expiredLeaf := fixtureLeaf(
		t,
		ca,
		issuerKey,
		signer,
		issuer,
		email,
		hostname,
		signedTime.Add(-time.Minute),
		signedTime.Add(time.Minute),
	)

	layer, payload := cosignFixture(t, signer, imageRef, subject)
	set := &signatureSet{
		Repository: repository, Subject: subject,
		Objects: []cosignObject{{Layer: layer, Payload: payload}},
	}
	object := &set.Objects[0]
	pki := map[string]any{
		"pki": map[string]any{
			"caRootsData":     pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}),
			"subjectEmail":    email,
			"subjectHostname": hostname,
		},
	}
	object.Layer.Annotations[cosignCertificate] = string(liveLeaf)

	if err := fixtureSignaturePolicy(
		t,
		pki,
	).verifySignatures(t.Context(), imageRef, set); err != nil {
		t.Fatalf("private PKI rejected a valid certificate and signature: %v", err)
	}

	object.Layer.Annotations[cosignCertificate] = string(expiredLeaf)

	if err := fixtureSignaturePolicy(
		t,
		pki,
	).verifySignatures(t.Context(), imageRef, set); !errors.Is(
		err,
		ErrPolicyDenied,
	) {
		t.Fatalf("private PKI accepted a certificate expired at use: %v", err)
	}

	fulcio := map[string]any{
		"fulcio": map[string]any{
			"caData":       pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}),
			"oidcIssuer":   issuer,
			"subjectEmail": email,
		},
		"rekorPublicKeyDatas": [][]byte{untrustedLog, trustedLog},
	}
	object.Layer.Annotations[cosignBundle] = fixtureRekorEntry(
		t,
		logKey,
		object,
		signedTime,
		expiredLeaf,
	)

	if err := fixtureSignaturePolicy(
		t,
		fulcio,
	).verifySignatures(t.Context(), imageRef, set); err != nil {
		t.Fatalf("Fulcio rejected certificate valid at the trusted Rekor time: %v", err)
	}

	object.Layer.Annotations[cosignBundle] = fixtureRekorEntry(t, logKey, object, now, expiredLeaf)
	if err := fixtureSignaturePolicy(
		t,
		fulcio,
	).verifySignatures(t.Context(), imageRef, set); !errors.Is(
		err,
		ErrPolicyDenied,
	) {
		t.Fatalf("Fulcio accepted a certificate expired at the trusted Rekor time: %v", err)
	}

	object.Layer.Annotations[cosignBundle] = fixtureRekorEntry(
		t,
		logKey,
		object,
		signedTime,
		liveLeaf,
	)

	if err := fixtureSignaturePolicy(
		t,
		fulcio,
	).verifySignatures(t.Context(), imageRef, set); !errors.Is(
		err,
		ErrPolicyDenied,
	) {
		t.Fatalf("Fulcio accepted a SET bound to a different certificate: %v", err)
	}

	object.Layer.Annotations[cosignBundle] = fixtureRekorEntry(
		t,
		otherLogKey,
		object,
		signedTime,
		expiredLeaf,
	)

	fulcio["rekorPublicKeyDatas"] = [][]byte{trustedLog}
	if err := fixtureSignaturePolicy(
		t,
		fulcio,
	).verifySignatures(t.Context(), imageRef, set); !errors.Is(
		err,
		ErrPolicyDenied,
	) {
		t.Fatalf("Fulcio accepted a SET from an untrusted log: %v", err)
	}

	staticPolicy := fixtureSignaturePolicy(t, map[string]any{
		"keyData":            publicKeyPEM(t, signer),
		"rekorPublicKeyData": trustedLog,
	})

	object.Layer.Annotations[cosignBundle] = fixtureRekorEntry(
		t,
		logKey,
		object,
		signedTime,
		publicKeyPEM(t, signer),
	)
	if err := staticPolicy.verifySignatures(t.Context(), imageRef, set); err != nil {
		t.Fatalf("static key with required Rekor proof was rejected: %v", err)
	}

	object.Layer.Annotations[cosignBundle] = fixtureRekorEntryWithLogID(
		t, logKey, object, signedTime, publicKeyPEM(t, signer), "test-log",
	)
	if err := staticPolicy.verifySignatures(t.Context(), imageRef, set); err != nil {
		t.Fatalf(
			"a signed opaque log ID cannot invalidate an otherwise trusted legacy SET: %v",
			err,
		)
	}

	object.Layer.Annotations[cosignBundle] = fixtureRekorEntry(
		t,
		logKey,
		object,
		signedTime,
		trustedLog,
	)

	if err := staticPolicy.verifySignatures(
		t.Context(),
		imageRef,
		set,
	); !errors.Is(
		err,
		ErrPolicyDenied,
	) {
		t.Fatalf("static key policy accepted a SET for a different key: %v", err)
	}
}

func TestCosignPKIVerifiesLegacySignatureAlgorithms(t *testing.T) {
	t.Parallel()

	const (
		repository = "registry.test/test/image"
		ref        = repository + ":tag"
		issuer     = "https://issuer.example.net"
		email      = "release@example.net"
	)

	now := time.Now()
	ca, caKey := fixtureCA(t, now)
	subject := digest.FromString("platform")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})
	policy := fixtureSignaturePolicy(t, map[string]any{
		"pki": map[string]any{"caRootsData": caPEM, "subjectEmail": email},
	})

	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	_, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name string
		key  crypto.Signer
	}{
		{"P-384 with SHA-256", p384},
		{"pure Ed25519", ed},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			layer, payload := cosignFixture(t, test.key, ref, subject)
			layer.Annotations[cosignCertificate] = string(fixtureLeaf(
				t, ca, caKey, test.key, issuer, email, "",
				now.Add(-time.Minute), now.Add(time.Hour),
			))
			set := &signatureSet{
				Repository: repository, Subject: subject,
				Objects: []cosignObject{{Layer: layer, Payload: payload}},
			}

			if err := policy.verifySignatures(t.Context(), ref, set); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func fixtureSignaturePolicy(t *testing.T, fields map[string]any) *Policy {
	t.Helper()

	fields["type"] = sigstoreSigned

	data, err := json.Marshal(map[string]any{"default": []any{fields}})
	if err != nil {
		t.Fatal(err)
	}

	policy, err := parsePolicy(data)
	if err != nil {
		t.Fatal(err)
	}

	return policy
}

func fixtureRekorEntry(
	t *testing.T,
	key *ecdsa.PrivateKey,
	object *cosignObject,
	integrated time.Time,
	signerPEM []byte,
) string {
	t.Helper()

	keyBytes, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	logID := sha256.Sum256(keyBytes)

	return fixtureRekorEntryWithLogID(
		t,
		key,
		object,
		integrated,
		signerPEM,
		hex.EncodeToString(logID[:]),
	)
}

func fixtureRekorEntryWithLogID(
	t *testing.T,
	key *ecdsa.PrivateKey,
	object *cosignObject,
	integrated time.Time,
	signerPEM []byte,
	logID string,
) string {
	t.Helper()

	sig, err := base64.StdEncoding.DecodeString(object.Layer.Annotations[cosignSignature])
	if err != nil {
		t.Fatal(err)
	}

	body, err := json.Marshal(map[string]any{
		"apiVersion": "0.0.1",
		"kind":       "hashedrekord",
		"spec": map[string]any{
			"data": map[string]any{
				"hash": map[string]any{
					"algorithm": "sha256",
					"value":     object.Layer.Digest.Encoded(),
				},
			},
			"signature": map[string]any{
				"content": sig, "publicKey": map[string]any{"content": signerPEM},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	payload, err := json.Marshal(map[string]any{
		"body":           body,
		"integratedTime": integrated.Unix(),
		"logIndex":       0,
		"logID":          logID,
	})
	if err != nil {
		t.Fatal(err)
	}

	payload, err = jsoncanonicalizer.Transform(payload)
	if err != nil {
		t.Fatal(err)
	}

	hash := sha256.Sum256(payload)

	set, err := ecdsa.SignASN1(rand.Reader, key, hash[:])
	if err != nil {
		t.Fatal(err)
	}

	bundle, err := json.Marshal(map[string]any{
		"SignedEntryTimestamp": set,
		"Payload":              json.RawMessage(payload),
	})
	if err != nil {
		t.Fatal(err)
	}

	return string(bundle)
}

func newP256Key(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	return key
}

func publicKeyPEM(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()

	public, err := cryptoutils.MarshalPublicKeyToPEM(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	return public
}

func fixtureCA(t *testing.T, now time.Time) (ca *x509.Certificate, key *ecdsa.PrivateKey) {
	t.Helper()

	key = newP256Key(t)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "cosign test CA"},
		NotBefore:             now.Add(-24 * time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}

	raw, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	ca, err = x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}

	return ca, key
}

func fixtureLeaf(
	t *testing.T,
	ca *x509.Certificate,
	issuerKey *ecdsa.PrivateKey,
	key crypto.Signer,
	issuer, email, hostname string,
	from, until time.Time,
) []byte {
	t.Helper()

	issuerExt, err := asn1.Marshal(issuer)
	if err != nil {
		t.Fatal(err)
	}

	template := &x509.Certificate{
		SerialNumber:   big.NewInt(2),
		Subject:        pkix.Name{CommonName: "cosign test signer"},
		NotBefore:      from,
		NotAfter:       until,
		KeyUsage:       x509.KeyUsageDigitalSignature,
		ExtKeyUsage:    []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		EmailAddresses: []string{email},
		DNSNames:       []string{hostname},
		ExtraExtensions: []pkix.Extension{
			{Id: certificate.OIDIssuerV2, Value: issuerExt},
		},
	}

	raw, err := x509.CreateCertificate(rand.Reader, template, ca, key.Public(), issuerKey)
	if err != nil {
		t.Fatal(err)
	}

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw})
}

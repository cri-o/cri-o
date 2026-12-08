package native

import (
	"bytes"
	"crypto"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"maps"
	"testing"
	"time"

	digest "github.com/opencontainers/go-digest"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
	sigstore "github.com/sigstore/sigstore/pkg/signature"
)

func TestCosignBundlesVerifyWithSigstore(t *testing.T) {
	t.Parallel()

	const (
		image  = "registry.test/image:tag"
		issuer = "https://issuer.example.test"
		email  = "builder@example.test"
	)

	now := time.Now()
	signedTime := now.Add(-time.Hour)
	ca, caKey := fixtureCA(t, now)
	signer := newP256Key(t)
	log := newP256Key(t)
	layer, payload := cosignFixture(t, signer, image, digest.FromString("platform manifest"))

	signed, err := base64.StdEncoding.DecodeString(layer.Annotations[cosignSignature])
	if err != nil {
		t.Fatal(err)
	}

	logKey, err := x509.MarshalPKIXPublicKey(&log.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	logID := sha256.Sum256(logKey)

	policyRoot, err := root.NewTrustedRoot(
		root.TrustedRootMediaType01,
		[]root.CertificateAuthority{&root.FulcioCertificateAuthority{Root: ca}},
		nil,
		nil,
		map[string]*root.TransparencyLog{
			hex.EncodeToString(logID[:]): {
				ID: logID[:], PublicKey: &log.PublicKey, ValidityPeriodStart: ca.NotBefore,
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	keyVerifier, err := sigstore.LoadVerifier(&signer.PublicKey, crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}

	const keyHint = "test key"

	keyTrust := root.NewTrustedPublicKeyMaterialFromMapping(map[string]*root.ExpiringKey{
		keyHint: root.NewExpiringKey(keyVerifier, time.Time{}, time.Time{}),
	})

	identity, err := verify.NewShortCertificateIdentity(issuer, "", email, "")
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name      string
		trusted   root.TrustedMaterial
		options   []verify.VerifierOption
		identity  verify.PolicyOption
		leaf      []byte
		withRekor bool
	}{
		{
			name:     "static key",
			trusted:  keyTrust,
			options:  []verify.VerifierOption{verify.WithNoObserverTimestamps()},
			identity: verify.WithKey(),
		},
		{
			name:    "expired Fulcio certificate valid at the Rekor timestamp",
			trusted: policyRoot,
			options: []verify.VerifierOption{
				verify.WithTransparencyLog(1), verify.WithIntegratedTimestamps(1),
			},
			identity: verify.WithCertificateIdentity(identity),
			leaf: fixtureLeaf(
				t, ca, caKey, signer, issuer, email, "",
				signedTime.Add(-time.Minute), signedTime.Add(time.Minute),
			),
			withRekor: true,
		},
		{
			name:     "private PKI certificate valid at verification time",
			trusted:  policyRoot,
			options:  []verify.VerifierOption{verify.WithCurrentTime()},
			identity: verify.WithCertificateIdentity(identity),
			leaf: fixtureLeaf(
				t, ca, caKey, signer, issuer, email, "",
				now.Add(-time.Minute), now.Add(time.Hour),
			),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			object := &cosignObject{Layer: layer, Payload: payload}
			object.Layer.Annotations = maps.Clone(layer.Annotations)
			material := &protobundle.VerificationMaterial{Content: cosignPublicKeyMaterial(keyHint)}

			var entry *cosignRekorEntry

			if test.leaf != nil {
				block, _ := pem.Decode(test.leaf)

				leaf, err := x509.ParseCertificate(block.Bytes)
				if err != nil {
					t.Fatal(err)
				}

				material.Content = cosignCertificateChain(leaf, nil)

				if test.withRekor {
					logTrust := trustMaterial{data: [][]byte{publicKeyPEM(t, log)}}

					logKeys, err := logTrust.verificationKeys()
					if err != nil {
						t.Fatal(err)
					}

					object.Layer.Annotations[cosignBundle] = fixtureRekorEntry(
						t, log, object, signedTime, test.leaf,
					)

					trust := &signatureTrust{rekor: logKeys}

					entry, err = trust.verifyRekor(t.Context(), object)
					if err != nil {
						t.Fatal(err)
					}
				}
			}

			b, err := cosignSignatureBundle(payload, signed, material, entry.bundleEntry())
			if err != nil {
				t.Fatal(err)
			}

			verifier, err := verify.NewVerifier(test.trusted, test.options...)
			if err != nil {
				t.Fatal(err)
			}

			policy := verify.NewPolicy(verify.WithArtifact(bytes.NewReader(payload)), test.identity)
			if _, err := verifier.Verify(b, policy); err != nil {
				t.Fatalf("Sigstore rejected the converted Cosign signature: %v", err)
			}

			tampered := verify.NewPolicy(
				verify.WithArtifact(bytes.NewReader([]byte("tampered payload"))),
				test.identity,
			)
			if _, err := verifier.Verify(b, tampered); err == nil {
				t.Fatal("Sigstore accepted a different simple-signing payload")
			}
		})
	}
}

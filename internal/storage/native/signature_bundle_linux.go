package native

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"io"
	"time"

	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
	sigstore "github.com/sigstore/sigstore/pkg/signature"
)

const cosignBundleMediaType = "application/vnd.dev.sigstore.bundle+json;version=0.1"

func cosignPublicKeyMaterial(hint string) *protobundle.VerificationMaterial_PublicKey {
	return &protobundle.VerificationMaterial_PublicKey{
		PublicKey: &protocommon.PublicKeyIdentifier{Hint: hint},
	}
}

func cosignCertificateChain(
	leaf *x509.Certificate,
	chain []*x509.Certificate,
) *protobundle.VerificationMaterial_X509CertificateChain {
	certificates := make([]*protocommon.X509Certificate, 0, len(chain)+1)
	certificates = append(certificates, &protocommon.X509Certificate{RawBytes: leaf.Raw})

	for _, cert := range chain {
		certificates = append(certificates, &protocommon.X509Certificate{RawBytes: cert.Raw})
	}

	return &protobundle.VerificationMaterial_X509CertificateChain{
		X509CertificateChain: &protocommon.X509CertificateChain{Certificates: certificates},
	}
}

// A Cosign simple-signing signature authenticates the complete JSON payload.
// Its message digest differs from the image digest that the payload names.
func cosignSignatureBundle(
	payload, signature []byte,
	material *protobundle.VerificationMaterial,
	entry *protorekor.TransparencyLogEntry,
) (*bundle.Bundle, error) {
	if entry != nil {
		material.TlogEntries = []*protorekor.TransparencyLogEntry{entry}
	}

	messageDigest := sha256.Sum256(payload)

	return bundle.NewBundle(&protobundle.Bundle{
		MediaType:            cosignBundleMediaType,
		VerificationMaterial: material,
		Content: &protobundle.Bundle_MessageSignature{
			MessageSignature: &protocommon.MessageSignature{
				MessageDigest: &protocommon.HashOutput{
					Algorithm: protocommon.HashAlgorithm_SHA2_256,
					Digest:    messageDigest[:],
				},
				Signature: signature,
			},
		},
	})
}

// Signature verification uses the previously selected policy key, including
// a verified certificate's public key. Sigstore-go's automatic certificate
// algorithm selection can use a different digest or Ed25519 variant than
// legacy Cosign. The trust and certificate policy are verified separately.
func verifyCosignBundleSignature(
	b *bundle.Bundle,
	hint string,
	signatureVerifier sigstore.Verifier,
	payload []byte,
) error {
	content, err := b.SignatureContent()
	if err != nil {
		return err
	}

	verification := b
	if b.VerificationMaterial.GetPublicKey() == nil {
		verification = &bundle.Bundle{Bundle: &protobundle.Bundle{
			VerificationMaterial: &protobundle.VerificationMaterial{
				Content: cosignPublicKeyMaterial(hint),
			},
		}}
	}

	key, err := verification.VerificationContent()
	if err != nil {
		return err
	}

	trusted := root.NewTrustedPublicKeyMaterialFromMapping(map[string]*root.ExpiringKey{
		hint: root.NewExpiringKey(signatureVerifier, time.Time{}, time.Time{}),
	})

	return verify.VerifySignatureWithArtifacts(
		content,
		key,
		trusted,
		[]io.Reader{bytes.NewReader(payload)},
	)
}

type cosignRekorEntry struct {
	body      []byte
	timestamp []byte
	logID     string
	index     int64
	time      time.Time
}

func (e *cosignRekorEntry) bundleEntry() *protorekor.TransparencyLogEntry {
	if e == nil {
		return nil
	}

	logID, err := hex.DecodeString(e.logID)
	// Legacy SET verification accepts signed opaque log IDs. A bundle only
	// represents canonical hex IDs. The original signed SET was verified
	// before conversion in either case.
	if err != nil || hex.EncodeToString(logID) != e.logID {
		return nil
	}

	return &protorekor.TransparencyLogEntry{
		LogId:             &protocommon.LogId{KeyId: logID},
		LogIndex:          e.index,
		IntegratedTime:    e.time.Unix(),
		KindVersion:       &protorekor.KindVersion{Kind: "hashedrekord", Version: "0.0.1"},
		CanonicalizedBody: e.body,
		InclusionPromise:  &protorekor.InclusionPromise{SignedEntryTimestamp: e.timestamp},
	}
}

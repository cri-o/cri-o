package native

import (
	"bytes"
	"context"
	"crypto"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/cyberphone/json-canonicalization/go/src/webpki.org/jsoncanonicalizer"
	"github.com/sigstore/fulcio/pkg/certificate"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	sigstore "github.com/sigstore/sigstore/pkg/signature"
	"github.com/sigstore/sigstore/pkg/signature/options"
)

const (
	cosignBundle      = "dev.sigstore.cosign/bundle"
	cosignCertificate = "dev.sigstore.cosign/certificate"
	cosignChain       = "dev.sigstore.cosign/chain"
)

type trustMaterial struct {
	paths []string
	data  [][]byte
}

type certificateRequirement struct {
	roots         trustMaterial
	intermediates trustMaterial
	issuer        string
	email         string
	hostname      string
	fulcio        bool
}

type verificationKey struct {
	verifier sigstore.Verifier
	der      []byte
}

type signatureTrust struct {
	keys          []verificationKey
	rekor         []verificationKey
	certificate   *certificateRequirement
	roots         *x509.CertPool
	intermediates *x509.CertPool
}

func parseCertificateRequirement(
	raw json.RawMessage,
	fulcio bool,
) (*certificateRequirement, error) {
	fields, err := policyObject(raw)
	if err != nil {
		return nil, err
	}

	config := &certificateRequirement{fulcio: fulcio}

	allowed := []string{"subjectEmail"}
	if fulcio {
		allowed = append(allowed, "caPath", "caData", "oidcIssuer")
	} else {
		allowed = append(
			allowed,
			"caRootsPath",
			"caRootsData",
			"caIntermediatesPath",
			"caIntermediatesData",
			"subjectHostname",
		)
	}

	for field := range fields {
		if !slices.Contains(allowed, field) {
			return nil, fmt.Errorf("unknown certificate requirement field %q", field)
		}
	}

	for _, field := range []struct {
		name string
		dest *string
	}{
		{"subjectEmail", &config.email},
		{"subjectHostname", &config.hostname},
		{"oidcIssuer", &config.issuer},
	} {
		if data, ok := fields[field.name]; ok {
			if err := json.Unmarshal(data, field.dest); err != nil {
				return nil, err
			}
		}
	}

	if fulcio {
		if config.issuer == "" || config.email == "" {
			return nil, errors.New("missing oidcIssuer or subjectEmail for Fulcio")
		}

		config.roots, err = parseCertificateMaterial(fields, "ca", true)
		if err != nil {
			return nil, err
		}
	} else {
		if config.email == "" && config.hostname == "" {
			return nil, errors.New("private PKI requires subjectEmail or subjectHostname")
		}

		config.roots, err = parseCertificateMaterial(fields, "caRoots", true)
		if err != nil {
			return nil, err
		}

		config.intermediates, err = parseCertificateMaterial(fields, "caIntermediates", false)
		if err != nil {
			return nil, err
		}
	}

	return config, nil
}

func parseCertificateMaterial(
	fields map[string]json.RawMessage,
	prefix string,
	required bool,
) (trustMaterial, error) {
	pathField := prefix + "Path"
	dataField := prefix + "Data"
	_, hasPath := fields[pathField]
	_, hasData := fields[dataField]

	switch {
	case hasPath && hasData, required && !hasPath && !hasData:
		return trustMaterial{}, fmt.Errorf("specify exactly one of %s and %s", pathField, dataField)
	case hasPath:
		paths, err := decodeTrustPaths(pathField, fields[pathField])

		return trustMaterial{paths: paths}, err
	case hasData:
		data, err := decodeTrustData(dataField, fields[dataField])

		return trustMaterial{data: data}, err
	default:
		return trustMaterial{}, nil
	}
}

func (s *signatureRequirement) prepareTrust() (*signatureTrust, error) {
	keys, err := s.keys.verificationKeys()
	if err != nil {
		return nil, fmt.Errorf("load cosign signing keys: %w", err)
	}

	rekor, err := s.rekor.verificationKeys()
	if err != nil {
		return nil, fmt.Errorf("load Rekor keys: %w", err)
	}

	trust := &signatureTrust{keys: keys, rekor: rekor, certificate: s.certificate}
	if s.certificate != nil {
		trust.roots, err = s.certificate.roots.certPool()
		if err != nil {
			return nil, fmt.Errorf("load cosign CA roots: %w", err)
		}

		trust.intermediates, err = s.certificate.intermediates.certPool()
		if err != nil {
			return nil, fmt.Errorf("load cosign intermediate CAs: %w", err)
		}
	}

	return trust, nil
}

func (m trustMaterial) contents() ([][]byte, error) {
	data := make([][]byte, 0, len(m.paths)+len(m.data))
	data = append(data, m.data...)

	for _, path := range m.paths {
		contents, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read trust material %q: %w", path, err)
		}

		data = append(data, contents)
	}

	return data, nil
}

func (m trustMaterial) verificationKeys() ([]verificationKey, error) {
	contents, err := m.contents()
	if err != nil {
		return nil, err
	}

	keys := make([]verificationKey, 0, len(contents))

	for _, raw := range contents {
		key, err := cryptoutils.UnmarshalPEMToPublicKey(raw)
		if err != nil {
			return nil, err
		}

		parsed, err := sigstore.LoadVerifier(key, crypto.SHA256)
		if err != nil {
			return nil, err
		}

		der, err := x509.MarshalPKIXPublicKey(key)
		if err != nil {
			return nil, err
		}

		keys = append(keys, verificationKey{verifier: parsed, der: der})
	}

	return keys, nil
}

func (m trustMaterial) certPool() (*x509.CertPool, error) {
	contents, err := m.contents()
	if err != nil {
		return nil, err
	}

	pool := x509.NewCertPool()

	for _, raw := range contents {
		if err := addCertificates(pool, raw); err != nil {
			return nil, err
		}
	}

	return pool, nil
}

func addCertificates(pool *x509.CertPool, raw []byte) error {
	certs, err := cryptoutils.UnmarshalCertificatesFromPEM(raw)
	if err != nil {
		return err
	}

	if len(certs) == 0 {
		return errors.New("certificate trust material contains no certificates")
	}

	for _, cert := range certs {
		pool.AddCert(cert)
	}

	return nil
}

func (t *signatureTrust) verify(ctx context.Context, object *cosignObject, signature []byte) error {
	if t.certificate != nil {
		return t.verifyCertificate(ctx, object, signature)
	}

	var entry *cosignRekorEntry

	if len(t.rekor) != 0 {
		var err error

		entry, err = t.verifyRekor(ctx, object)
		if err != nil {
			return err
		}
	}

	for _, key := range t.keys {
		if entry != nil {
			if err := verifyRekorBody(
				entry.body,
				object.Payload,
				signature,
				key.der,
				"PUBLIC KEY",
			); err != nil {
				continue
			}
		}

		hash := sha256.Sum256(key.der)
		hint := hex.EncodeToString(hash[:])
		material := &protobundle.VerificationMaterial{Content: cosignPublicKeyMaterial(hint)}

		b, err := cosignSignatureBundle(object.Payload, signature, material, entry.bundleEntry())
		if err != nil {
			continue
		}

		if err := verifyCosignBundleSignature(b, hint, key.verifier, object.Payload); err == nil {
			return nil
		}
	}

	return errors.New("signature does not match configured public keys and log policy")
}

func (t *signatureTrust) verifyCertificate(
	ctx context.Context,
	object *cosignObject,
	signature []byte,
) error {
	annotations := object.Layer.Annotations

	certs, err := cryptoutils.UnmarshalCertificatesFromPEM([]byte(annotations[cosignCertificate]))
	if err != nil || len(certs) != 1 {
		return errors.New("cosign signature requires exactly one leaf certificate")
	}

	leaf := certs[0]
	validationTime := time.Now()

	var entry *cosignRekorEntry

	if t.certificate.fulcio {
		entry, err = t.verifyRekor(ctx, object)
		if err != nil {
			return err
		}

		if err := verifyRekorBody(
			entry.body,
			object.Payload,
			signature,
			leaf.Raw,
			"CERTIFICATE",
		); err != nil {
			return err
		}

		validationTime = entry.time

		issuer, err := fulcioIssuer(leaf)
		if err != nil || issuer != t.certificate.issuer {
			return errors.New("certificate issuer does not match the Fulcio policy")
		}
	}

	intermediates := t.intermediates.Clone()

	var chain []*x509.Certificate

	if encoded := annotations[cosignChain]; encoded != "" {
		chain, err = cryptoutils.UnmarshalCertificatesFromPEM([]byte(encoded))
		if err != nil {
			return fmt.Errorf("parse cosign certificate chain: %w", err)
		}

		if len(chain) == 0 {
			return errors.New("cosign certificate chain contains no certificates")
		}

		for _, cert := range chain {
			intermediates.AddCert(cert)
		}
	}

	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:         t.roots,
		Intermediates: intermediates,
		CurrentTime:   validationTime,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
	}); err != nil {
		return fmt.Errorf("verify cosign leaf certificate: %w", err)
	}

	if email := t.certificate.email; email != "" && !slices.Contains(leaf.EmailAddresses, email) {
		return errors.New("cosign certificate email does not match the policy")
	}

	if host := t.certificate.hostname; host != "" {
		if err := leaf.VerifyHostname(host); err != nil {
			return fmt.Errorf("verify cosign certificate hostname: %w", err)
		}
	}

	verifier, err := sigstore.LoadVerifier(leaf.PublicKey, crypto.SHA256)
	if err != nil {
		return err
	}

	material := &protobundle.VerificationMaterial{Content: cosignCertificateChain(leaf, chain)}

	b, err := cosignSignatureBundle(object.Payload, signature, material, entry.bundleEntry())
	if err != nil {
		return err
	}

	hash := sha256.Sum256(leaf.Raw)

	return verifyCosignBundleSignature(b, hex.EncodeToString(hash[:]), verifier, object.Payload)
}

func fulcioIssuer(cert *x509.Certificate) (string, error) {
	var legacy, modern string

	var hasLegacy, hasModern bool

	for _, ext := range cert.Extensions {
		switch {
		case ext.Id.Equal(certificate.OIDIssuer): //nolint:staticcheck // Existing certificates can use the original issuer extension.
			legacy = string(ext.Value)
			hasLegacy = true
		case ext.Id.Equal(certificate.OIDIssuerV2):
			rest, err := asn1.Unmarshal(ext.Value, &modern)
			if err != nil || len(rest) != 0 {
				return "", errors.New("invalid Fulcio issuer extension")
			}

			hasModern = true
		}
	}

	if hasLegacy && hasModern && legacy != modern {
		return "", errors.New("conflicting Fulcio issuer extensions")
	}

	if hasModern {
		return modern, nil
	}

	if legacy == "" {
		return "", errors.New("missing Fulcio issuer extension")
	}

	return legacy, nil
}

func (k verificationKey) verifies(ctx context.Context, message, signature []byte) bool {
	return k.verifier.VerifySignature(
		bytes.NewReader(signature), bytes.NewReader(message), options.WithContext(ctx),
	) == nil
}

func (t *signatureTrust) verifyRekor(
	ctx context.Context,
	object *cosignObject,
) (*cosignRekorEntry, error) {
	fields, err := policyObject([]byte(object.Layer.Annotations[cosignBundle]))
	if err != nil || len(fields) != 2 {
		return nil, errors.New("invalid or missing cosign Rekor entry")
	}

	var timestamp []byte
	if err := json.Unmarshal(fields["SignedEntryTimestamp"], &timestamp); err != nil {
		return nil, err
	}

	if _, err := policyObject(fields["Payload"]); err != nil {
		return nil, err
	}

	payload, err := jsoncanonicalizer.Transform(fields["Payload"])
	if err != nil {
		return nil, err
	}

	valid := slices.ContainsFunc(t.rekor, func(key verificationKey) bool {
		return key.verifies(ctx, payload, timestamp)
	})
	if !valid {
		return nil, errors.New("untrusted Rekor signed entry timestamp")
	}

	entry, err := parseRekorPayload(payload)
	if err != nil {
		return nil, err
	}

	entry.timestamp = timestamp

	return entry, nil
}

func parseRekorPayload(data []byte) (*cosignRekorEntry, error) {
	fields, err := policyObject(data)
	if err != nil || len(fields) != 4 {
		return nil, errors.New("invalid Rekor timestamp payload")
	}

	var body []byte
	if err := json.Unmarshal(fields["body"], &body); err != nil {
		return nil, err
	}

	var integrated, index int64
	if err := json.Unmarshal(fields["integratedTime"], &integrated); err != nil || integrated <= 0 {
		return nil, errors.New("invalid Rekor integrated time")
	}

	if err := json.Unmarshal(fields["logIndex"], &index); err != nil || index < 0 {
		return nil, errors.New("invalid Rekor log index")
	}

	var id string
	if err := json.Unmarshal(fields["logID"], &id); err != nil || id == "" {
		return nil, errors.New("invalid Rekor log identifier")
	}

	return &cosignRekorEntry{
		body:  body,
		logID: id,
		index: index,
		time:  time.Unix(integrated, 0),
	}, nil
}

func verifyRekorBody(body, payload, signature, identityDER []byte, identityType string) error {
	var rekor struct {
		Kind       string `json:"kind"`
		APIVersion string `json:"apiVersion"`
		Spec       struct {
			Data struct {
				Hash struct {
					Algorithm string `json:"algorithm"`
					Value     string `json:"value"`
				} `json:"hash"`
			} `json:"data"`
			Signature struct {
				Content   []byte `json:"content"`
				PublicKey struct {
					Content []byte `json:"content"`
				} `json:"publicKey"`
			} `json:"signature"`
		} `json:"spec"`
	}

	if err := json.Unmarshal(body, &rekor); err != nil {
		return err
	}

	if rekor.Kind != "hashedrekord" || rekor.APIVersion != "0.0.1" {
		return errors.New("unsupported Rekor entry format")
	}

	hash := rekor.Spec.Data.Hash
	expected := sha256.Sum256(payload)

	logged, err := hex.DecodeString(hash.Value)
	if err != nil || hash.Algorithm != "sha256" || !bytes.Equal(logged, expected[:]) {
		return errors.New("cosign payload does not match the Rekor entry")
	}

	signed := rekor.Spec.Signature
	if !bytes.Equal(signed.Content, signature) {
		return errors.New("cosign signature does not match the Rekor entry")
	}

	block, rest := pem.Decode(signed.PublicKey.Content)
	if block == nil || len(bytes.TrimSpace(rest)) != 0 || block.Type != identityType ||
		!bytes.Equal(block.Bytes, identityDER) {
		return errors.New("signing key or certificate does not match the Rekor entry")
	}

	return nil
}

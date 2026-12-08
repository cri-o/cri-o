package native

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/distribution/reference"
	digest "github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote"
)

const (
	signatureMediaType = "application/vnd.dev.cosign.simplesigning.v1+json"
	cosignSignature    = "dev.cosignproject.cosign/signature"
	signatureSetDigest = "io.cri-o.native.signature-set"
	signatureSetSize   = "io.cri-o.native.signature-set-size"
)

type signatureRequirement struct {
	keys        trustMaterial
	rekor       trustMaterial
	identity    signatureIdentity
	certificate *certificateRequirement
}

type signatureIdentity struct {
	kind, target, prefix, signedPrefix string
}

type signatureSet struct {
	Repository string         `json:"repository"`
	Subject    digest.Digest  `json:"subject"`
	Attachment oci.Descriptor `json:"attachment"`
	Objects    []cosignObject `json:"objects"`
}

type cosignObject struct {
	Layer   oci.Descriptor `json:"layer"`
	Payload []byte         `json:"payload"`
}

type layoutImage struct {
	desc       *oci.Descriptor
	repository string
	refs       []string
}

type signatureImportKey struct {
	repository string
	subject    digest.Digest
}

func importLayoutReferences(
	index *oci.Index, repository string, fetch blobSource,
) (images []layoutImage, attachments map[signatureImportKey]*oci.Descriptor, retErr error) {
	images = make([]layoutImage, 0, len(index.Manifests))
	attachments = make(map[signatureImportKey]*oci.Descriptor)

	for i := range index.Manifests {
		desc := &index.Manifests[i]
		// Only the local store may point at persisted signature sets.
		delete(desc.Annotations, signatureSetDigest)
		delete(desc.Annotations, signatureSetSize)

		refs, err := importReferences(desc, repository)
		if err != nil {
			return nil, nil, err
		}

		ref, err := reference.ParseNamed(refs[0])
		if err != nil {
			return nil, nil, err
		}

		if subject := cosignAttachmentSubject(
			ref,
		); subject != "" &&
			desc.MediaType == oci.MediaTypeImageManifest {
			var manifest oci.Manifest
			if _, err := readMetadata(fetch, desc, &manifest); err != nil {
				return nil, nil, err
			}

			if !slices.ContainsFunc(manifest.Layers, func(layer oci.Descriptor) bool {
				return layer.MediaType == signatureMediaType
			}) {
				images = append(images, layoutImage{desc: desc, repository: ref.Name(), refs: refs})

				continue
			}

			key := signatureImportKey{repository: ref.Name(), subject: subject}
			if other := attachments[key]; other != nil && other.Digest != desc.Digest {
				return nil, nil, fmt.Errorf(
					"conflicting cosign signature attachments for %s",
					refs[0],
				)
			}

			attachments[key] = desc

			continue
		}

		images = append(images, layoutImage{desc: desc, repository: ref.Name(), refs: refs})
	}

	return images, attachments, nil
}

func cosignAttachmentSubject(ref reference.Named) digest.Digest {
	tagged, ok := ref.(reference.NamedTagged)
	if !ok {
		return ""
	}

	tag, ok := strings.CutSuffix(tagged.Tag(), ".sig")
	if !ok {
		return ""
	}

	id := digest.Digest(strings.Replace(tag, "-", ":", 1))
	if err := validateDigest(id); err != nil {
		return ""
	}

	return id
}

func importLayoutSignatures(
	ctx context.Context,
	fetch blobSource,
	key signatureImportKey,
	attachment *oci.Descriptor,
) (*signatureSet, error) {
	if attachment.MediaType != oci.MediaTypeImageManifest {
		return nil, fmt.Errorf("unsupported cosign attachment media type %q", attachment.MediaType)
	}

	var manifest oci.Manifest
	if _, err := readMetadata(fetch, attachment, &manifest); err != nil {
		return nil, err
	}

	set := &signatureSet{
		Repository: key.repository,
		Subject:    key.subject,
		Attachment: *attachment,
	}

	return readSignaturePayloads(ctx, fetch, set, &manifest)
}

func parseSignatureRequirement(fields map[string]json.RawMessage) (*signatureRequirement, error) {
	requirement := new(signatureRequirement)

	var sources, rekorSources int

	for field, raw := range fields {
		switch field {
		case "type", "signedIdentity":
		case "keyPath", "keyPaths":
			paths, err := decodeTrustPaths(field, raw)
			if err != nil {
				return nil, err
			}

			requirement.keys.paths = paths
			sources++
		case "keyData", "keyDatas":
			data, err := decodeTrustData(field, raw)
			if err != nil {
				return nil, err
			}

			requirement.keys.data = data
			sources++
		case "fulcio", "pki":
			cert, err := parseCertificateRequirement(raw, field == "fulcio")
			if err != nil {
				return nil, err
			}

			requirement.certificate = cert
			sources++
		case "rekorPublicKeyPath", "rekorPublicKeyPaths":
			paths, err := decodeTrustPaths(field, raw)
			if err != nil {
				return nil, err
			}

			requirement.rekor.paths = paths
			rekorSources++
		case "rekorPublicKeyData", "rekorPublicKeyDatas":
			data, err := decodeTrustData(field, raw)
			if err != nil {
				return nil, err
			}

			requirement.rekor.data = data
			rekorSources++
		default:
			return nil, fmt.Errorf("unknown sigstoreSigned field %q", field)
		}
	}

	if sources != 1 || rekorSources > 1 {
		return nil, errors.New(
			"sigstoreSigned requires exactly one trust source and at most one Rekor key source",
		)
	}

	if requirement.certificate != nil && requirement.certificate.fulcio != (rekorSources == 1) {
		return nil, errors.New(
			"invalid certificate policy: Fulcio requires a Rekor key and private PKI does not accept one",
		)
	}

	identity, err := parseSignatureIdentity(fields["signedIdentity"])
	if err != nil {
		return nil, err
	}

	requirement.identity = identity

	return requirement, nil
}

func decodeTrustPaths(field string, raw json.RawMessage) ([]string, error) {
	var paths []string

	if strings.HasSuffix(field, "Paths") {
		if err := json.Unmarshal(raw, &paths); err != nil {
			return nil, err
		}
	} else {
		var path string
		if err := json.Unmarshal(raw, &path); err != nil {
			return nil, err
		}

		paths = []string{path}
	}

	if len(paths) == 0 {
		return nil, fmt.Errorf("%s must contain a trust key path", field)
	}

	if slices.Contains(paths, "") {
		return nil, fmt.Errorf("%s contains an empty trust key path", field)
	}

	return paths, nil
}

func decodeTrustData(field string, raw json.RawMessage) ([][]byte, error) {
	var data [][]byte

	if strings.HasSuffix(field, "Datas") {
		if err := json.Unmarshal(raw, &data); err != nil {
			return nil, err
		}
	} else {
		var key []byte
		if err := json.Unmarshal(raw, &key); err != nil {
			return nil, err
		}

		data = [][]byte{key}
	}

	if len(data) == 0 {
		return nil, fmt.Errorf("%s must contain trust key data", field)
	}

	for _, key := range data {
		if len(key) == 0 {
			return nil, fmt.Errorf("%s contains empty trust key data", field)
		}
	}

	return data, nil
}

func parseSignatureIdentity(raw json.RawMessage) (signatureIdentity, error) {
	const defaultMatch = "matchRepoDigestOrExact"

	if raw == nil {
		return signatureIdentity{kind: defaultMatch}, nil
	}

	fields, err := policyObject(raw)
	if err != nil {
		return signatureIdentity{}, err
	}

	values := make(map[string]string, len(fields))

	for field, data := range fields {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return signatureIdentity{}, err
		}

		values[field] = value
	}

	kind := values["type"]
	identity := signatureIdentity{kind: kind}

	switch kind {
	case defaultMatch, "matchExact", "matchRepository":
		if len(values) != 1 {
			return signatureIdentity{}, fmt.Errorf("unexpected fields for signedIdentity %s", kind)
		}
	case "exactReference", "exactRepository":
		field := "dockerReference"
		if kind == "exactRepository" {
			field = "dockerRepository"
		}

		target, err := reference.ParseNormalizedNamed(values[field])
		if err != nil || len(values) != 2 ||
			(kind == "exactReference" && reference.IsNameOnly(target)) {
			return signatureIdentity{}, fmt.Errorf("invalid signedIdentity %s %s", kind, field)
		}

		identity.target = target.String()
		if kind == "exactRepository" {
			identity.target = target.Name()
		}
	case "remapIdentity":
		if len(values) != 3 || !validRegistryLocation(values["prefix"]) ||
			!validRegistryLocation(values["signedPrefix"]) {
			return signatureIdentity{}, errors.New("invalid remapIdentity prefix")
		}

		identity.prefix, identity.signedPrefix = values["prefix"], values["signedPrefix"]
	default:
		return signatureIdentity{}, fmt.Errorf("unsupported signedIdentity %q", kind)
	}

	return identity, nil
}

func (i signatureIdentity) matches(intended reference.Named, signed string) bool {
	signer, err := reference.ParseNormalizedNamed(signed)
	if err != nil {
		return false
	}

	switch i.kind {
	case "matchExact":
		return !reference.IsNameOnly(signer) && signer.String() == intended.String()
	case "matchRepository":
		return signer.Name() == intended.Name()
	case "exactReference":
		return !reference.IsNameOnly(signer) && signer.String() == i.target
	case "exactRepository":
		return signer.Name() == i.target
	case "remapIdentity":
		name := intended.Name()
		if name == i.prefix || strings.HasPrefix(name, i.prefix+"/") {
			intended, err = reference.ParseNamed(i.signedPrefix + intended.String()[len(i.prefix):])
			if err != nil {
				return false
			}
		}
	}

	if reference.IsNameOnly(signer) {
		return false
	}

	if _, tagged := intended.(reference.NamedTagged); tagged {
		return signer.String() == intended.String()
	}

	return signer.Name() == intended.Name()
}

func (p *Policy) verifySignatures(ctx context.Context, ref string, set *signatureSet) error {
	if err := p.CheckReference(ref); err != nil {
		return err
	}

	reqs, err := p.requirementsForReference(ref)
	if err != nil {
		return err
	}

	for _, req := range reqs {
		if req.kind == sigstoreSigned {
			if err := req.sigstore.verify(ctx, ref, set); err != nil {
				return fmt.Errorf("%w: %w", ErrPolicyDenied, err)
			}
		}
	}

	return nil
}

func (s *signatureRequirement) verify(ctx context.Context, ref string, set *signatureSet) error {
	if set == nil || len(set.Objects) == 0 {
		return errors.New("no cosign signatures were found for the selected image manifest")
	}

	intended, err := reference.ParseNamed(ref)
	if err != nil {
		return err
	}

	intended = reference.TagNameOnly(intended)
	if intended.Name() != set.Repository {
		return errors.New("stored cosign signatures belong to a different repository")
	}

	trust, err := s.prepareTrust()
	if err != nil {
		return err
	}

	for i := range set.Objects {
		if err := ctx.Err(); err != nil {
			return err
		}

		if s.verifyObject(ctx, &set.Objects[i], intended, set.Subject, trust) {
			return nil
		}
	}

	return errors.New(
		"no cosign signature matched the trusted keys, reference and platform manifest",
	)
}

func (s *signatureRequirement) verifyObject(
	ctx context.Context,
	object *cosignObject,
	intended reference.Named,
	expected digest.Digest,
	trust *signatureTrust,
) bool {
	if object.Layer.MediaType != signatureMediaType ||
		int64(len(object.Payload)) != object.Layer.Size ||
		digest.FromBytes(object.Payload) != object.Layer.Digest {
		return false
	}

	encoded := object.Layer.Annotations[cosignSignature]

	signature, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(signature) == 0 {
		return false
	}

	identity, subject, err := cosignPayload(object.Payload)
	if err != nil || subject != expected || !s.identity.matches(intended, identity) {
		return false
	}

	return trust.verify(ctx, object, signature) == nil
}

func cosignPayload(payload []byte) (string, digest.Digest, error) {
	object, err := policyObject(payload)
	if err != nil {
		return "", "", err
	}

	optional, hasOptional := object["optional"]
	if len(object) != 2 || !hasOptional {
		return "", "", errors.New("invalid cosign payload fields")
	}

	if !bytes.Equal(optional, []byte("null")) {
		if err := validateCosignOptional(optional); err != nil {
			return "", "", err
		}
	}

	critical, err := policyObject(object["critical"])
	if err != nil {
		return "", "", err
	}

	var kind string
	if err := json.Unmarshal(critical["type"], &kind); err != nil ||
		kind != "cosign container image signature" || len(critical) != 3 {
		return "", "", errors.New("invalid cosign critical payload")
	}

	image, err := policyObject(critical["image"])
	if err != nil || len(image) != 1 {
		return "", "", errors.New("invalid cosign image payload")
	}

	identity, err := policyObject(critical["identity"])
	if err != nil || len(identity) != 1 {
		return "", "", errors.New("invalid cosign identity payload")
	}

	var ref string
	if err := json.Unmarshal(identity["docker-reference"], &ref); err != nil {
		return "", "", err
	}

	var subject digest.Digest
	if err := json.Unmarshal(image["docker-manifest-digest"], &subject); err != nil {
		return "", "", err
	}

	return ref, subject, validateDigest(subject)
}

func validateCosignOptional(raw json.RawMessage) error {
	fields, err := policyObject(raw)
	if err != nil {
		return err
	}

	if value, ok := fields["creator"]; ok {
		var creator string
		if err := json.Unmarshal(value, &creator); err != nil {
			return fmt.Errorf("invalid cosign creator: %w", err)
		}
	}

	if value, ok := fields["timestamp"]; ok {
		var timestamp float64
		if err := json.Unmarshal(
			value,
			&timestamp,
		); err != nil ||
			float64(int64(timestamp)) != timestamp {
			return errors.New("invalid cosign timestamp")
		}
	}

	return nil
}

func fetchSignatures(
	ctx context.Context,
	repo *remote.Repository,
	repository string,
	subject digest.Digest,
) (*signatureSet, error) {
	tag := strings.Replace(subject.String(), ":", "-", 1) + ".sig"

	desc, body, err := repo.FetchReference(ctx, tag)
	if errors.Is(err, errdef.ErrNotFound) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	defer body.Close()

	if desc.MediaType != oci.MediaTypeImageManifest {
		return nil, fmt.Errorf("unsupported cosign attachment media type %q", desc.MediaType)
	}

	fetch := func(*oci.Descriptor) (io.ReadCloser, error) { return io.NopCloser(body), nil }

	var manifest oci.Manifest
	if _, err := readMetadata(fetch, &desc, &manifest); err != nil {
		return nil, err
	}

	set := &signatureSet{
		Repository: repository,
		Subject:    subject,
		Attachment: desc,
	}

	return readSignaturePayloads(ctx, remoteBlobSource(ctx, repo), set, &manifest)
}

func readSignaturePayloads(
	ctx context.Context,
	fetch blobSource,
	set *signatureSet,
	manifest *oci.Manifest,
) (*signatureSet, error) {
	if manifest.SchemaVersion != 2 {
		return nil, errors.New("invalid cosign attachment manifest")
	}

	if manifest.Subject != nil && manifest.Subject.Digest != set.Subject {
		return nil, errors.New("cosign attachment references a different subject")
	}

	emptySet, err := json.Marshal(set)
	if err != nil {
		return nil, err
	}

	limit := int64(maxMetadataSize - len(emptySet))

	var failures []error

	for i := range manifest.Layers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		layer := &manifest.Layers[i]
		if layer.MediaType != signatureMediaType {
			continue
		}

		if layer.Size < 0 || layer.Size > maxMetadataSize {
			failures = append(failures, errors.New("invalid cosign signature layer size"))

			continue
		}

		descriptor, err := json.Marshal(layer)
		if err != nil {
			return nil, err
		}

		const framing = int64(len(`{"layer":,"payload":""},`))

		encodedPayload := base64.StdEncoding.EncodedLen(int(layer.Size))

		encodedSize := framing + int64(len(descriptor)+encodedPayload)
		if encodedSize > limit {
			failures = append(
				failures,
				errors.New("cosign signature payloads exceed the collection size limit"),
			)

			continue
		}

		var raw json.RawMessage

		payload, err := readMetadata(fetch, layer, &raw)
		if err != nil {
			failures = append(failures, err)

			continue
		}

		set.Objects = append(set.Objects, cosignObject{Layer: *layer, Payload: payload})
		limit -= encodedSize
	}

	if len(set.Objects) == 0 && len(failures) > 0 {
		return nil, errors.Join(failures...)
	}

	return set, nil
}

func storeSignatures(staging *os.Root, desc *oci.Descriptor, set *signatureSet) error {
	data, err := encodeSignatureEvidence(desc, set)
	if err != nil || len(data) == 0 {
		return err
	}

	id := digest.Digest(desc.Annotations[signatureSetDigest])

	path := filepath.Join("store", blobPath(id))
	if err := staging.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	return staging.WriteFile(path, data, 0o600)
}

func encodeSignatureEvidence(desc *oci.Descriptor, set *signatureSet) ([]byte, error) {
	if set == nil || len(set.Objects) == 0 {
		return nil, nil
	}

	data, err := json.Marshal(set)
	if err != nil {
		return nil, err
	}

	if len(data) > maxMetadataSize {
		return nil, errors.New("encoded cosign signatures exceed the store metadata size limit")
	}

	id := digest.FromBytes(data)

	desc.Annotations = maps.Clone(desc.Annotations)
	if desc.Annotations == nil {
		desc.Annotations = make(map[string]string)
	}

	desc.Annotations[signatureSetDigest] = id.String()
	desc.Annotations[signatureSetSize] = strconv.Itoa(len(data))

	return data, nil
}

func storedSignatureDescriptor(desc *oci.Descriptor) (*oci.Descriptor, error) {
	id, hasDigest := desc.Annotations[signatureSetDigest]

	sizeString, hasSize := desc.Annotations[signatureSetSize]
	if !hasDigest && !hasSize {
		return nil, nil
	}

	attachment := &oci.Descriptor{Digest: digest.Digest(id)}
	if err := validateDigest(attachment.Digest); err != nil {
		return nil, err
	}

	size, err := strconv.ParseInt(sizeString, 10, 64)
	if err != nil || size <= 0 || size > maxMetadataSize {
		return nil, fmt.Errorf("invalid stored cosign signature size %q", sizeString)
	}

	attachment.Size = size

	return attachment, nil
}

func (s *Store) markStoredSignatures(desc *oci.Descriptor, blobs map[string]bool) error {
	attachment, err := storedSignatureDescriptor(desc)
	if err != nil {
		return err
	}

	if attachment != nil {
		blobs[attachment.Digest.Encoded()] = true
	}

	return nil
}

func checkStoredSignatures(root *os.Root, desc *oci.Descriptor) error {
	attachment, err := storedSignatureDescriptor(desc)
	if err != nil || attachment == nil {
		return err
	}

	load := func(d *oci.Descriptor, dest any) error { return readStoreBlob(root, d, dest) }

	platform, _, err := resolveContentManifest(desc, load, storedPlatform)
	if err != nil {
		return err
	}

	return checkSignatureContent(root, attachment, platform.Digest)
}

func checkSignatureContent(root *os.Root, attachment *oci.Descriptor, subject digest.Digest) error {
	var set signatureSet
	if err := readStoreBlob(root, attachment, &set); err != nil {
		return fmt.Errorf("read signatures for manifest %s: %w", subject, err)
	}

	if set.Subject != subject || len(set.Objects) == 0 {
		return fmt.Errorf("stored signatures do not describe manifest %s", subject)
	}

	return nil
}

// Keep each alias's own proof. Evidence issued for another tag may not
// satisfy this alias's policy even when both tags name the same manifest.
func (s *Store) retainSignatureAliases(index *oci.Index, desc *oci.Descriptor, refs []string) {
	identity := identifyContent(desc)
	incoming := desc.Annotations[signatureSetDigest]

	for i := range index.Manifests {
		alias := &index.Manifests[i]

		previous := alias.Annotations[signatureSetDigest]
		if identifyContent(alias) != identity || previous == "" {
			continue
		}

		if err := checkStoredSignatures(s.root, alias); err != nil {
			delete(alias.Annotations, signatureSetDigest)
			delete(alias.Annotations, signatureSetSize)

			continue
		}

		if incoming == "" && slices.Contains(refs, alias.Annotations[oci.AnnotationRefName]) {
			desc.Annotations = maps.Clone(desc.Annotations)
			if desc.Annotations == nil {
				desc.Annotations = make(map[string]string)
			}

			desc.Annotations[signatureSetDigest] = previous
			desc.Annotations[signatureSetSize] = alias.Annotations[signatureSetSize]
			incoming = previous
		}
	}
}

func referenceMatchesManifest(ref string, id digest.Digest) (reference.Named, error) {
	if ref == "" {
		return nil, nil
	}

	named, err := reference.ParseNamed(ref)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPolicyDenied, err)
	}

	if canonical, ok := named.(reference.Canonical); ok && canonical.Digest() != id {
		return nil, fmt.Errorf(
			"%w: reference digest does not match the stored manifest",
			ErrPolicyDenied,
		)
	}

	return named, nil
}

// VerifyImageRecord checks the selected image's signatures against the current
// policy without re-resolving a potentially mutable tag.
func (s *Store) VerifyImageRecord(
	ctx context.Context,
	policy *Policy,
	ref string,
	image *Image,
) error {
	if image == nil || policy == nil {
		return ErrPolicyDenied
	}

	reqs, err := policy.requirementsForReference(ref)
	if err != nil {
		return err
	}

	if _, err := referenceMatchesManifest(ref, image.Descriptor.Digest); err != nil {
		return err
	}

	if allowsWithoutSignatures(reqs) {
		return nil
	}

	if err := policy.CheckReference(ref); err != nil {
		return err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	descriptor, err := storedSignatureDescriptor(&image.Descriptor)
	if err != nil {
		return fmt.Errorf(
			"%w: invalid stored cosign signature descriptor: %w",
			ErrPolicyDenied,
			err,
		)
	}

	if descriptor == nil {
		return policy.verifySignatures(ctx, ref, nil)
	}

	load := func(desc *oci.Descriptor, value any) error { return s.readImageBlob(image, desc, value) }

	set := new(signatureSet)
	if err := load(descriptor, set); err != nil {
		return fmt.Errorf("%w: read stored cosign signatures: %w", ErrPolicyDenied, err)
	}

	platform, _, err := resolvePlatformManifest(&image.Descriptor, load, storedPlatform)
	if err != nil {
		return fmt.Errorf("%w: resolve stored platform manifest: %w", ErrPolicyDenied, err)
	}

	if set.Subject != platform.Digest {
		return fmt.Errorf(
			"%w: stored cosign signatures belong to a different manifest",
			ErrPolicyDenied,
		)
	}

	return policy.verifySignatures(ctx, ref, set)
}

package native

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/distribution/reference"
	"golang.org/x/sys/unix"
)

const DefaultPolicyPath = "/etc/crio/policy.json"

const (
	allowAnything  = "insecureAcceptAnything"
	sigstoreSigned = "sigstoreSigned"
)

var ErrPolicyDenied = errors.New("native image policy denied the image")

// Policy holds the default and Docker transport signature requirements.
type Policy struct {
	defaults []policyRequirement
	docker   map[string][]policyRequirement
	source   string
}

// MarshalJSON transfers the validated policy to a separate pull worker.
func (p *Policy) MarshalJSON() ([]byte, error) {
	return []byte(p.source), nil
}

// UnmarshalJSON validates the policy snapshot received by the pull worker.
func (p *Policy) UnmarshalJSON(data []byte) error {
	policy, err := parsePolicy(data)
	if err != nil {
		return err
	}

	*p = *policy

	return nil
}

type policyRequirement struct {
	kind     string
	sigstore *signatureRequirement
}

// LoadPolicy reads and validates the applicable policy file. A missing default
// is an error because native has no implicit acceptance policy.
func LoadPolicy(path string) (*Policy, error) {
	if path == "" {
		path = DefaultPolicyPath
	}

	data, err := ReadRegularFile(path)
	if err != nil {
		return nil, fmt.Errorf("read image policy %s: %w", path, err)
	}

	return parsePolicyFile(data, path)
}

// ReadRegularFile follows symlinks but rejects special files without waiting
// for a writer on a named pipe.
func ReadRegularFile(path string) ([]byte, error) {
	file, _, err := openRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	return io.ReadAll(file)
}

func openRegularFile(path string) (*os.File, os.FileInfo, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}

	info, err := file.Stat()
	if err != nil {
		file.Close()

		return nil, nil, err
	}

	if !info.Mode().IsRegular() {
		file.Close()

		return nil, nil, fmt.Errorf("%s is not a regular file", path)
	}

	return file, info, nil
}

func parsePolicyFile(data []byte, path string) (*Policy, error) {
	policy, err := parsePolicy(data)
	if err != nil {
		return nil, fmt.Errorf("parse image policy %s: %w", path, err)
	}

	return policy, nil
}

func parsePolicy(data []byte) (*Policy, error) {
	config, err := policyObject(data)
	if err != nil {
		return nil, err
	}

	for key := range config {
		if key != "default" && key != "transports" {
			return nil, fmt.Errorf("unknown image policy field %q", key)
		}
	}

	defaults, err := parseRequirements(config["default"])
	if err != nil {
		return nil, fmt.Errorf("default image policy: %w", err)
	}

	policy := &Policy{defaults: defaults, source: string(data)}

	if data, ok := config["transports"]; ok {
		transports, err := policyObject(data)
		if err != nil {
			return nil, fmt.Errorf("image policy transports: %w", err)
		}

		if data, ok := transports["docker"]; ok {
			policy.docker, err = parseDockerPolicy(data)
			if err != nil {
				return nil, err
			}
		}
	}

	return policy, nil
}

func parseDockerPolicy(data []byte) (map[string][]policyRequirement, error) {
	scopes, err := policyObject(data)
	if err != nil {
		return nil, fmt.Errorf("docker image policy: %w", err)
	}

	docker := make(map[string][]policyRequirement, len(scopes))

	for scope, data := range scopes {
		requirements, err := parseRequirements(data)
		if err != nil {
			return nil, fmt.Errorf("docker image policy scope %q: %w", scope, err)
		}

		docker[scope] = requirements
	}

	return docker, nil
}

func parseRequirements(data []byte) ([]policyRequirement, error) {
	var requirements []json.RawMessage
	if err := json.Unmarshal(data, &requirements); err != nil {
		return nil, err
	}

	if len(requirements) == 0 {
		return nil, errors.New("policy requirements must be a nonempty array")
	}

	parsed := make([]policyRequirement, len(requirements))

	for i, raw := range requirements {
		fields, err := policyObject(raw)
		if err != nil {
			return nil, err
		}

		var kind string
		if err := json.Unmarshal(fields["type"], &kind); err != nil {
			return nil, fmt.Errorf("read policy requirement type: %w", err)
		}

		parsed[i].kind = kind

		switch kind {
		case allowAnything, "reject":
			if len(fields) != 1 {
				return nil, fmt.Errorf("policy requirement %q accepts only a type field", kind)
			}
		case sigstoreSigned:
			parsed[i].sigstore, err = parseSignatureRequirement(fields)
			if err != nil {
				return nil, err
			}
		case "signedBy", "signedBaseLayer":
			// These are unsupported by the native backend and always deny.
		default:
			return nil, fmt.Errorf("unknown policy requirement %q", kind)
		}
	}

	return parsed, nil
}

func policyObject(data []byte) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))

	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}

	if token != json.Delim('{') {
		return nil, errors.New("expected a JSON object")
	}

	object := make(map[string]json.RawMessage)

	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}

		key, ok := token.(string)
		if !ok {
			return nil, errors.New("expected a JSON object key")
		}

		if _, ok := object[key]; ok {
			return nil, fmt.Errorf("duplicate image policy field %q", key)
		}

		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return nil, err
		}

		object[key] = raw
	}

	if _, err := decoder.Token(); err != nil {
		return nil, err
	}

	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected data after image policy object")
	}

	return object, nil
}

// Verify checks whether the selected policy accepts a reference without any
// signatures. Use VerifyImageRecord for an image with stored signatures.
func (p *Policy) Verify(ref string) error {
	return p.verifySignatures(context.Background(), ref, nil)
}

// CheckReference rejects policy rules that can never be satisfied before the
// pull starts, leaving signature-dependent rules to the content verifier.
func (p *Policy) CheckReference(ref string) error {
	reqs, err := p.requirementsForReference(ref)
	if err != nil {
		return err
	}

	for _, req := range reqs {
		switch req.kind {
		case allowAnything, sigstoreSigned:
		default:
			return fmt.Errorf("%w: policy requirement %q", ErrPolicyDenied, req.kind)
		}
	}

	return nil
}

func (p *Policy) requirementsForReference(ref string) ([]policyRequirement, error) {
	if ref == "" {
		for _, requirements := range p.docker {
			if !allowsWithoutSignatures(requirements) {
				return nil, fmt.Errorf(
					"%w: image ID has no reference for policy scope selection",
					ErrPolicyDenied,
				)
			}
		}

		if !allowsWithoutSignatures(p.defaults) {
			return nil, fmt.Errorf(
				"%w: image ID has no reference for policy scope selection",
				ErrPolicyDenied,
			)
		}

		return p.defaults, nil
	}

	named, err := reference.ParseNamed(ref)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid policy reference %q: %w", ErrPolicyDenied, ref, err)
	}

	reqs := p.requirements(reference.TagNameOnly(named))
	if len(reqs) == 0 {
		return nil, ErrPolicyDenied
	}

	return reqs, nil
}

func allowsWithoutSignatures(requirements []policyRequirement) bool {
	for _, req := range requirements {
		if req.kind != allowAnything {
			return false
		}
	}

	return len(requirements) != 0
}

func (p *Policy) requirements(ref reference.Named) []policyRequirement {
	identity := ref.String()
	if both, ok := ref.(reference.Canonical); ok {
		identity = ref.Name() + "@" + both.Digest().String()
	}

	if requirements, ok := p.docker[identity]; ok {
		return requirements
	}

	for scope := ref.Name(); ; {
		if requirements, ok := p.docker[scope]; ok {
			return requirements
		}

		slash := strings.LastIndexByte(scope, '/')
		if slash == -1 {
			break
		}

		scope = scope[:slash]
	}

	host, _, _ := strings.Cut(reference.Domain(ref), ":")

	for {
		_, suffix, ok := strings.Cut(host, ".")
		if !ok {
			break
		}

		if requirements, ok := p.docker["*."+suffix]; ok {
			return requirements
		}

		host = suffix
	}

	if requirements, ok := p.docker[""]; ok {
		return requirements
	}

	return p.defaults
}

package native

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	digest "github.com/opencontainers/go-digest"
)

func TestNativePolicyScopes(t *testing.T) {
	t.Parallel()

	const config = `{
		"default": [{"type":"reject"}],
		"transports": {
			"docker": {
				"*.example.test": [{"type":"insecureAcceptAnything"}],
				"source.example.test": [{"type":"reject"}],
				"source.example.test/team": [{"type":"insecureAcceptAnything"}],
				"source.example.test/team/image": [{"type":"reject"}],
				"source.example.test/team/image:release": [{"type":"insecureAcceptAnything"}],
				"source.example.test/team/image:protected": [
					{"type":"insecureAcceptAnything"},
					{"type":"sigstoreSigned","keyPath":"/etc/test.pub"}
				],
				"other.test": [{"type":"signedBy","keyPath":"/etc/test.gpg"}]
			},
			"dir": {"": [{"type":"unknownFutureRequirement"}]}
		}
	}`

	policy, err := parsePolicy([]byte(config))
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		ref   string
		allow bool
	}{
		{ref: "source.example.test/team/image:release", allow: true},
		{ref: "source.example.test/team/image:protected"},
		{ref: "source.example.test/team/image@" + digest.FromString("manifest").String()},
		{ref: "source.example.test/team/image:release@" + digest.FromString("manifest").String()},
		{ref: "source.example.test/team/image"},
		{ref: "source.example.test/team/other:release", allow: true},
		{ref: "source.example.test/teams/image:release"},
		{ref: "source.example.test:5000/team/image:release", allow: true},
		{ref: "another.example.test/image", allow: true},
		{ref: "example.test/image"},
		{ref: "other.test/image"},
		{ref: "registry.test/image"},
		{ref: "busybox"},
		{ref: ""},
	} {
		err := policy.Verify(tt.ref)
		if tt.allow && err != nil {
			t.Errorf("expected %q to pass the policy, got %v", tt.ref, err)
		}

		if !tt.allow && !errors.Is(err, ErrPolicyDenied) {
			t.Errorf("expected %q to fail the policy, got %v", tt.ref, err)
		}
	}
}

func TestNativePolicyDefaultsAndMalformedConfigurations(t *testing.T) {
	t.Parallel()

	const policyFile = `{
		"default": [{"type":"insecureAcceptAnything"}],
		"transports": {"docker": {"": [{"type":"reject"}]}}
	}`

	path := filepath.Join(t.TempDir(), "policy.json")
	if _, err := LoadPolicy(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected a missing policy to return an error, got %v", err)
	}

	if err := os.WriteFile(path, []byte(policyFile), 0o600); err != nil {
		t.Fatal(err)
	}

	policy, err := LoadPolicy(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, ref := range []string{"registry.test/image:latest", ""} {
		if err := policy.Verify(ref); !errors.Is(err, ErrPolicyDenied) {
			t.Errorf("expected Docker default to deny %q, got %v", ref, err)
		}
	}

	policy, err = parsePolicy([]byte(`{"default":[{"type":"insecureAcceptAnything"}]}`))
	if err != nil {
		t.Fatal(err)
	}

	if err := policy.Verify(""); err != nil {
		t.Errorf("expected unconditional default allow to permit ID-only lookup, got %v", err)
	}

	for _, malformed := range []string{
		`{}`,
		`{"default":[]}`,
		`{"default":null}`,
		`{"default":[null]}`,
		`{"default":[{"type":"reject"}],"default":[{"type":"insecureAcceptAnything"}]}`,
		`{"default":[{"type":"reject","type":"insecureAcceptAnything"}]}`,
		`{"default":[{"type":"insecureAcceptAnything","extra":true}]}`,
		`{"default":[{"type":"unknown"}]}`,
		`{"default":[{"type":"insecureAcceptAnything"}]} {}`,
		`{"default":[{"type":"reject"}],"transports":{"docker":{"registry.test":[]}}}`,
	} {
		if _, err := parsePolicy([]byte(malformed)); err == nil {
			t.Errorf("accepted malformed policy %s", malformed)
		}
	}
}

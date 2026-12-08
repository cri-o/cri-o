package native

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPolicyCacheReloadsChangedContents(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "policy.json")
	cache := new(PolicyCache)

	for _, step := range []struct {
		data string
		want error
	}{
		{`{"default":[{"type":"insecureAcceptAnything"}]}`, nil},
		{`{"default":[{"type":"reject"}]}`, ErrPolicyDenied},
	} {
		if err := os.WriteFile(path, []byte(step.data), 0o600); err != nil {
			t.Fatal(err)
		}

		policy, err := cache.Load(path)
		if err != nil {
			t.Fatal(err)
		}

		if err := policy.CheckReference("registry.example/repo:test"); !errors.Is(err, step.want) {
			t.Fatalf("unexpected result for changed policy: %v", err)
		}

		again, err := cache.Load(path)
		if err != nil || policy != again {
			t.Fatalf("unchanged policy was not reused: %v", err)
		}
	}

	if err := os.WriteFile(path, []byte(`{"default":}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if policy, err := cache.Load(path); err == nil ||
		policy == nil || !errors.Is(policy.CheckReference("registry.example/repo:test"), ErrPolicyDenied) {
		t.Fatalf(
			"malformed replacement did not retain the last valid policy and report the failure: %v",
			err,
		)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	if policy, err := cache.Load(path); !errors.Is(err, os.ErrNotExist) ||
		policy == nil || !errors.Is(policy.CheckReference("registry.example/repo:test"), ErrPolicyDenied) {
		t.Fatalf(
			"deleted policy did not retain the last valid policy and report the failure: %v",
			err,
		)
	}

	if policy, err := new(
		PolicyCache,
	).Load(path); policy != nil ||
		!errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing initial policy returned a policy or an unexpected error: %v", err)
	}
}

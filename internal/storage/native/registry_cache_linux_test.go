package native

import (
	"errors"
	"os"
	"testing"
)

func TestRegistryReloadKeepsLastGoodRulesUntilRecovery(t *testing.T) {
	t.Parallel()

	const blocked = "blocked.test/team/image:tag"

	path := writeRegistryFixture(
		t,
		t.TempDir(),
		"registries.conf",
		"[[registry]]\nlocation = 'blocked.test'\nblocked = true",
	)
	dropIns := t.TempDir()

	var cache RegistryConfigCache

	initial, err := cache.Load(t.Context(), path, dropIns)
	if err != nil {
		t.Fatal(err)
	}

	same, err := cache.Load(t.Context(), path, dropIns)
	if err != nil || same != initial {
		t.Fatalf("unchanged files lost the parsed snapshot: %v", err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	current, err := cache.Load(t.Context(), path, dropIns)
	if !errors.Is(err, os.ErrNotExist) || current != initial ||
		cache.ReloadError(path, dropIns) == "" {
		t.Fatalf("missing file must keep the previous rules and report the failure: %v", err)
	}

	if _, err := current.Sources(blocked); !errors.Is(err, ErrRegistryBlocked) {
		t.Fatalf("registry became eligible after configuration disappeared: %v", err)
	}

	if err := os.WriteFile(path, []byte("unknown = true"), 0o600); err != nil {
		t.Fatal(err)
	}

	current, err = cache.Load(t.Context(), path, dropIns)
	if err == nil || current != initial {
		t.Fatalf("invalid replacement must keep the previous rules: %v", err)
	}

	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	current, err = cache.Load(t.Context(), path, dropIns)
	if err != nil || current == initial || cache.ReloadError(path, dropIns) != "" {
		t.Fatalf("valid replacement should activate and clear the reload failure: %v", err)
	}

	if _, err := current.Sources(blocked); err != nil {
		t.Fatalf("valid replacement should remove the old restriction: %v", err)
	}
}

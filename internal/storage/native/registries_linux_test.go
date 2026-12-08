package native

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	digest "github.com/opencontainers/go-digest"
)

func TestNativeRegistrySources(t *testing.T) {
	t.Parallel()

	path := writeRegistryFixture(t, t.TempDir(), "registries.conf", `
		[[registry]]
		prefix = "source.test"
		location = "source.test"

		[[registry]]
		prefix = "source.test/team"
		location = "source.test/rewritten"
		blocked = true
		[[registry.mirror]]
		location = "tag.test/cache"
		pull-from-mirror = "tag-only"
		insecure = true
		[[registry.mirror]]
		location = "digest.test/cache"
		pull-from-mirror = "digest-only"
		[[registry.mirror]]
		location = "blocked.test/cache"
		[[registry.mirror]]
		location = "all.test/cache"

		[[registry]]
		location = "blocked.test"
		blocked = true

		[[registry]]
		prefix = "*.hosts.test"
		location = "proxy.test"
		insecure = true
	`)

	config, err := LoadRegistryConfig(path, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	digested := "@" + digest.FromString("manifest").String()

	for _, tt := range []struct {
		ref  string
		want []RegistrySource
	}{
		{
			ref: "source.test/team/image:edge",
			want: []RegistrySource{
				{Reference: "tag.test/cache/image:edge", Insecure: true},
				{Reference: "all.test/cache/image:edge"},
			},
		},
		{
			ref: "source.test/team/image" + digested,
			want: []RegistrySource{
				{Reference: "digest.test/cache/image" + digested},
				{Reference: "all.test/cache/image" + digested},
			},
		},
		{
			ref:  "source.test/teams/image",
			want: []RegistrySource{{Reference: "source.test/teams/image:latest", Primary: true}},
		},
		{
			ref:  "west.hosts.test:5000/team/image:edge",
			want: []RegistrySource{{Reference: "proxy.test:5000/team/image:edge", Primary: true, Insecure: true}},
		},
		{
			ref:  "west.hosts.test-cache.hosts.test/team/image:edge",
			want: []RegistrySource{{Reference: "proxy.test/team/image:edge", Primary: true, Insecure: true}},
		},
		{
			ref:  "hosts.test/team/image:edge",
			want: []RegistrySource{{Reference: "hosts.test/team/image:edge", Primary: true}},
		},
	} {
		got, err := config.Sources(tt.ref)
		if err != nil {
			t.Errorf("sources for %q: %v", tt.ref, err)

			continue
		}

		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("sources for %q: got %+v, want %+v", tt.ref, got, tt.want)
		}
	}

	if _, err := config.Sources(
		"blocked.test/team/image:edge",
	); !errors.Is(
		err,
		ErrRegistryBlocked,
	) {
		t.Errorf("expected blocked registry to be rejected, got %v", err)
	}

	if _, err := config.Sources("busybox"); err == nil {
		t.Error("accepted an unqualified image name")
	}
}

func TestNativeRegistryDropInsAndInvalidRules(t *testing.T) {
	t.Parallel()

	path := writeRegistryFixture(t, t.TempDir(), "registries.conf", `
		[[registry]]
		location = "source.test"
		[[registry.mirror]]
		location = "original.test"
	`)
	dropIns := t.TempDir()
	writeRegistryFixture(t, dropIns, "10-first.conf", `
		[[registry]]
		location = "source.test"
		[[registry.mirror]]
		location = "first.test"
	`)
	writeRegistryFixture(t, dropIns, "20-second.conf", `
		[[registry]]
		location = "source.test"
		mirror-by-digest-only = true
		[[registry.mirror]]
		location = "second.test"
	`)
	writeRegistryFixture(t, dropIns, "30-ignored.txt", "not TOML")

	config, err := LoadRegistryConfig(path, dropIns)
	if err != nil {
		t.Fatal(err)
	}

	digested := "@" + digest.FromString("manifest").String()

	for _, tt := range []struct {
		ref  string
		want []RegistrySource
	}{
		{
			ref:  "source.test/team/image:edge",
			want: []RegistrySource{{Reference: "source.test/team/image:edge", Primary: true}},
		},
		{
			ref: "source.test/team/image" + digested,
			want: []RegistrySource{
				{Reference: "second.test/team/image" + digested},
				{Reference: "source.test/team/image" + digested, Primary: true},
			},
		},
	} {
		got, err := config.Sources(tt.ref)
		if err != nil || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("sources for %q: got %+v and %v, want %+v", tt.ref, got, err, tt.want)
		}
	}

	for _, malformed := range []string{
		"[registries.block]\nregistries = ['blocked.test']",
		"[[registry]]\nlocation = 'https://source.test'",
		"[[registry]]\nlocation = 'source.test/repository:release'\nblocked = true",
		"[[registry]]\nlocation = 'source.test'\n[[registry.mirror]]\nlocation = 'mirror.test/repository:release'",
		"credential-helpers = ['external']",
		"[[registry]]\nprefix = '*.source.test/team'\nblocked = true",
		"[[registry]]\nlocation = 'source.test'\nblockd = true",
		"[[registry]]\nlocation = 'source.test'\nmirror-by-digest-only = true\n" +
			"[[registry.mirror]]\nlocation = 'mirror.test'\npull-from-mirror = 'tag-only'",
		"[[registry]]\nlocation = 'source.test'\n" +
			"[[registry.mirror]]\nlocation = 'mirror.test'\npull-from-mirror = 'unknown'",
	} {
		path := writeRegistryFixture(t, t.TempDir(), "registries.conf", malformed)
		if _, err := LoadRegistryConfig(path, t.TempDir()); err == nil {
			t.Errorf("accepted invalid registry configuration %s", malformed)
		}
	}

	if _, err := LoadRegistryConfig(
		filepath.Join(t.TempDir(), "absent.conf"),
		t.TempDir(),
	); err != nil {
		t.Errorf("expected a missing registries.conf to be optional, got %v", err)
	}
}

func TestNativeRegistryMatchesRepositoriesAndPreservesSelectors(t *testing.T) {
	t.Parallel()

	path := writeRegistryFixture(t, t.TempDir(), "registries.conf", `
		[[registry]]
		prefix = "source.test/team"
		location = "origin.test/rewritten"
		[[registry.mirror]]
		location = "mirror.test/cache"

	`)

	config, err := LoadRegistryConfig(path, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	id := "@" + digest.FromString("manifest").String()
	for _, selector := range []string{":release", id, ":release" + id} {
		got, err := config.Sources("source.test/team/image" + selector)
		want := []RegistrySource{
			{Reference: "mirror.test/cache/image" + selector},
			{Reference: "origin.test/rewritten/image" + selector, Primary: true},
		}

		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("sources for %s = %+v, %v, want %+v", selector, got, err, want)
		}
	}
}

func writeRegistryFixture(t *testing.T, dir, name, content string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

package native

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLegacyOverlayWithLongLowerPaths(t *testing.T) {
	if os.Getenv("CRIO_TEST_NATIVE_OVERLAY") != "1" {
		t.Skip("run in a privileged mount namespace with CRIO_TEST_NATIVE_OVERLAY=1")
	}

	root := t.TempDir()
	names := []string{"a", "b", "c", "d", "e"}
	lowers := make([]string, 0, len(names))

	for _, name := range names {
		lower := filepath.Join(root, "layers", strings.Repeat(name, 64), "diff")
		for len(lower) <= os.Getpagesize()/len(names) {
			lower = filepath.Join(lower, strings.Repeat(name, 128))
		}

		if err := os.MkdirAll(lower, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(lower, "shared"), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(lower, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}

		lowers = append(lowers, lower)
	}

	if len("lowerdir="+strings.Join(lowers, ":")) <= os.Getpagesize() {
		t.Fatal("unshortened lowerdir fits in the legacy mount option")
	}

	writable := filepath.Join(root, "writable")
	for _, dir := range []string{"read-only", "read-write", "writable/diff", "writable/work"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	for _, scenario := range []struct {
		name     string
		writable string
	}{
		{name: "read-only"},
		{name: "read-write", writable: writable},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			target := filepath.Join(root, scenario.name)
			if err := mountOverlayLegacy(target, lowers, "", scenario.writable); err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() {
				if err := unix.Unmount(target, 0); err != nil {
					t.Error(err)
				}
			})

			for name, expected := range map[string]string{"shared": "a", "e": "e"} {
				got, err := os.ReadFile(filepath.Join(target, name))
				if err != nil || string(got) != expected {
					t.Fatalf("read %s: got %q, want %q (error %v)", name, got, expected, err)
				}
			}

			err := os.WriteFile(filepath.Join(target, "shared"), []byte("updated"), 0o600)
			if scenario.writable == "" {
				assertVolumeReadOnly(t, target)

				if !errors.Is(err, unix.EROFS) {
					t.Fatalf("read-only overlay write returned %v", err)
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			assertWritableOverlayNodev(t, target)

			got, err := os.ReadFile(filepath.Join(scenario.writable, diffDirectory, "shared"))
			if err != nil || string(got) != "updated" {
				t.Fatalf("read copied-up file: got %q (error %v)", got, err)
			}
		})
	}
}

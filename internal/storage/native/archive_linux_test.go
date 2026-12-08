package native

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	digest "github.com/opencontainers/go-digest"
	"golang.org/x/sys/unix"
)

func TestNativeImportFiltersArchiveXattrs(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root to unpack OCI layers")
	}

	t.Parallel()

	var data bytes.Buffer

	writer := tar.NewWriter(&data)

	header := &tar.Header{
		Name: "metadata", Typeflag: tar.TypeDir, Mode: 0o755,
		PAXRecords: map[string]string{
			"SCHILY.xattr.security.selinux":       "test-label",
			"SCHILY.xattr.trusted.overlay.opaque": "y",
			"SCHILY.xattr.user.overlay.opaque":    "y",
			"SCHILY.xattr.user.crio-fixture":      "kept",
		},
	}
	if err := writer.WriteHeader(header); err != nil {
		t.Fatal(err)
	}

	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()

	store, err := Open(root, "", true)
	if err != nil {
		t.Fatal(err)
	}

	defer store.Close()

	if _, err := store.Import(
		t.Context(),
		layoutWithLayer(t, data.Bytes()),
		"registry.example/test/layer",
	); err != nil {
		t.Fatal(err)
	}

	unpacked := filepath.Join(
		root,
		layersDirectory,
		digest.FromBytes(data.Bytes()).Encoded(),
		"diff",
		"metadata",
	)

	for _, name := range []string{"trusted.overlay.opaque", "user.overlay.opaque"} {
		if _, err := unix.Getxattr(
			unpacked,
			name,
			nil,
		); !errors.Is(err, unix.ENODATA) &&
			!errors.Is(err, unix.ENOTSUP) {
			t.Errorf("archive attribute %s was not removed: %v", name, err)
		}
	}

	label := make([]byte, 4096)
	if size, err := unix.Getxattr(
		unpacked,
		"security.selinux",
		label,
	); err == nil &&
		string(label[:size]) == "test-label" {
		t.Error("archive label was applied")
	}

	buf := make([]byte, len("kept"))
	if size, err := unix.Getxattr(
		unpacked,
		"user.crio-fixture",
		buf,
	); err != nil ||
		string(buf[:size]) != "kept" {
		t.Errorf("ordinary user attribute changed: %q, %v", buf, err)
	}
}

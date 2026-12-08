package native

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/opencontainers/go-digest"
	oci "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
)

func openLayout(ctx context.Context, source string, staging *os.Root) (*os.Root, error) {
	info, err := os.Stat(source)
	if err != nil {
		return nil, err
	}

	if info.IsDir() {
		return os.OpenRoot(source)
	}

	if !info.Mode().IsRegular() {
		return nil, errors.New("expected an OCI layout directory or tar archive")
	}

	file, err := os.OpenFile(source, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	const directory = "layout"
	if err := staging.Mkdir(directory, 0o700); err != nil {
		return nil, err
	}

	root, err := staging.OpenRoot(directory)
	if err != nil {
		return nil, err
	}

	if err := unpackLayoutArchive(root, contextReader{Reader: file, ctx: ctx}); err != nil {
		return nil, errors.Join(err, root.Close())
	}

	return root, nil
}

// An OCI layout contains just metadata files and content-addressed blobs.
// Copy those entries without applying the archive's filesystem metadata.
func unpackLayoutArchive(root *os.Root, input io.Reader) error {
	reader := tar.NewReader(input)

	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return err
		}

		name := path.Clean(header.Name)
		if header.Typeflag == tar.TypeDir {
			continue
		}

		if header.Typeflag == tar.TypeXGlobalHeader {
			for key := range header.PAXRecords {
				switch key {
				case "mtime", "atime", "ctime", "uid", "gid", "uname", "gname", "comment":
				default:
					return fmt.Errorf("unsupported global PAX record %q in OCI layout archive", key)
				}
			}

			continue
		}

		if header.Typeflag != tar.TypeReg {
			return fmt.Errorf("unexpected OCI layout archive entry %q", header.Name)
		}

		if !layoutArchiveFile(name) {
			continue
		}

		isMetadata := name == oci.ImageLayoutFile || name == oci.ImageIndexFile
		if isMetadata && header.Size > maxMetadataSize {
			return fmt.Errorf("metadata file exceeds size limit: %s", name)
		}

		if err := root.MkdirAll(path.Dir(name), 0o700); err != nil {
			return err
		}

		file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}

		_, err = io.Copy(file, reader)
		if err := errors.Join(err, file.Close()); err != nil {
			return err
		}
	}
}

func layoutArchiveFile(name string) bool {
	if name == oci.ImageLayoutFile || name == oci.ImageIndexFile {
		return true
	}

	encoded, ok := strings.CutPrefix(name, "blobs/sha256/")

	return ok && digest.NewDigestFromEncoded(digest.SHA256, encoded).Validate() == nil
}

// Keep archive ownership, capabilities and ACLs. The storage and mount
// configuration supplies labels, and OCI whiteouts supply overlay metadata.
func excludeLayerXattr(name string) bool {
	return name == "security.selinux" ||
		strings.HasPrefix(name, "trusted.overlay.") ||
		strings.HasPrefix(name, "user.overlay.")
}

package lib

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	metadata "github.com/checkpoint-restore/checkpointctl/lib"
	"github.com/checkpoint-restore/go-criu/v8/stats"
	mobyArchive "github.com/moby/go-archive"
	"github.com/moby/go-archive/chrootarchive"
	"github.com/moby/go-archive/compression"
	"golang.org/x/sys/unix"

	"github.com/cri-o/cri-o/internal/annotations"
)

// NativeCheckpointInput is the private archive retained until restore starts.
const NativeCheckpointInput = "checkpoint-input.tar"

const maxCheckpointMetadata = 16 << 20

var nativeCheckpointPayload = []string{
	"artifacts", metadata.CheckpointDirectory, metadata.DevShmCheckpointTar,
	metadata.RootFsDiffTar, metadata.DeletedFilesFile, metadata.PodOptionsFile,
	metadata.PodDumpFile, stats.StatsDump, "bind.mounts", annotations.LogPath,
}

// StageNativeCheckpoint copies a local input to a CRI-O-owned file.
func StageNativeCheckpoint(source, destination string) error {
	root, err := os.OpenRoot(filepath.Dir(source))
	if err != nil {
		return err
	}
	defer root.Close()

	input, err := openCheckpointFile(root, filepath.Base(source))
	if err != nil {
		return err
	}
	defer input.Close()

	return writeNativeCheckpoint(input, destination)
}

// SnapshotNativeCheckpoint archives the restore payload from a leased image.
func SnapshotNativeCheckpoint(mountPoint, destination string) error {
	input, err := mobyArchive.TarWithOptions(mountPoint, &mobyArchive.TarOptions{
		IncludeFiles: nativeCheckpointPayload,
	})
	if err != nil {
		return err
	}
	defer input.Close()

	return writeNativeCheckpoint(input, destination)
}

func writeNativeCheckpoint(input io.Reader, destination string) error {
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}

	if _, err := io.Copy(output, input); err != nil {
		return errors.Join(err, output.Close(), os.Remove(destination))
	}

	return errors.Join(output.Sync(), output.Close())
}

// ImportNativeCheckpointMetadata extracts only the two configuration files.
func ImportNativeCheckpointMetadata(source, destination string) error {
	return extractNativeCheckpoint(source, destination, []string{
		metadata.ConfigDumpFile, metadata.SpecDumpFile,
	})
}

func extractNativeCheckpoint(source, destination string, names []string) error {
	sourceRoot, err := os.OpenRoot(filepath.Dir(source))
	if err != nil {
		return err
	}
	defer sourceRoot.Close()

	input, err := openCheckpointFile(sourceRoot, filepath.Base(source))
	if err != nil {
		return err
	}
	defer input.Close()

	stream, err := compression.DecompressStream(input)
	if err != nil {
		return err
	}
	defer stream.Close()

	root, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer root.Close()

	reader := tar.NewReader(stream)

	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return err
		}

		name := filepath.Clean(header.Name)
		if !filepath.IsLocal(name) {
			return fmt.Errorf("invalid checkpoint archive path %q", header.Name)
		}

		base, _, nested := strings.Cut(name, string(filepath.Separator))
		if !slices.Contains(names, base) {
			continue
		}

		directory := base == metadata.CheckpointDirectory || base == "artifacts"
		if nested && !directory {
			return fmt.Errorf("unexpected checkpoint archive path %q", header.Name)
		}

		switch base {
		case metadata.ConfigDumpFile,
			metadata.SpecDumpFile,
			metadata.DeletedFilesFile,
			"bind.mounts":
			if header.Size > maxCheckpointMetadata {
				return fmt.Errorf("checkpoint metadata %q exceeds size limit", header.Name)
			}
		}

		if err := extractNativeCheckpointEntry(
			root,
			name,
			reader,
			header.Typeflag,
			directory,
		); err != nil {
			return fmt.Errorf("extract checkpoint payload %q: %w", header.Name, err)
		}
	}
}

func extractNativeCheckpointEntry(
	root *os.Root, name string, reader io.Reader, entryType byte, directory bool,
) error {
	switch entryType {
	case tar.TypeDir:
		if !directory {
			return errors.New("expected a regular file")
		}

		return root.MkdirAll(name, 0o700)
	case tar.TypeReg:
		if err := root.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			return err
		}

		f, err := root.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|unix.O_NOFOLLOW, 0o600)
		if err != nil {
			return err
		}

		_, err = io.Copy(f, reader)

		return errors.Join(err, f.Close())
	default:
		return errors.New("expected a regular file or directory")
	}
}

func openCheckpointFile(root *os.Root, name string) (*os.File, error) {
	file, err := root.OpenFile(name, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}

	info, err := file.Stat()
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}

	if !info.Mode().IsRegular() {
		return nil, errors.Join(
			fmt.Errorf("checkpoint entry %q is not a regular file", name),
			file.Close(),
		)
	}

	return file, nil
}

// ReadNativeCheckpointJSON reads bounded metadata from a checkpoint.
func ReadNativeCheckpointJSON(directory, name string, value any) error {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer root.Close()

	return readNativeCheckpointJSON(root, name, value)
}

func readNativeCheckpointJSON(root *os.Root, name string, value any) error {
	f, err := openCheckpointFile(root, name)
	if err != nil {
		return err
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxCheckpointMetadata+1))
	if err != nil {
		return err
	}

	if len(data) > maxCheckpointMetadata {
		return fmt.Errorf("checkpoint metadata %q exceeds size limit", name)
	}

	return json.Unmarshal(data, value)
}

func applyNativeCheckpointChanges(directory, mountPoint string) error {
	source, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer source.Close()

	var deletions []string
	if err := readNativeCheckpointJSON(
		source,
		metadata.DeletedFilesFile,
		&deletions,
	); err != nil &&
		!errors.Is(err, os.ErrNotExist) {
		return err
	}

	for i, path := range deletions {
		deletions[i] = filepath.Clean(strings.TrimPrefix(path, "/"))
		if deletions[i] == "." || !filepath.IsLocal(deletions[i]) {
			return fmt.Errorf("invalid deleted checkpoint path %q", path)
		}
	}

	diff, err := openCheckpointFile(source, metadata.RootFsDiffTar)
	if err == nil {
		defer diff.Close()

		if err := chrootarchive.Untar(diff, mountPoint, nil); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	target, err := os.OpenRoot(mountPoint)
	if err != nil {
		return err
	}
	defer target.Close()

	for _, path := range deletions {
		if err := target.RemoveAll(path); err != nil {
			return err
		}
	}

	return nil
}

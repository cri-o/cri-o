package lib

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	metadata "github.com/checkpoint-restore/checkpointctl/lib"
	"go.podman.io/storage/pkg/archive"
)

// createRootFsDiffTar mirrors crutils.CRCreateRootFsDiffTar: it walks the
// container rootfs changes and creates up to two files in destination:
//   - metadata.RootFsDiffTar contains all added and modified files
//   - metadata.DeletedFilesFile contains the list of deleted files
//
// Unlike the upstream helper, which stats file.Path on the host, modified
// files are resolved relative to the container's mountPoint. A modified
// container path missing on the host (or a symlink leaving the container
// rootfs) would otherwise be silently dropped from the checkpoint archive.
//
// Changes to directories (owner, mode) are not handled.
func createRootFsDiffTar(
	changes *[]archive.Change,
	mountPoint, destination string,
) (includeFiles []string, err error) {
	if len(*changes) == 0 {
		return includeFiles, nil
	}

	var (
		rootfsIncludeFiles []string
		rootfsExcludeFiles []string
		deletedFiles       []string
	)

	rootfsDiffPath := filepath.Join(destination, metadata.RootFsDiffTar)

	for _, file := range *changes {
		if file.Kind == archive.ChangeDelete {
			deletedFiles = append(deletedFiles, file.Path)

			continue
		}

		if file.Kind == archive.ChangeAdd {
			if unrestorableSymlink(mountPoint, file.Path) {
				rootfsExcludeFiles = append(rootfsExcludeFiles, file.Path)
			} else {
				rootfsIncludeFiles = append(rootfsIncludeFiles, file.Path)
			}

			continue
		}

		fileName, err := os.Lstat(filepath.Join(mountPoint, file.Path))
		if err != nil {
			continue
		}

		if fileName.IsDir() || file.Kind != archive.ChangeModify {
			continue
		}

		if unrestorableSymlink(mountPoint, file.Path) {
			rootfsExcludeFiles = append(rootfsExcludeFiles, file.Path)

			continue
		}

		rootfsIncludeFiles = append(rootfsIncludeFiles, file.Path)
	}

	if len(rootfsIncludeFiles) > 0 {
		rootfsTar, err := archive.TarWithOptions(mountPoint, &archive.TarOptions{
			Compression:      archive.Uncompressed,
			IncludeSourceDir: true,
			IncludeFiles:     rootfsIncludeFiles,
			ExcludePatterns:  tarExcludePatterns(mountPoint, rootfsExcludeFiles),
		})
		if err != nil {
			return includeFiles, fmt.Errorf(
				"exporting root file-system diff to %q: %w",
				rootfsDiffPath,
				err,
			)
		}

		// TarWithOptions streams through an io.Pipe; without a close, a
		// failed create or copy below leaves the producer goroutine blocked
		// on the pipe write.
		defer rootfsTar.Close()

		rootfsDiffFile, err := os.Create(rootfsDiffPath)
		if err != nil {
			return includeFiles, fmt.Errorf(
				"creating root file-system diff file %q: %w",
				rootfsDiffPath,
				err,
			)
		}

		defer rootfsDiffFile.Close()

		if _, err = io.Copy(rootfsDiffFile, rootfsTar); err != nil {
			return includeFiles, err
		}

		includeFiles = append(includeFiles, metadata.RootFsDiffTar)
	}

	if len(deletedFiles) == 0 {
		return includeFiles, nil
	}

	if _, err := metadata.WriteJSONFile(
		deletedFiles,
		destination,
		metadata.DeletedFilesFile,
	); err != nil {
		return includeFiles, nil
	}

	includeFiles = append(includeFiles, metadata.DeletedFilesFile)

	return includeFiles, nil
}

// unrestorableSymlink reports whether path resolves under mountPoint to a
// symlink the restore extractor would reject. The extractor recreates link
// entries verbatim but aborts the whole restore when a link target resolves
// outside the extraction root (vendor/go.podman.io/storage/pkg/archive
// createTarFile). Dropping only those entries keeps every restorable link in
// the archive instead of shipping one that fails the restore outright.
// Anything that is not a symlink, cannot be examined, or stays in scope keeps
// upstream's unconditional inclusion.
//
// Containment is checked component-wise: the extractor resolves the stored
// link name under its own extraction root, so a target escaping mountPoint
// escapes there too — while a sibling directory merely sharing mountPoint's
// name prefix is still outside.
func unrestorableSymlink(mountPoint, path string) bool {
	hostPath := filepath.Join(mountPoint, path)

	info, err := os.Lstat(hostPath)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return false
	}

	target, err := os.Readlink(hostPath)
	if err != nil {
		return false
	}

	rel, err := filepath.Rel(
		mountPoint,
		filepath.Join(filepath.Dir(hostPath), target),
	)

	return err != nil || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// tarExcludePatterns converts rejected change paths into
// TarOptions.ExcludePatterns entries. IncludeFiles does not confine the
// walk: an included directory is archived recursively, so a rejected
// symlink inside it is still written into the diff unless it is excluded
// here. The pattern matcher anchors each cleaned pattern as ^pat(/.*)?$
// but treats a leading '!' as re-inclusion and lets * ? and regexp
// metacharacters through, so paths are made mountPoint-relative and
// escaped to match literally.
func tarExcludePatterns(mountPoint string, paths []string) []string {
	patterns := make([]string, 0, len(paths))

	for _, path := range paths {
		rel, err := filepath.Rel(mountPoint, filepath.Join(mountPoint, path))
		if err != nil {
			continue
		}

		patterns = append(patterns, tarExcludePattern(rel))
	}

	return patterns
}

// tarExcludePattern escapes one mountPoint-relative path into an exact-match
// exclusion pattern. NewPatternMatcher trims whitespace from each pattern
// before compiling it, so a path beginning or ending in whitespace would
// silently yield the pattern for the trimmed name — leaving the real entry
// unmatched (and overmatching a sibling whose name is the trimmed path).
// Whitespace at either edge is emitted as regexp hex escapes, which the
// matcher's scanner passes through verbatim and the compiled pattern then
// matches as the literal bytes.
func tarExcludePattern(rel string) string {
	runes := []rune(rel)

	lead := 0
	for lead < len(runes) && unicode.IsSpace(runes[lead]) {
		lead++
	}

	trail := len(runes)
	for trail > lead && unicode.IsSpace(runes[trail-1]) {
		trail--
	}

	var b strings.Builder

	for i, c := range runes {
		switch {
		case i < lead || i >= trail:
			if c <= 0xff {
				fmt.Fprintf(&b, `\x%02x`, c)
			} else {
				fmt.Fprintf(&b, `\x{%x}`, c)
			}
		case strings.ContainsRune(`\.+*?()[]{}|^$!`, c):
			b.WriteByte('\\')
			b.WriteRune(c)
		default:
			b.WriteRune(c)
		}
	}

	return b.String()
}

package lib

import (
	"archive/tar"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	metadata "github.com/checkpoint-restore/checkpointctl/lib"
	"go.podman.io/storage/pkg/archive"
	"go.podman.io/storage/pkg/idtools"
)

// TestCreateRootFsDiffTar verifies that modified container files are
// exported into the rootfs diff even when the modified path does not exist
// on the host (e.g. /etc/apk/world on a non-Alpine host).
func TestCreateRootFsDiffTar(t *testing.T) {
	t.Parallel()

	mountPoint := t.TempDir()
	destination := t.TempDir()

	for name, contents := range map[string]string{
		"etc/apk/world": "modified in container",
		"new-file":      "added in container",
	} {
		path := filepath.Join(mountPoint, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("creating %s: %v", path, err)
		}

		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatalf("writing %s: %v", path, err)
		}
	}

	// A modified directory must not be added to the diff. /opt/empty-dir has
	// no other change under it, so it can only show up in the tar if the
	// directory itself was wrongly included.
	if err := os.MkdirAll(filepath.Join(mountPoint, "opt", "empty-dir"), 0o755); err != nil {
		t.Fatalf("creating empty dir: %v", err)
	}

	// A symlink whose target resolves outside the container rootfs is dropped
	// from the diff for both ChangeModify and ChangeAdd: the storage
	// extractor recreates link entries verbatim but aborts the whole restore
	// on an out-of-scope target (archive.createTarFile's "invalid symlink"),
	// so shipping such an entry would break the restore instead of merely
	// omitting one file. Links staying inside the rootfs — relative or
	// absolute — are still exported with their link text.
	// prefix-sibling-link resolves into a sibling directory whose name only
	// shares mountPoint's string prefix: outside the rootfs, even though a
	// plain HasPrefix check would call it inside.
	siblingTarget := filepath.Join(
		filepath.Dir(mountPoint),
		filepath.Base(mountPoint)+"-other",
		"target",
	)
	if err := os.MkdirAll(filepath.Dir(siblingTarget), 0o755); err != nil {
		t.Fatalf("creating sibling dir: %v", err)
	}

	if err := os.WriteFile(siblingTarget, []byte("outside"), 0o644); err != nil {
		t.Fatalf("writing sibling target: %v", err)
	}

	symlinks := map[string]string{
		"checkpoint-link":     "../checkpoint-nonexistent-target", // escapes from the root
		"etc/escaping-subdir": "../../outside-target",             // escapes from a subdir
		"add-escaping-link":   "../added-outside",                 // escapes, added kind
		"prefix-sibling-link": "../" + filepath.Base(mountPoint) + "-other/target",
		"keep-link":           "etc/apk/world",  // relative, stays in rootfs
		"abs-link":            "/etc/apk/world", // absolute, stays in rootfs
	}
	for name, target := range symlinks {
		path := filepath.Join(mountPoint, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("creating dir for %s: %v", name, err)
		}

		if err := os.Symlink(target, path); err != nil {
			t.Fatalf("creating symlink %s: %v", name, err)
		}
	}

	// An added directory is included in the diff and the tar writer walks
	// it recursively: a rejected link inside it is archived anyway unless
	// it is excluded explicitly. spec+[i]al-link also proves the exclusion
	// pattern escapes the archive matcher's wildcard/regexp metacharacters.
	// "trail" and "trail " are a deliberate sibling pair: NewPatternMatcher
	// trims every exclusion pattern, so an unencoded pattern for the
	// rejected link "trail " would match the regular file "trail" while
	// letting the real link through.
	newdirRegular := filepath.Join(mountPoint, "newdir", "regular.txt")
	if err := os.MkdirAll(filepath.Dir(newdirRegular), 0o755); err != nil {
		t.Fatalf("creating newdir: %v", err)
	}

	for _, name := range []string{"regular.txt", "trail"} {
		if err := os.WriteFile(
			filepath.Join(mountPoint, "newdir", name),
			[]byte("added dir contents"),
			0o644,
		); err != nil {
			t.Fatalf("writing newdir file %s: %v", name, err)
		}
	}

	for _, name := range []string{"link", "spec+[i]al-link", "link ", "trail "} {
		if err := os.Symlink(
			"../../escape-target",
			filepath.Join(mountPoint, "newdir", name),
		); err != nil {
			t.Fatalf("creating newdir symlink %s: %v", name, err)
		}
	}

	changes := []archive.Change{
		{Kind: archive.ChangeModify, Path: "/etc/apk/world"},
		{Kind: archive.ChangeModify, Path: "/etc"},
		{Kind: archive.ChangeModify, Path: "/opt/empty-dir"},
		{Kind: archive.ChangeModify, Path: "/checkpoint-link"},
		{Kind: archive.ChangeModify, Path: "/etc/escaping-subdir"},
		{Kind: archive.ChangeModify, Path: "/prefix-sibling-link"},
		{Kind: archive.ChangeModify, Path: "/keep-link"},
		{Kind: archive.ChangeModify, Path: "/abs-link"},
		{Kind: archive.ChangeAdd, Path: "/new-file"},
		{Kind: archive.ChangeAdd, Path: "/add-escaping-link"},
		{Kind: archive.ChangeAdd, Path: "/newdir"},
		{Kind: archive.ChangeAdd, Path: "/newdir/regular.txt"},
		{Kind: archive.ChangeAdd, Path: "/newdir/trail"},
		{Kind: archive.ChangeAdd, Path: "/newdir/link"},
		{Kind: archive.ChangeAdd, Path: "/newdir/spec+[i]al-link"},
		{Kind: archive.ChangeAdd, Path: "/newdir/link "},
		{Kind: archive.ChangeAdd, Path: "/newdir/trail "},
		{Kind: archive.ChangeDelete, Path: "/old-file"},
	}

	includeFiles, err := createRootFsDiffTar(&changes, mountPoint, destination)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, want := range []string{metadata.RootFsDiffTar, metadata.DeletedFilesFile} {
		if !slices.Contains(includeFiles, want) {
			t.Errorf("expected includeFiles to contain %q, got %v", want, includeFiles)
		}
	}

	rootfsDiff, err := os.Open(filepath.Join(destination, metadata.RootFsDiffTar))
	if err != nil {
		t.Fatalf("opening %s: %v", metadata.RootFsDiffTar, err)
	}
	defer rootfsDiff.Close()

	tarEntries := map[string]*tar.Header{}
	reader := tar.NewReader(rootfsDiff)

	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}

		if err != nil {
			t.Fatalf("reading %s: %v", metadata.RootFsDiffTar, err)
		}

		tarEntries[filepath.Clean(header.Name)] = header
	}

	for _, want := range []string{
		"etc/apk/world",
		"new-file",
		"keep-link",
		"abs-link",
		"newdir",
		"newdir/regular.txt",
		"newdir/trail",
	} {
		if tarEntries[want] == nil {
			t.Errorf(
				"expected %s to contain %q, got %v",
				metadata.RootFsDiffTar,
				want,
				slices.Sorted(maps.Keys(tarEntries)),
			)
		}
	}

	for name, target := range map[string]string{
		"keep-link": "etc/apk/world",
		"abs-link":  "/etc/apk/world",
	} {
		if link := tarEntries[name]; link != nil &&
			(link.Typeflag != tar.TypeSymlink || link.Linkname != target) {
			t.Errorf(
				"expected %s to be a symlink to %s, got type %d link %q",
				name,
				target,
				link.Typeflag,
				link.Linkname,
			)
		}
	}

	for _, unwanted := range []string{
		"etc",
		"opt/empty-dir",
		"checkpoint-link",
		"etc/escaping-subdir",
		"add-escaping-link",
		"prefix-sibling-link",
		"newdir/link",
		"newdir/spec+[i]al-link",
		"newdir/link ",
		"newdir/trail ",
	} {
		if tarEntries[unwanted] != nil {
			t.Errorf(
				"expected %s to not contain entry %q",
				metadata.RootFsDiffTar,
				unwanted,
			)
		}
	}

	// The restore extractor resolves each entry under its own extraction
	// root, which never equals the export mountPoint. Untar the produced
	// diff into a different directory and require success: an escaping
	// symlink would abort the whole restore with the extractor's "invalid
	// symlink" breakout error, so a clean untar proves every exported entry
	// is restorable under a foreign root.
	restoreDir := t.TempDir()

	restoreSrc, err := os.Open(filepath.Join(destination, metadata.RootFsDiffTar))
	if err != nil {
		t.Fatalf("reopening %s: %v", metadata.RootFsDiffTar, err)
	}
	defer restoreSrc.Close()

	if err := archive.Untar(restoreSrc, restoreDir, &archive.TarOptions{
		// Tests run unprivileged: skip per-entry lchown and map container
		// root onto the test uid/gid so MkdirAllAndChownNew chowns to self.
		// Neither affects the extractor's breakout check under test.
		// The tar headers carry the fixtures' real owner ids, so the maps
		// must also cover ids outside the root range — remapIDs maps every
		// entry regardless of NoLchown and fails on an unmapped id.
		NoLchown: true,
		UIDMaps: []idtools.IDMap{
			{ContainerID: 0, HostID: os.Geteuid(), Size: 65536},
			{ContainerID: os.Geteuid(), HostID: os.Geteuid(), Size: 1},
		},
		GIDMaps: []idtools.IDMap{
			{ContainerID: 0, HostID: os.Getegid(), Size: 65536},
			{ContainerID: os.Getegid(), HostID: os.Getegid(), Size: 1},
		},
	}); err != nil {
		t.Fatalf("restoring %s under a different root: %v", metadata.RootFsDiffTar, err)
	}

	for name, target := range map[string]string{
		"keep-link": "etc/apk/world",
		"abs-link":  "/etc/apk/world",
	} {
		link, err := os.Readlink(filepath.Join(restoreDir, name))
		if err != nil {
			t.Fatalf("reading restored link %s: %v", name, err)
		}

		if link != target {
			t.Errorf("expected restored %s to point at %q, got %q", name, target, link)
		}
	}

	var deletedFiles []string
	if _, err := metadata.ReadJSONFile(
		&deletedFiles,
		destination,
		metadata.DeletedFilesFile,
	); err != nil {
		t.Fatalf("reading %s: %v", metadata.DeletedFilesFile, err)
	}

	if !slices.Equal(deletedFiles, []string{"/old-file"}) {
		t.Errorf("expected deleted files [\"/old-file\"], got %v", deletedFiles)
	}
}

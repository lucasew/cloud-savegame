package backup_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lucasew/cloud-savegame/internal/backup"
	"github.com/lucasew/cloud-savegame/internal/config"
)

// requireNewsContaining fails unless some NewsList entry contains every one of
// the given substrings. It mirrors the multi-condition checks the tests need
// while keeping the failure output readable.
func requireNewsContaining(t *testing.T, news []string, substrings ...string) {
	t.Helper()
	for _, msg := range news {
		matches := true
		for _, sub := range substrings {
			if !strings.Contains(msg, sub) {
				matches = false
				break
			}
		}
		if matches {
			return
		}
	}
	t.Fatalf("no news entry contains %q; got %v", substrings, news)
}

// assertNoNewsContaining asserts that no NewsList entry contains substr.
func assertNoNewsContaining(t *testing.T, news []string, substr string) {
	t.Helper()
	for _, msg := range news {
		assert.NotContains(t, msg, substr)
	}
}

func TestIsPathIgnored(t *testing.T) {
	ignoreMe := filepath.Join(t.TempDir(), "ignore", "me")
	alsoIgnore := filepath.Join(t.TempDir(), "also", "ignore")

	eng := &backup.Engine{
		IgnoredPaths: []string{ignoreMe, alsoIgnore},
	}

	subfile := filepath.Join(ignoreMe, "subfile")
	assert.True(t, eng.IsPathIgnored(subfile), "expected %s to be ignored", subfile)
	assert.True(t, eng.IsPathIgnored(ignoreMe), "expected exact ignored path %s to be ignored", ignoreMe)
	keepMe := filepath.Join(t.TempDir(), "keep", "me")
	assert.False(t, eng.IsPathIgnored(keepMe), "expected %s to be kept", keepMe)

	// Sibling prefix must not match: ignore "/foo" must not ignore "/foobar"
	root := t.TempDir()
	prefix := filepath.Join(root, "foo")
	sibling := filepath.Join(root, "foobar", "nested")
	require.NoError(t, os.MkdirAll(sibling, 0o755))
	engSibling := &backup.Engine{IgnoredPaths: []string{prefix}}
	assert.False(t, engSibling.IsPathIgnored(sibling),
		"expected sibling path %s not to match ignore prefix %s", sibling, prefix)
}

func TestIngestPathSecurity(t *testing.T) {
	outDir := t.TempDir()
	eng := backup.NewEngine(config.New(), nil, nil, outDir)

	basePath := filepath.Join(t.TempDir(), "safe", "base")
	unsafePath := filepath.Join(basePath, "..", "..", "unsafe")

	eng.IngestPath(t.Context(), "app", "rule", unsafePath, false, basePath)

	require.NotEmpty(t, eng.NewsList, "expected security warning for unsafe path traversal")
	assert.Contains(t, eng.NewsList[0], "resolves outside of its base")
}

// withDeletedCWD runs fn after chdir into a directory that is then removed so
// filepath.Abs of relative paths fails (Getwd cannot resolve the cwd).
func withDeletedCWD(t *testing.T, fn func()) {
	t.Helper()
	gone := filepath.Join(t.TempDir(), "gone")
	require.NoError(t, os.Mkdir(gone, 0o755))
	t.Chdir(gone)
	require.NoError(t, os.Remove(gone))
	fn()
}

// unreadableDir creates a mode-000 directory and restores permissions on cleanup.
func unreadableDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "blocked")
	require.NoError(t, os.Mkdir(dir, 0o000))
	t.Cleanup(func() {
		assert.NoError(t, os.Chmod(dir, 0o755), "restore perms %s", dir)
	})
	return dir
}

// skipUnlessInaccessible skips when err is nil or NotExist so permission-only
// cases are not asserted on platforms that cannot produce them.
func skipUnlessInaccessible(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Skip("path is accessible; cannot exercise inaccessible case")
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("platform reports NotExist for unreadable parent; cannot exercise")
	}
}

// fileBlocker writes a regular file used as a path component so MkdirAll under it fails.
func fileBlocker(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "blocker")
	require.NoError(t, os.WriteFile(p, []byte("not a dir"), 0o644))
	return p
}

func TestIngestPathFailsClosedWhenAbsFails(t *testing.T) {
	// Security checks must not be skipped when filepath.Abs cannot resolve.
	outDir := t.TempDir()
	eng := backup.NewEngine(config.New(), nil, nil, outDir)

	withDeletedCWD(t, func() {
		eng.IngestPath(t.Context(), "app", "rule", "relative/path", false, "relative/base")
	})

	require.NotEmpty(t, eng.NewsList, "expected security warning when path Abs fails")
	assert.Contains(t, eng.NewsList[0], "cannot resolve")
}

// TestCopyItemSurfacesLstatErrors checks that a source path whose Lstat fails
// for a reason other than NotExist produces WarningNews instead of looking
// like "nothing to copy".
func TestCopyItemSurfacesLstatErrors(t *testing.T) {
	// Child under an unreadable parent: Lstat fails with permission (not NotExist).
	secret := filepath.Join(unreadableDir(t), "save.dat")
	_, err := os.Lstat(secret)
	skipUnlessInaccessible(t, err)

	outDir := t.TempDir()
	dest := filepath.Join(outDir, "app", "rule", "save.dat")
	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	eng.CopyItem(secret, dest, outDir, 0)

	require.NotEmpty(t, eng.NewsList, "expected WarningNews when CopyItem cannot Lstat source")
	assert.Contains(t, eng.NewsList[0], "Failed to access path")
	assert.Contains(t, eng.NewsList[0], secret)
}

// TestCopyItemMissingPathIsSilent checks that a missing source does not warn.
func TestCopyItemMissingPathIsSilent(t *testing.T) {
	outDir := t.TempDir()
	missing := filepath.Join(t.TempDir(), "no-such-file")
	dest := filepath.Join(outDir, "app", "rule", "file")
	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	eng.CopyItem(missing, dest, outDir, 0)

	assertNoNewsContaining(t, eng.NewsList, "Failed to access path")
}

// TestCopyItemSurfacesReadDirErrors checks that a directory whose contents
// cannot be listed produces WarningNews instead of a silent partial copy.
func TestCopyItemSurfacesReadDirErrors(t *testing.T) {
	blocked := unreadableDir(t)
	_, err := os.ReadDir(blocked)
	skipUnlessInaccessible(t, err)

	outDir := t.TempDir()
	dest := filepath.Join(outDir, "app", "rule")
	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	eng.CopyItem(blocked, dest, outDir, 0)

	require.NotEmpty(t, eng.NewsList, "expected WarningNews when CopyItem cannot ReadDir source")
	assert.Contains(t, eng.NewsList[0], "Failed to list directory")
	assert.Contains(t, eng.NewsList[0], blocked)
}

// TestIngestPathSurfacesInaccessibleStat checks that a concrete rule path
// whose Stat fails for a reason other than NotExist produces WarningNews
// instead of looking like "game not installed".
func TestIngestPathSurfacesInaccessibleStat(t *testing.T) {
	// Child under an unreadable parent: Stat fails with permission (not NotExist).
	blocked := unreadableDir(t)
	secret := filepath.Join(blocked, "save.dat")
	_, err := os.Stat(secret)
	skipUnlessInaccessible(t, err)

	outDir := t.TempDir()
	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	// basePath empty would reject absolute pathStr; pass base so security allows it.
	eng.IngestPath(t.Context(), "test-app", "saves", secret, true, blocked)

	require.NotEmpty(t, eng.NewsList, "expected WarningNews when IngestPath cannot Stat rule path")
	msg := eng.NewsList[0]
	assert.Contains(t, msg, "inaccessible")
	assert.Contains(t, msg, secret)
	assert.Contains(t, msg, "test-app")
}

// TestIngestPathMissingPathIsSilent checks that a missing concrete path
// (game not installed) does not produce a warning.
func TestIngestPathMissingPathIsSilent(t *testing.T) {
	outDir := t.TempDir()
	base := t.TempDir()
	missing := filepath.Join(base, "no-such-save")
	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	eng.IngestPath(t.Context(), "test-app", "saves", missing, true, base)

	assertNoNewsContaining(t, eng.NewsList, "inaccessible")
}

// TestSearchForHomesSurfacesReadDirErrors checks that a directory whose
// contents cannot be listed produces WarningNews instead of looking like
// "no homes under this path".
func TestSearchForHomesSurfacesReadDirErrors(t *testing.T) {
	blocked := unreadableDir(t)
	_, err := os.ReadDir(blocked)
	skipUnlessInaccessible(t, err)

	outDir := t.TempDir()
	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	homes := eng.SearchForHomes(blocked, 3)

	assert.Empty(t, homes, "expected no homes from unreadable dir")
	require.NotEmpty(t, eng.NewsList, "expected WarningNews when SearchForHomes cannot ReadDir")
	assert.Contains(t, eng.NewsList[0], "searching for homes")
	assert.Contains(t, eng.NewsList[0], blocked)
}

// TestSearchForHomesSurfacesLstatErrors checks that a search start path whose
// Lstat fails for a reason other than NotExist produces WarningNews instead
// of looking like "no homes here".
func TestSearchForHomesSurfacesLstatErrors(t *testing.T) {
	// Child under an unreadable parent: Lstat fails with permission (not NotExist).
	secret := filepath.Join(unreadableDir(t), "nested-home")
	_, err := os.Lstat(secret)
	skipUnlessInaccessible(t, err)

	outDir := t.TempDir()
	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	homes := eng.SearchForHomes(secret, 3)

	assert.Empty(t, homes, "expected no homes from inaccessible path")
	require.NotEmpty(t, eng.NewsList, "expected WarningNews when SearchForHomes cannot Lstat start path")
	assert.Contains(t, eng.NewsList[0], "Failed to access path")
	assert.Contains(t, eng.NewsList[0], secret)
}

// TestSearchForHomesMissingPathIsSilent checks that a missing start path does
// not produce a warning (normal when a search root is absent).
func TestSearchForHomesMissingPathIsSilent(t *testing.T) {
	outDir := t.TempDir()
	missing := filepath.Join(t.TempDir(), "no-such-home-root")
	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	homes := eng.SearchForHomes(missing, 3)

	assert.Empty(t, homes, "expected no homes from missing path")
	assertNoNewsContaining(t, eng.NewsList, "Failed to access path")
}

// TestSearchForHomesSurfacesMarkerStatErrors checks that when .config/AppData
// cannot be Stat'd for a reason other than NotExist, SearchForHomes surfaces
// WarningNews instead of treating the dir as "no home markers".
func TestSearchForHomesSurfacesMarkerStatErrors(t *testing.T) {
	// Unreadable directory: Lstat of the dir itself succeeds, but Stat of
	// children (.config / AppData) fails with permission denied.
	blocked := unreadableDir(t)
	marker := filepath.Join(blocked, ".config")
	_, err := os.Stat(marker)
	skipUnlessInaccessible(t, err)

	outDir := t.TempDir()
	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	homes := eng.SearchForHomes(blocked, 1)

	assert.Empty(t, homes, "expected no homes from unreadable dir")
	requireNewsContaining(t, eng.NewsList, "home marker", blocked)
}

// TestSearchForHomesMissingMarkersAreSilent checks that a readable dir without
// .config or AppData does not warn about missing home markers.
func TestSearchForHomesMissingMarkersAreSilent(t *testing.T) {
	root := t.TempDir()
	// Intermediate directory with neither marker.
	mid := filepath.Join(root, "not-a-home")
	require.NoError(t, os.Mkdir(mid, 0o755))
	eng := backup.NewEngine(config.New(), nil, nil, t.TempDir())
	homes := eng.SearchForHomes(mid, 1)

	assert.Empty(t, homes, "expected no homes without markers")
	assertNoNewsContaining(t, eng.NewsList, "home marker")
}

// TestBackupItemSurfacesMkdirErrors checks that failure to create __backup__
// produces WarningNews instead of only a slog line the end-of-run summary
// would miss (important for --backlink when preserving the original path).
func TestBackupItemSurfacesMkdirErrors(t *testing.T) {
	// outputDir is a regular file: MkdirAll(__backup__) under it must fail.
	outFile := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(outFile, []byte("x"), 0o644))
	item := filepath.Join(t.TempDir(), "original.dat")
	require.NoError(t, os.WriteFile(item, []byte("payload"), 0o644))

	eng := backup.NewEngine(config.New(), nil, nil, outFile)
	eng.BackupItem(item, outFile)

	require.NotEmpty(t, eng.NewsList, "expected WarningNews when BackupItem cannot create __backup__")
	msg := eng.NewsList[0]
	assert.Contains(t, msg, "Failed to create backup directory")
	assert.Contains(t, msg, item)
	// Original must still exist (move never happened).
	assert.FileExists(t, item, "original should remain when backup dir creation fails")
}

// TestBackupItemSurfacesRenameErrors checks that a failed move into __backup__
// produces WarningNews instead of only a slog line.
func TestBackupItemSurfacesRenameErrors(t *testing.T) {
	outDir := t.TempDir()
	// Source under an unreadable parent: Rename fails after __backup__ exists.
	blocked := filepath.Join(t.TempDir(), "blocked")
	require.NoError(t, os.Mkdir(blocked, 0o755))
	item := filepath.Join(blocked, "original.dat")
	require.NoError(t, os.WriteFile(item, []byte("payload"), 0o644))
	// Drop execute on parent so rename of the child fails on typical Unix.
	require.NoError(t, os.Chmod(blocked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o755) })

	// Preflight: Rename must actually fail on this platform.
	probeTarget := filepath.Join(outDir, "probe")
	if err := os.Rename(item, probeTarget); err == nil {
		_ = os.Rename(probeTarget, item)
		t.Skip("rename succeeded despite blocked parent; cannot exercise rename failure")
	}

	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	eng.BackupItem(item, outDir)

	require.NotEmpty(t, eng.NewsList, "expected WarningNews when BackupItem cannot rename item")
	msg := eng.NewsList[0]
	assert.Contains(t, msg, "Failed to move")
	assert.Contains(t, msg, item)
}

// TestBackupItemSuccessReportsMove checks the intentional news line on success.
func TestBackupItemSuccessReportsMove(t *testing.T) {
	outDir := t.TempDir()
	item := filepath.Join(t.TempDir(), "original.dat")
	require.NoError(t, os.WriteFile(item, []byte("payload"), 0o644))

	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	eng.BackupItem(item, outDir)

	require.Len(t, eng.NewsList, 1, "expected one news entry on success")
	assert.Contains(t, eng.NewsList[0], "Moved potentially conflicting item")
	assert.NoFileExists(t, item, "original should have been moved")

	entries, err := os.ReadDir(filepath.Join(outDir, "__backup__"))
	require.NoError(t, err, "backup dir")
	assert.Len(t, entries, 1, "expected one backup file")
}

// TestCopyItemSurfacesCopyErrors checks that a failed file copy produces
// WarningNews instead of only a slog line the end-of-run summary would miss.
func TestCopyItemSurfacesCopyErrors(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "save.dat")
	require.NoError(t, os.WriteFile(src, []byte("payload"), 0o644))

	outDir := t.TempDir()
	// Read-only destination directory: Create of the target file fails.
	roDir := filepath.Join(outDir, "ro")
	require.NoError(t, os.Mkdir(roDir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })

	dest := filepath.Join(roDir, "save.dat")
	// Preflight: Create must actually fail on this platform (not root).
	if f, err := os.Create(dest); err == nil {
		_ = f.Close()
		_ = os.Remove(dest)
		t.Skip("destination is creatable; cannot exercise copy failure")
	}

	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	eng.CopyItem(src, dest, outDir, 0)

	require.NotEmpty(t, eng.NewsList, "expected WarningNews when copyFile fails")
	msg := eng.NewsList[0]
	assert.Contains(t, msg, "Failed to copy")
	assert.Contains(t, msg, src)
	assert.Contains(t, msg, dest)
}

// TestCopyItemSurfacesDirMkdirErrors checks that failure to create the
// destination directory produces WarningNews instead of only a slog line.
func TestCopyItemSurfacesDirMkdirErrors(t *testing.T) {
	src := filepath.Join(t.TempDir(), "saves")
	require.NoError(t, os.Mkdir(src, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "slot1.dat"), []byte("x"), 0o644))

	outDir := t.TempDir()
	// Destination parent is a regular file: MkdirAll(destination) must fail.
	dest := filepath.Join(fileBlocker(t, outDir), "saves")

	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	eng.CopyItem(src, dest, outDir, 0)

	require.NotEmpty(t, eng.NewsList, "expected WarningNews when CopyItem cannot mkdir destination dir")
	msg := eng.NewsList[0]
	assert.Contains(t, msg, "Failed to create destination directory")
	assert.Contains(t, msg, dest)
	assert.Contains(t, msg, src)
}

// TestCopyItemSurfacesFileParentMkdirErrors checks that failure to create
// a file destination's parent produces WarningNews instead of only a slog line.
func TestCopyItemSurfacesFileParentMkdirErrors(t *testing.T) {
	src := filepath.Join(t.TempDir(), "save.dat")
	require.NoError(t, os.WriteFile(src, []byte("payload"), 0o644))

	outDir := t.TempDir()
	// Parent path is a regular file: MkdirAll(Dir(dest)) must fail.
	dest := filepath.Join(fileBlocker(t, outDir), "nested", "save.dat")

	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	eng.CopyItem(src, dest, outDir, 0)

	require.NotEmpty(t, eng.NewsList, "expected WarningNews when CopyItem cannot mkdir destination parent")
	msg := eng.NewsList[0]
	assert.Contains(t, msg, "Failed to create destination parent")
	assert.Contains(t, msg, src)
	assert.Contains(t, msg, filepath.Dir(dest))
}

// TestIngestPathBacklinkSurfacesMkdirErrors checks that failure to create the
// origin parent for --backlink produces WarningNews instead of only a slog line.
func TestIngestPathBacklinkSurfacesMkdirErrors(t *testing.T) {
	outDir := t.TempDir()
	base := t.TempDir()
	// pathStr's parent is a regular file: MkdirAll(parent) must fail.
	pathStr := filepath.Join(fileBlocker(t, base), "nested", "save.dat")

	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	eng.Backlink = true
	// basePath required so absolute pathStr is not rejected by security checks.
	// topLevel=true exercises backlink even when the origin path is missing.
	eng.IngestPath(t.Context(), "app", "rule", pathStr, true, base)

	requireNewsContaining(t, eng.NewsList, "Failed to create parent directory", pathStr)
}

// TestIngestPathBacklinkSurfacesSymlinkErrors checks that a failed os.Symlink
// during --backlink produces WarningNews instead of only a slog line.
func TestIngestPathBacklinkSurfacesSymlinkErrors(t *testing.T) {
	outDir := t.TempDir()
	base := t.TempDir()
	// Parent is read-only so Symlink into it fails after MkdirAll is a no-op
	// (parent already exists).
	parent := filepath.Join(base, "origin-parent")
	require.NoError(t, os.Mkdir(parent, 0o755))
	pathStr := filepath.Join(parent, "save.dat")
	require.NoError(t, os.Chmod(parent, 0o555))
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })

	// Preflight: Symlink must actually fail on this platform (not root).
	if err := os.Symlink(outDir, pathStr); err == nil {
		_ = os.Remove(pathStr)
		t.Skip("symlink succeeded on read-only parent; cannot exercise failure")
	}

	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	eng.Backlink = true
	eng.IngestPath(t.Context(), "app", "rule", pathStr, true, base)

	linkTarget := filepath.Join(outDir, "app", "rule")
	requireNewsContaining(t, eng.NewsList, "Failed to create backlink", pathStr, linkTarget)
}

// TestIngestPathBacklinkRepairsStaleSymlinkWithTrailingSlash reproduces the
// repo-moved edge case: an origin symlink points to the old output location and
// the rule path has a trailing slash. Lstat on "link/" follows the (now broken)
// link, so the stale symlink must still be detected, removed, and repointed.
func TestIngestPathBacklinkRepairsStaleSymlinkWithTrailingSlash(t *testing.T) {
	outDir := t.TempDir()
	base := t.TempDir()

	linkTarget := filepath.Join(outDir, "app", "rule")
	require.NoError(t, os.MkdirAll(linkTarget, 0o755))

	parent := filepath.Join(base, "origin")
	require.NoError(t, os.Mkdir(parent, 0o755))
	// Broken symlink left behind by a previous run whose output repo moved.
	pathStr := filepath.Join(parent, "profiles") + string(os.PathSeparator)
	require.NoError(t, os.Symlink(filepath.Join(base, "old-repo", "saves"), filepath.Join(parent, "profiles")))

	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	eng.Backlink = true
	eng.IngestPath(t.Context(), "app", "rule", pathStr, true, base)

	got, err := os.Readlink(filepath.Join(parent, "profiles"))
	require.NoError(t, err, "expected a repaired symlink")
	assert.Equal(t, linkTarget, got, "stale symlink still points to the old location")
	assertNoNewsContaining(t, eng.NewsList, "file exists")
}

// TestBackupItemFallsBackOnCrossDevice verifies that a save directory on
// another filesystem (EXDEV from rename) is copied before the original is
// removed. The rename hook is injected on the Engine, not a package global.
func TestBackupItemFallsBackOnCrossDevice(t *testing.T) {
	outDir := t.TempDir()
	src := filepath.Join(t.TempDir(), "saves")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "nested"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "nested", "a.sav"), []byte("payload"), 0o644))

	eng := backup.NewEngine(config.New(), nil, nil, outDir)
	eng.Rename = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
	}
	eng.BackupItem(src, outDir)

	assert.NoFileExists(t, src, "source should be removed after cross-device move")
	entries, err := os.ReadDir(filepath.Join(outDir, "__backup__"))
	require.NoError(t, err)
	require.Len(t, entries, 1, "expected one backup entry")
	got, err := os.ReadFile(filepath.Join(outDir, "__backup__", entries[0].Name(), "nested", "a.sav"))
	require.NoError(t, err, "copied file missing")
	assert.Equal(t, "payload", string(got))
	assertNoNewsContaining(t, eng.NewsList, "Failed to move")
}

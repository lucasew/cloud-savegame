package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAppendUnique(t *testing.T) {
	t.Parallel()

	var list []string
	list = appendUnique(list, "farming-simulator-19")
	list = appendUnique(list, "euro-truck-simulator-2")
	// Same app appears on many $documents rules; must not multiply work.
	list = appendUnique(list, "farming-simulator-19")
	list = appendUnique(list, "farming-simulator-19")
	list = appendUnique(list, "american-truck-simulator")

	want := []string{
		"farming-simulator-19",
		"euro-truck-simulator-2",
		"american-truck-simulator",
	}
	assert.Equal(t, want, list)
}

func TestPathStatProblemMissing(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "no-such-dir")
	_, err := os.Stat(missing)
	require.Error(t, err, "expected Stat error for missing path")
	msg := pathStatProblem("Game install dir for flatout-2", missing, err)
	assert.Contains(t, msg, "does not exist")
	assert.Contains(t, msg, missing)
	assert.Contains(t, msg, "flatout-2")
}

func TestPathStatProblemInaccessible(t *testing.T) {
	t.Parallel()
	// Synthetic non-IsNotExist error (permission-style) must not use the
	// "does not exist" wording and must keep the path skipped by callers.
	err := fs.ErrPermission
	secretHome := filepath.Join(t.TempDir(), "secret-home")
	msg := pathStatProblem("extra home", secretHome, err)
	assert.NotContains(t, msg, "does not exist", "inaccessible path must not look missing")
	assert.Contains(t, msg, "inaccessible")
	assert.Contains(t, msg, secretHome)
	assert.Contains(t, msg, "permission denied")
}

func TestListSubdirNames(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, name := range []string{"user-a", "user-b"} {
		require.NoError(t, os.Mkdir(filepath.Join(root, name), 0o755))
	}
	// Files must not appear in the result.
	require.NoError(t, os.WriteFile(filepath.Join(root, "users.txt"), []byte("x"), 0o644))

	names, err := listSubdirNames(root)
	require.NoError(t, err, "listSubdirNames")
	require.Len(t, names, 2, "expected two user dirs")
	want := map[string]bool{"user-a": true, "user-b": true}
	for _, n := range names {
		assert.Contains(t, want, n)
	}
}

func TestListSubdirNamesError(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "no-such-dir")
	_, err := listSubdirNames(missing)
	require.Error(t, err, "expected error for missing directory")
	// Call site must surface this via pathStatProblem, not treat as empty list.
	msg := pathStatProblem("Ubisoft savegames dir", missing, err)
	assert.True(t,
		strings.Contains(msg, "does not exist") || strings.Contains(msg, "inaccessible"),
		"pathStatProblem for ReadDir err = %q", msg)
}

func TestPathStatProblemProgramFilesParent(t *testing.T) {
	t.Parallel()
	// Program Files discovery uses the same helper when grandparent ReadDir fails.
	missing := filepath.Join(t.TempDir(), "no-such-drive-root")
	_, err := os.ReadDir(missing)
	require.Error(t, err, "expected ReadDir error for missing path")
	msg := pathStatProblem("Program Files parent dir", missing, err)
	assert.True(t,
		strings.Contains(msg, "does not exist") || strings.Contains(msg, "inaccessible"),
		"pathStatProblem for Program Files parent = %q", msg)
	assert.Contains(t, msg, missing)
	assert.Contains(t, msg, "Program Files parent dir")
}

// TestPathStatProblemHomeDiscoveryProbes checks labels used when Stat fails
// for documents / Common Files / Ubisoft probes (inaccessible, not missing).
func TestPathStatProblemHomeDiscoveryProbes(t *testing.T) {
	t.Parallel()
	err := fs.ErrPermission
	cases := []struct {
		label string
		path  string
	}{
		{"documents dir", filepath.Join(t.TempDir(), "home", "Documents")},
		{"Program Files Common Files probe", filepath.Join(t.TempDir(), "PF", "Common Files")},
		{"Ubisoft savegames dir", filepath.Join(t.TempDir(), "savegames")},
	}
	for _, tc := range cases {
		msg := pathStatProblem(tc.label, tc.path, err)
		assert.NotContains(t, msg, "does not exist", "%s: inaccessible must not look missing", tc.label)
		assert.Contains(t, msg, "inaccessible", tc.label)
		assert.Contains(t, msg, tc.path, tc.label)
		assert.Contains(t, msg, tc.label, tc.label)
	}
}

// TestDocumentsProbeStatUnderUnreadableHome documents that Stat of a child under
// a mode-000 home fails with a non-IsNotExist error (the case WarningNews covers).
func TestDocumentsProbeStatUnderUnreadableHome(t *testing.T) {
	t.Parallel()
	home := filepath.Join(t.TempDir(), "home")
	require.NoError(t, os.Mkdir(home, 0o000))
	t.Cleanup(func() { _ = os.Chmod(home, 0o755) })

	docs := filepath.Join(home, "Documents")
	_, err := os.Stat(docs)
	if err == nil {
		t.Skip("platform allows Stat under mode-000 home; cannot exercise")
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("platform reports NotExist under mode-000 home; cannot exercise")
	}
	msg := pathStatProblem("documents dir", docs, err)
	assert.NotContains(t, msg, "does not exist", "must not look missing")
	assert.Contains(t, msg, "inaccessible")
	assert.Contains(t, msg, docs)
}

package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lucasew/cloud-savegame/internal/config"
)

func TestConfigLoad(t *testing.T) {
	// Create a temporary config file
	tmpDir := t.TempDir()

	content := `
[general]
divider=,

[test]
foo=bar
list=a,b, c
path=~/test/file.txt
bool=true
`
	path := filepath.Join(tmpDir, "test.cfg")
	require.NoError(t, os.WriteFile(path, []byte(content), 0644))

	// Initialize Config
	cfg := config.New()
	require.NoError(t, cfg.Load(path), "Failed to load config")

	// Test GetStr
	assert.Equal(t, "bar", cfg.GetStr("test", "foo"), "GetStr existing key")
	assert.Empty(t, cfg.GetStr("test", "missing"), "GetStr missing key")

	// Test GetList
	list := cfg.GetList("test", "list")
	assert.Equal(t, []string{"a", "b", "c"}, list)

	// Test GetBool
	assert.True(t, cfg.GetBool("test", "bool"), "GetBool existing key")
	assert.False(t, cfg.GetBool("test", "nonexistent"), "GetBool missing key")

	// Test GetPaths
	paths := cfg.GetPaths("test", "path")
	require.Len(t, paths, 1, "GetPaths")

	// Check expansion: ~/test/file.txt should not start with ~
	assert.False(t, strings.HasPrefix(paths[0], "~"), "GetPaths path was not expanded: %s", paths[0])
	// It should be absolute
	assert.True(t, filepath.IsAbs(paths[0]), "GetPaths path is not absolute: %s", paths[0])
}

// TestGetPathsExpandsBareTilde covers demo.cfg's paths=~ form. Without bare
// tilde expansion, filepath.Abs("~") becomes $CWD/~ and home search breaks.
func TestGetPathsExpandsBareTilde(t *testing.T) {
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "test.cfg")
	require.NoError(t, os.WriteFile(path, []byte("[search]\npaths=~\n"), 0644))

	cfg := config.New()
	require.NoError(t, cfg.Load(path), "load")

	home, err := os.UserHomeDir()
	require.NoError(t, err, "UserHomeDir")
	want, err := filepath.Abs(home)
	require.NoError(t, err, "Abs(home)")

	paths := cfg.GetPaths("search", "paths")
	require.Len(t, paths, 1, "GetPaths")
	assert.Equal(t, want, paths[0], "GetPaths bare ~")
}

// TestGetPathsSkipsWhenAbsFails covers the rare case where filepath.Abs cannot
// resolve (deleted working directory). Entries must be dropped rather than
// returned unresolved, and must not panic.
func TestGetPathsSkipsWhenAbsFails(t *testing.T) {
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "test.cfg")
	require.NoError(t, os.WriteFile(path, []byte("[test]\npath=relative/entry\n"), 0644))

	cfg := config.New()
	require.NoError(t, cfg.Load(path), "load")

	// Work inside a directory we remove so relative Abs fails.
	work := filepath.Join(tmpDir, "work")
	require.NoError(t, os.Mkdir(work, 0755))
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(work))
	t.Cleanup(func() {
		_ = os.Chdir(cwd)
	})
	require.NoError(t, os.Remove(work))

	paths := cfg.GetPaths("test", "path")
	assert.Empty(t, paths, "GetPaths expected empty result when Abs fails")
}

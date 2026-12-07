package rules_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lucasew/cloud-savegame/internal/config"
	"github.com/lucasew/cloud-savegame/internal/rules"
)

func TestParseRules(t *testing.T) {
	tmpDir := t.TempDir()

	ruleContent := "save /path/to/save\nignore_me /should/not/be/seen"
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "game.txt"), []byte(ruleContent), 0644))

	configFile := filepath.Join(tmpDir, "config.ini")
	configContent := "[game]\nignore_ignore_me=1" // Ignore the rule named "ignore_me"
	require.NoError(t, os.WriteFile(configFile, []byte(configContent), 0644))

	cfg := config.New()
	require.NoError(t, cfg.Load(configFile))

	loader := rules.NewLoader(cfg, []fs.FS{os.DirFS(tmpDir)})

	apps, err := loader.GetApps()
	require.NoError(t, err)
	assert.Contains(t, apps, "game", "expected app 'game' to be found")

	r, err := loader.ParseRules("game", apps["game"])
	require.NoError(t, err)

	require.Len(t, r, 1)
	assert.Equal(t, "save", r[0].Name)
}

func TestGetAppsWalkError(t *testing.T) {
	loader := rules.NewLoader(config.New(), []fs.FS{failFS{}})
	apps, err := loader.GetApps()
	require.Error(t, err, "expected walk error from failing FS")
	assert.Empty(t, apps)
}

func TestGetAppsLaterSourceOverrides(t *testing.T) {
	first := fstest.MapFS{
		"game.txt": &fstest.MapFile{Data: []byte("save $home/from-first\n")},
	}
	second := fstest.MapFS{
		"game.txt": &fstest.MapFile{Data: []byte("save $home/from-second\n")},
	}
	loader := rules.NewLoader(config.New(), []fs.FS{first, second})
	apps, err := loader.GetApps()
	require.NoError(t, err)
	r, err := loader.ParseRules("game", apps["game"])
	require.NoError(t, err)
	require.Len(t, r, 1)
	assert.Equal(t, "$home/from-second", r[0].Path, "expected second source to win")
}

func TestParseRulesSkipsMalformedAndKeepsUnsupportedVars(t *testing.T) {
	fsys := fstest.MapFS{
		"game.txt": &fstest.MapFile{Data: []byte("" +
			"ok $home/save\n" +
			"not-a-valid-line\n" +
			"mods $steamapps/common/Game/Mods\n" +
			"  \n" +
			"emptyname \n"),
		},
	}
	loader := rules.NewLoader(config.New(), []fs.FS{fsys})
	apps, err := loader.GetApps()
	require.NoError(t, err)
	r, err := loader.ParseRules("game", apps["game"])
	require.NoError(t, err)
	require.Len(t, r, 2, "expected 2 rules (ok + unsupported-var)")
	assert.Equal(t, "ok", r[0].Name)
	assert.Equal(t, "$home/save", r[0].Path)
	assert.Equal(t, "mods", r[1].Name, "second rule should retain unsupported var path")
	assert.Equal(t, "$steamapps/common/Game/Mods", r[1].Path)
}

func TestGetAppsSkipsUnsafeAppNames(t *testing.T) {
	// Basename "...txt" → app ".." which filepath.Join would treat as parent.
	// Basename ".txt" → empty app name.
	fsys := fstest.MapFS{
		"...txt":        &fstest.MapFile{Data: []byte("saves $home/x\n")},
		".txt":          &fstest.MapFile{Data: []byte("saves $home/x\n")},
		"safe-game.txt": &fstest.MapFile{Data: []byte("saves $home/x\n")},
	}
	loader := rules.NewLoader(config.New(), []fs.FS{fsys})
	apps, err := loader.GetApps()
	require.NoError(t, err)
	require.Len(t, apps, 1, "expected only safe-game")
	assert.Contains(t, apps, "safe-game")
}

func TestParseRulesSkipsUnsafeRuleNames(t *testing.T) {
	fsys := fstest.MapFS{
		"game.txt": &fstest.MapFile{Data: []byte("" +
			"saves $home/good\n" +
			".. $home/escape\n" +
			"foo/bar $home/nested\n" +
			`foo\bar $home/winsep` + "\n" +
			". $home/dot\n"),
		},
	}
	loader := rules.NewLoader(config.New(), []fs.FS{fsys})
	apps, err := loader.GetApps()
	require.NoError(t, err)
	r, err := loader.ParseRules("game", apps["game"])
	require.NoError(t, err)
	require.Len(t, r, 1, "expected only safe rule")
	assert.Equal(t, "saves", r[0].Name)
	assert.Equal(t, "$home/good", r[0].Path)
}

// failFS fails every Open, so fs.WalkDir cannot start.
type failFS struct{}

func (failFS) Open(name string) (fs.File, error) {
	return nil, fs.ErrPermission
}

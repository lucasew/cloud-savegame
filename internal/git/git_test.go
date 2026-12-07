package git_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lucasew/cloud-savegame/internal/git"
)

func requireGit(t *testing.T, dir string) *git.Wrapper {
	t.Helper()
	// Keep git output in English so message assertions do not depend on locale.
	t.Setenv("LC_ALL", "C")
	t.Setenv("LANGUAGE", "C")
	g := git.New(dir)
	if g == nil || !g.Available() {
		t.Skip("git binary not available")
	}
	return g
}

func configureIdentity(t *testing.T, g *git.Wrapper) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, g.Exec(ctx, "config", "user.email", "janitor@example.com"), "config user.email")
	require.NoError(t, g.Exec(ctx, "config", "user.name", "Janitor"), "config user.name")
}

func TestNilWrapperUnavailable(t *testing.T) {
	var g *git.Wrapper
	assert.False(t, g.Available(), "nil wrapper should not be available")
	require.NoError(t, g.Init(t.Context(), "main"), "Init on nil wrapper")
	dirty, err := g.IsRepoDirty(t.Context())
	require.NoError(t, err, "IsRepoDirty on nil wrapper")
	assert.False(t, dirty)
	require.NoError(t, g.Commit(t.Context(), "msg"), "Commit on nil wrapper")
}

func TestInitIdempotentAndDirtyDetection(t *testing.T) {
	dir := t.TempDir()
	g := requireGit(t, dir)
	ctx := t.Context()

	require.NoError(t, g.Init(ctx, "main"), "Init")
	assert.DirExists(t, filepath.Join(dir, ".git"), ".git missing after Init")
	// Second Init must be a no-op (existing .git).
	require.NoError(t, g.Init(ctx, "main"), "second Init")

	configureIdentity(t, g)

	dirty, err := g.IsRepoDirty(ctx)
	require.NoError(t, err, "IsRepoDirty empty repo")
	assert.False(t, dirty, "fresh repo should not be dirty")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "note.txt"), []byte("hello\n"), 0o644))
	dirty, err = g.IsRepoDirty(ctx)
	require.NoError(t, err, "IsRepoDirty after write")
	assert.True(t, dirty, "repo with untracked file should be dirty")

	require.NoError(t, g.Exec(ctx, "add", "-A"), "git add")
	require.NoError(t, g.Commit(ctx, "add note"), "Commit")
	dirty, err = g.IsRepoDirty(ctx)
	require.NoError(t, err, "IsRepoDirty after commit")
	assert.False(t, dirty, "clean tree after commit should not be dirty")
}

func TestIsRepoDirtyNonRepo(t *testing.T) {
	dir := t.TempDir()
	g := requireGit(t, dir)
	_, err := g.IsRepoDirty(t.Context())
	assert.Error(t, err, "expected error for non-repo directory")
}

func TestInitPropagatesStatPermissionError(t *testing.T) {
	// Init must not treat permission failures as "no .git, so init".
	parent := t.TempDir()
	noAccess := filepath.Join(parent, "noaccess")
	require.NoError(t, os.Mkdir(noAccess, 0o000))
	t.Cleanup(func() { _ = os.Chmod(noAccess, 0o755) })

	g := requireGit(t, noAccess)
	err := g.Init(t.Context(), "main")
	assert.Error(t, err, "expected permission error from Stat of .git under unreadable dir")
}

func TestExecErrorIncludesCommandOutput(t *testing.T) {
	dir := t.TempDir()
	g := requireGit(t, dir)
	// Unknown subcommand fails with a message on stderr; callers must see it.
	err := g.Exec(t.Context(), "this-is-not-a-git-subcommand")
	require.Error(t, err, "expected error for invalid git subcommand")
	msg := err.Error()
	assert.Contains(t, msg, "this-is-not-a-git-subcommand")
	// Git prints "is not a git command" (or similar).
	lower := strings.ToLower(msg)
	assert.True(t,
		strings.Contains(lower, "not a git command") || strings.Contains(lower, "unknown"),
		"error should include git command output, got: %v", err)
}

func TestCommitErrorIncludesCommandOutput(t *testing.T) {
	dir := t.TempDir()
	g := requireGit(t, dir)
	ctx := t.Context()
	require.NoError(t, g.Init(ctx, "main"), "Init")
	configureIdentity(t, g)

	// Empty index: commit fails; git writes the reason to stdout/stderr.
	err := g.Commit(ctx, "empty commit should fail")
	require.Error(t, err, "expected error when committing with nothing staged")
	msg := strings.ToLower(err.Error())
	assert.True(t,
		strings.Contains(msg, "nothing to commit") ||
			strings.Contains(msg, "no changes") ||
			strings.Contains(msg, "did not match any file"),
		"error should include git commit output, got: %v", err)
}

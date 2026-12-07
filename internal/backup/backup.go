package backup

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"errors"
	"github.com/lucasew/cloud-savegame/internal/config"
	"github.com/lucasew/cloud-savegame/internal/git"
	"github.com/lucasew/cloud-savegame/internal/rules"
	"io/fs"
)

// Engine manages the backup and restore process.
// It orchestrates reading configuration, git operations, and rule processing.
type Engine struct {
	Cfg          *config.Config
	Git          *git.Wrapper
	RulesLoader  *rules.Loader
	OutputDir    string
	IgnoredPaths []string
	Backlink     bool
	Verbose      bool
	MaxDepth     int
	Hostname     string
	NewsList     []string
	// Rename moves an item into the backup directory. Nil means os.Rename;
	// tests inject a failing implementation to exercise the cross-device path.
	Rename func(oldpath, newpath string) error
}

// NewEngine creates a new Engine instance.
// It initializes the engine with the provided configuration, git wrapper, rules loader, and output directory.
// It also sets the default MaxDepth to 10 and captures the current hostname.
func NewEngine(cfg *config.Config, g *git.Wrapper, rl *rules.Loader, outputDir string) *Engine {
	hostname, err := os.Hostname()
	if err != nil {
		slog.Warn("failed to get hostname", "error", err)
		hostname = "unknown_host"
	}
	return &Engine{
		Cfg:         cfg,
		Git:         g,
		RulesLoader: rl,
		OutputDir:   outputDir,
		Hostname:    hostname,
		MaxDepth:    10,
	}
}

// WarningNews appends a warning message to the news list and logs it as a warning.
// The news list is used to report issues to the user at the end of execution.
func (e *Engine) WarningNews(msg string) {
	e.NewsList = append(e.NewsList, msg)
	slog.Warn(msg)
}

// pathContained reports whether child is the same as parent or is a path under parent.
// Both paths should already be absolute or otherwise comparable after Clean.
// Unlike bare strings.HasPrefix, this rejects siblings such as "/foo" vs "/foobar".
func pathContained(child, parent string) bool {
	child = filepath.Clean(child)
	parent = filepath.Clean(parent)
	if child == parent {
		return true
	}
	sep := string(os.PathSeparator)
	return strings.HasPrefix(child, parent+sep)
}

// IsPathIgnored checks if the given path matches any of the configured ignored paths.
// It resolves the path to an absolute path before checking containment.
func (e *Engine) IsPathIgnored(path string) bool {
	var err error
	path, err = filepath.Abs(path)
	if err != nil {
		slog.Warn("failed to resolve absolute path for ignore check", "path", path, "error", err)
		// Fallback to evaluating the original path
	}
	for _, ignored := range e.IgnoredPaths {
		if pathContained(path, ignored) {
			return true
		}
	}
	return false
}

// BackupItem moves an item to a timestamped backup directory within the output directory.
// This is used to preserve existing files that would otherwise be overwritten or lost during operations.
// Failures are reported via WarningNews so end-of-run summaries do not look clean when
// a conflicting original could not be preserved (e.g. during --backlink).
func (e *Engine) BackupItem(item, outputDir string) {
	backupDir := filepath.Join(outputDir, "__backup__")
	if err := os.MkdirAll(backupDir, 0755); err != nil {
		// Previously only slog.Error: failed backup dirs never appeared in the
		// end-of-run NewsList, so a blocked __backup__ looked like a clean run.
		slog.Error("failed to create backup dir", "path", backupDir, "error", err)
		e.WarningNews(fmt.Sprintf(
			"Failed to create backup directory '%s' while preserving '%s': %v",
			backupDir, item, err))
		return
	}
	name := filepath.Base(item)
	backupTarget := filepath.Join(backupDir, fmt.Sprintf("%s.%d", name, time.Now().Unix()))

	if err := e.moveItem(item, backupTarget); err != nil {
		// Previously only slog.Error: a failed move left the original in place
		// with no NewsList entry, while backlink would still try to symlink.
		slog.Error("failed to move item to backup", "item", item, "target", backupTarget, "error", err)
		e.WarningNews(fmt.Sprintf(
			"Failed to move '%s' to backup at '%s': %v", item, backupTarget, err))
		return
	}
	slog.Info("Moved item to backup", "item", item, "target", backupTarget)
	e.WarningNews(fmt.Sprintf("Moved potentially conflicting item '%s' to the backup directory at '%s'.", item, backupTarget))
}

// CopyItem recursively copies a file or directory from inputItem to destination.
// It includes several safety checks:
// 1. Loop detection: Prevents copying if the source is inside the output directory.
// 2. Symlink handling: Skips symlinks to avoid recursion loops or broken links.
// 3. Timestamp check: Skips copying if the destination is newer than the source (unless forced).
func (e *Engine) CopyItem(inputItem, destination, outputDir string, depth int) {
	// Verbose logging
	if e.Verbose {
		slog.Debug("Evaluating copy", "input", inputItem, "dest", destination)
	}

	info, err := os.Lstat(inputItem)
	if err != nil {
		// Missing sources are normal during recursive copy (race/deleted child).
		// Permission and other Lstat failures must not look like "nothing to copy".
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Error("failed to lstat for copy", "path", inputItem, "error", err)
			e.WarningNews(fmt.Sprintf("Failed to access path while copying '%s': %v", inputItem, err))
		}
		return
	}

	// Loop detection — fail closed if paths cannot be resolved.
	absInput, err := filepath.Abs(inputItem)
	if err != nil {
		slog.Warn("copy_item: skipping; cannot resolve absolute path for loop detection",
			"path", inputItem, "error", err)
		return
	}
	absOutput, err := filepath.Abs(outputDir)
	if err != nil {
		slog.Warn("copy_item: skipping; cannot resolve absolute output path for loop detection",
			"output", outputDir, "error", err)
		return
	}
	if pathContained(absInput, absOutput) {
		slog.Warn("copy_item: Not copying: Origin is inside output", "path", inputItem)
		return
	}

	// Symlink check
	if info.Mode()&os.ModeSymlink != 0 {
		slog.Warn("copy_item: Not copying because it's a symlink", "path", inputItem)
		return
	}

	if info.IsDir() {
		if err := os.MkdirAll(destination, 0755); err != nil {
			// Previously only slog.Error: a blocked destination tree never
			// appeared in the end-of-run NewsList, so a failed mkdir looked
			// like a clean skip for that directory.
			slog.Error("failed to mkdir", "path", destination, "error", err)
			e.WarningNews(fmt.Sprintf(
				"Failed to create destination directory '%s' while copying '%s': %v",
				destination, inputItem, err))
			return
		}
		entries, err := os.ReadDir(inputItem)
		if err != nil {
			// Previously ReadDir errors were discarded: a permission or other
			// failure mid-tree left a partial destination with no log/news.
			slog.Error("failed to readdir for copy", "path", inputItem, "error", err)
			e.WarningNews(fmt.Sprintf("Failed to list directory while copying '%s': %v", inputItem, err))
			return
		}
		for _, entry := range entries {
			e.CopyItem(
				filepath.Join(inputItem, entry.Name()),
				filepath.Join(destination, entry.Name()),
				outputDir,
				depth+1,
			)
		}
	} else {
		// File
		// Check timestamp
		destInfo, err := os.Stat(destination)
		if err == nil {
			if info.ModTime().Before(destInfo.ModTime()) {
				if e.Verbose {
					slog.Debug("copy_item: Not copying: Didn't change", "path", inputItem)
				}
				return
			}
		}

		destParent := filepath.Dir(destination)
		if err := os.MkdirAll(destParent, 0755); err != nil {
			// Previously only slog.Error: failed parent creation never appeared
			// in NewsList, so the end-of-run summary looked clean.
			slog.Error("failed to mkdir parent", "path", destParent, "error", err)
			e.WarningNews(fmt.Sprintf(
				"Failed to create destination parent '%s' while copying '%s': %v",
				destParent, inputItem, err))
			return
		}

		slog.Info("copy_item: Copying", "src", inputItem, "dst", destination)
		if err := copyFile(inputItem, destination); err != nil {
			// Previously only slog.Error: failed copies never appeared in the
			// end-of-run NewsList, so permission / disk-full errors looked like
			// a clean backup for that path.
			slog.Error("copy failed", "src", inputItem, "dst", destination, "error", err)
			e.WarningNews(fmt.Sprintf(
				"Failed to copy '%s' to '%s': %v", inputItem, destination, err))
		}
	}
}

func closeLogged(c io.Closer, label string) {
	if err := c.Close(); err != nil {
		slog.Error("failed to close "+label, "error", err)
	}
}

// moveItem moves src to dst, falling back to copy-then-delete when the
// filesystem returns EXDEV (src and dst live on different mounts).
// os.Rename cannot cross devices, and backlinking must preserve originals even
// when the save directory is on another disk than the output repo.
func (e *Engine) moveItem(src, dst string) error {
	rename := e.Rename
	if rename == nil {
		rename = os.Rename
	}
	if err := rename(src, dst); err != nil {
		if !errors.Is(err, syscall.EXDEV) {
			return err
		}
		if err := copyPath(src, dst); err != nil {
			return err
		}
		return os.RemoveAll(src)
	}
	return nil
}

// copyPath recursively copies src to dst without following symlinks.
// It is the copy half of moveItem's cross-device fallback.
func copyPath(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(target, dst)
	}
	if info.IsDir() {
		if err := os.MkdirAll(dst, info.Mode().Perm()); err != nil {
			return err
		}
		entries, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := copyPath(filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name())); err != nil {
				return err
			}
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	return copyFile(src, dst)
}

func copyFile(src, dst string) error {
	s, err := os.Open(src)
	if err != nil {
		return err
	}
	defer closeLogged(s, "src")
	d, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer closeLogged(d, "dst")
	_, err = io.Copy(d, s)
	return err
}

// IngestPath processes a single path rule, handling globs, security checks, copying, and backlinking.
//
// Security:
// It strictly validates that `pathStr` is contained within `basePath` if provided, preventing path traversal attacks.
// Absolute paths are disallowed unless they are glob patterns.
//
// Glob Handling:
// If the path contains a wildcard (*), it expands the glob and recursively calls IngestPath for each match.
// It correctly handles matches in both the source and existing output directory to support syncing.
//
// Git Integration:
// If Git is configured, it commits changes after each successful ingestion.
//
// Backlinking:
// If enabled (`e.Backlink`), it replaces the original file with a symlink to the backup location.
// Before creating the symlink, it backs up the original file to avoid data loss.
func (e *Engine) IngestPath(ctx context.Context, app, ruleName, pathStr string, topLevel bool, basePath string) {
	// Security: base_path check — fail closed if paths cannot be resolved.
	if basePath != "" {
		resolvedPath, err := filepath.Abs(pathStr)
		if err != nil {
			e.WarningNews(fmt.Sprintf("Security: cannot resolve path '%s' for app '%s' (%v). Skipping.", pathStr, app, err))
			return
		}
		resolvedBase, err := filepath.Abs(basePath)
		if err != nil {
			e.WarningNews(fmt.Sprintf("Security: cannot resolve base '%s' for app '%s' (%v). Skipping.", basePath, app, err))
			return
		}
		if !pathContained(resolvedPath, resolvedBase) {
			e.WarningNews(fmt.Sprintf("Security: Path '%s' for app '%s' resolves outside of its base '%s'. Skipping.", pathStr, app, basePath))
			return
		}
	} else {
		// No base path: disallow absolute paths unless they are globs.
		if !strings.Contains(pathStr, "*") && filepath.IsAbs(pathStr) {
			e.WarningNews(fmt.Sprintf("Security: Absolute path '%s' for app '%s' is not allowed in rules. Skipping.", pathStr, app))
			return
		}
	}

	// Strip trailing separators before touching the filesystem. With a trailing
	// slash, Lstat/Stat/rename dereference symlinks: a stale backlink (e.g. the
	// repo moved) would look missing, so it never gets removed, and the new
	// symlink fails with "file exists". Rename could even move the link target.
	pathStr = filepath.Clean(pathStr)

	if e.IsPathIgnored(pathStr) {
		return
	}

	outputDir := filepath.Join(e.OutputDir, app, ruleName)

	if strings.Contains(pathStr, "*") {
		// Glob handling
		dir := filepath.Dir(pathStr)
		pattern := filepath.Base(pathStr)

		if strings.Contains(dir, "*") {
			slog.Error("globs in any path segment but the last are unsupported", "app", app, "rule", ruleName, "path", pathStr)
			return
		}

		// Find matches in source AND output (to handle deleted files? or just logic from python)
		// Python: names = set([x.name for x in [*parent.glob(filename), *output_dir.glob(filename)]])
		matches, err := filepath.Glob(pathStr)
		if err != nil {
			slog.Error("failed to glob path", "path", pathStr, "error", err)
		}
		outputMatches, err := filepath.Glob(filepath.Join(outputDir, pattern))
		if err != nil {
			slog.Error("failed to glob output path", "path", filepath.Join(outputDir, pattern), "error", err)
		}

		names := make(map[string]struct{})
		for _, m := range matches {
			names[filepath.Base(m)] = struct{}{}
		}
		for _, m := range outputMatches {
			names[filepath.Base(m)] = struct{}{}
		}

		for name := range names {
			item := filepath.Join(dir, name)
			newRuleName := filepath.Join(ruleName, name)
			base := basePath
			if base == "" {
				base = dir
			}
			e.IngestPath(ctx, app, newRuleName, item, true, base)
		}

	} else {
		// Concrete path
		if _, err := os.Stat(pathStr); err != nil {
			// Missing paths are normal (game not installed for this home).
			// Permission / other Stat failures must not look like "nothing to do".
			if !errors.Is(err, fs.ErrNotExist) {
				e.WarningNews(fmt.Sprintf(
					"Path for app '%s' rule '%s' is inaccessible: %s: %v",
					app, ruleName, pathStr, err))
			}
		} else {
			slog.Info("ingest", "path", pathStr, "output", outputDir)
			e.CopyItem(pathStr, outputDir, e.OutputDir, 0)

			// Git commit per file/ingest
			if e.Git != nil {
				isDirty, err := e.Git.IsRepoDirty(ctx)
				if err != nil {
					slog.Error("git status failed; skipping commit for ingest", "path", pathStr, "error", err)
				} else if isDirty {
					commitMsg := fmt.Sprintf("hostname=%s app=%s rule=%s path=%s", e.Hostname, app, ruleName, pathStr)
					if err := e.Git.Exec(ctx, "add", "-A"); err != nil {
						slog.Error("git add failed", "error", err)
					}
					if err := e.Git.Commit(ctx, commitMsg); err != nil {
						slog.Error("git commit failed", "error", err)
					}
				}
			}
		}

		// Backlink logic
		if e.Backlink && topLevel {
			slog.Debug("TOPLEVEL backlink", "app", app, "rule", ruleName, "path", pathStr)
			parent := filepath.Dir(pathStr)
			if err := os.MkdirAll(parent, 0755); err != nil {
				// Previously only slog.Error: failed parent creation for --backlink
				// never appeared in NewsList, so a blocked origin path looked clean.
				slog.Error("failed to mkdir parent for backlink", "error", err)
				e.WarningNews(fmt.Sprintf(
					"Failed to create parent directory '%s' for backlink of '%s': %v",
					parent, pathStr, err))
			}

			info, err := os.Lstat(pathStr)
			isSymlink := err == nil && (info.Mode()&os.ModeSymlink != 0)
			exists := err == nil

			if isSymlink {
				if err := os.Remove(pathStr); err != nil {
					// Previously only slog.Error: a stuck old symlink blocked the
					// new backlink with no end-of-run NewsList entry.
					slog.Error("failed to remove symlink", "path", pathStr, "error", err)
					e.WarningNews(fmt.Sprintf(
						"Failed to remove existing symlink '%s' before backlink: %v",
						pathStr, err))
				}
			} else if exists {
				e.BackupItem(pathStr, e.OutputDir)
			}

			slog.Info("ln", "src", pathStr, "target", outputDir)
			if err := os.Symlink(outputDir, pathStr); err != nil {
				// Previously only slog.Error: --backlink failures never appeared
				// in NewsList, so a run that left no origin symlink looked clean.
				slog.Error("failed to create symlink", "src", outputDir, "dst", pathStr, "error", err)
				e.WarningNews(fmt.Sprintf(
					"Failed to create backlink from '%s' to '%s': %v",
					pathStr, outputDir, err))
			}
		}

		// Check broken symlink
		info, err := os.Lstat(pathStr)
		if err == nil && (info.Mode()&os.ModeSymlink != 0) {
			if _, err := os.Stat(pathStr); err != nil {
				e.WarningNews(fmt.Sprintf("This may be a rule or a program bug: '%s' points to a non existent location.", pathStr))
			}
		}
	}
}

// SearchForHomes recursively searches for potential game root directories starting from startDir.
// It uses a heuristic to identify game roots by looking for common subdirectories like ".config" or "AppData".
// It avoids traversing into ignored folders (e.g., ".git", "nixpkgs") to improve performance.
func (e *Engine) SearchForHomes(startDir string, maxDepth int) []string {
	var homes []string
	if maxDepth <= 0 || e.IsPathIgnored(startDir) {
		return nil
	}

	info, err := os.Lstat(startDir)
	if err != nil {
		// Missing paths are normal while walking (race/deleted child).
		// Permission and other Lstat failures must not look like "no homes here".
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Error("failed to lstat while searching for homes", "path", startDir, "error", err)
			e.WarningNews(fmt.Sprintf("Failed to access path while searching for homes under '%s': %v", startDir, err))
		}
		return nil
	}
	if !info.IsDir() || (info.Mode()&os.ModeSymlink != 0) {
		return nil
	}

	baseName := filepath.Base(startDir)
	ignoreFolders := []string{"dosdevices", "nixpkgs", ".git", ".cache"}
	for _, i := range ignoreFolders {
		if baseName == i {
			return nil
		}
	}

	// Home marker probes: presence of .config or AppData means "this is a home".
	// Missing markers are normal for intermediate dirs. Permission / other Stat
	// failures must not look like "no markers here" (silent false negative).
	findFolders := []string{".config", "AppData"}
	found := false
	for _, f := range findFolders {
		marker := filepath.Join(startDir, f)
		if _, err := os.Stat(marker); err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				slog.Error("failed to stat home marker while searching for homes",
					"path", marker, "error", err)
				e.WarningNews(fmt.Sprintf(
					"Failed to access home marker while searching for homes under '%s' (%s): %v",
					startDir, f, err))
			}
			continue
		}
		homes = append(homes, startDir)
		found = true
		break
	}

	if found {
		return homes
	}

	// Recurse
	entries, err := os.ReadDir(startDir)
	if err != nil {
		// Previously ReadDir errors were discarded: a permission or other
		// failure looked like "no child homes" with no log/news.
		slog.Error("failed to readdir while searching for homes", "path", startDir, "error", err)
		e.WarningNews(fmt.Sprintf("Failed to list directory while searching for homes under '%s': %v", startDir, err))
		return homes
	}
	for _, entry := range entries {
		homes = append(homes, e.SearchForHomes(filepath.Join(startDir, entry.Name()), maxDepth-1)...)
	}
	return homes
}

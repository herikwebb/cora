package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	processx "github.com/herikwebb/cora/internal/process"
)

// Even git diff --no-index can run a source checkout's clean filters. Build a
// private index from literal blobs instead. Git quotes and sorts the paths,
// including a file named "-", and renders binary patches in the source format.
func (r Repo) untrackedDiff(ctx context.Context, names []string) (_ []byte, returnErr error) {
	if len(names) == 0 {
		return nil, nil
	}
	source, err := os.OpenRoot(r.Root)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	format, err := gitOutput(ctx, r.Root, "rev-parse", "--show-object-format")
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "cora-untracked-")
	if err != nil {
		return nil, err
	}
	defer func() { returnErr = errors.Join(returnErr, processx.RemoveAllWritable(dir)) }()
	env, err := isolatedGitEnvironment(dir)
	if err != nil {
		return nil, err
	}
	run := func(input []byte, args ...string) ([]byte, error) {
		out, stderr, result := gitCaptureEnv(ctx, dir, env, input, args...)
		if result.Err != nil {
			return nil, fmt.Errorf("git %s: %s", args[0], firstGitError(string(stderr), result.Err))
		}
		return out, nil
	}
	if _, err := run(nil, "init", "--quiet", "--bare", "--template=", "--object-format="+format); err != nil {
		return nil, err
	}
	var entries bytes.Buffer
	for _, name := range names {
		mode, contents, err := readUntracked(source, filepath.FromSlash(name))
		if err != nil {
			return nil, fmt.Errorf("%q: %w", name, err)
		}
		oid, err := run(contents, "hash-object", "-w", "--no-filters", "--stdin")
		if err != nil {
			return nil, fmt.Errorf("%q: %w", name, err)
		}
		fmt.Fprintf(&entries, "%s %s\t%s\x00", mode, bytes.TrimSpace(oid), name)
	}
	if _, err := run(entries.Bytes(), "update-index", "-z", "--index-info"); err != nil {
		return nil, err
	}
	patch, err := run(nil, "diff", "--cached", "--binary", "--no-ext-diff", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/")
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(patch, []byte("diff --git ")) || 1+bytes.Count(patch, []byte("\ndiff --git ")) != len(names) {
		return nil, errors.New("Git did not render every untracked file")
	}
	return patch, nil
}

func readUntracked(source *os.Root, name string) (string, []byte, error) {
	info, err := source.Lstat(name)
	if err != nil {
		return "", nil, err
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := source.Readlink(name)
		return "120000", []byte(target), err
	case info.Mode().IsRegular():
		mode := "100644"
		if info.Mode()&0o100 != 0 {
			mode = "100755"
		}
		contents, err := source.ReadFile(name)
		return mode, contents, err
	default:
		return "", nil, fmt.Errorf("unsupported untracked entry (%s), expected a regular file or symlink", info.Mode().Type())
	}
}

// A separate line outside any hunk keeps the replay boundary in the checksum.
// Text hunk lines always have a prefix, and Git binary data contains no spaces.
const rawPatchBoundary = "\n# Literal untracked files (no checkout conversion)\n"

func (w Workspace) applyWorkingTreePatch(ctx context.Context, patch []byte) (returnErr error) {
	tracked, raw, hasRaw := bytes.Cut(patch, []byte(rawPatchBoundary))
	if !hasRaw || len(tracked) > 0 {
		if err := gitInput(ctx, w.Root, w.gitEnv, tracked, "apply", "--binary", "--whitespace=nowarn", "-"); err != nil {
			return err
		}
	}
	if !hasRaw {
		return nil
	}
	// The untracked blobs already contain working-tree bytes. Override attributes
	// only during their application in the disposable clone. Leave the ordinary
	// tracked patch and all later reviewer commands under Git's usual rules.
	clone, err := os.OpenRoot(w.Root)
	if err != nil {
		return err
	}
	defer clone.Close()
	if err := clone.MkdirAll(".git/info", 0o700); err != nil {
		return err
	}
	const attrs = ".git/info/attributes"
	file, err := clone.OpenFile(attrs, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, clone.Remove(attrs)) }()
	_, err = file.WriteString("* -text -crlf !eol -ident !filter !working-tree-encoding\n")
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	// A captured symlink must become a link or fail materialization.
	return gitInput(ctx, w.Root, w.gitEnv, raw, "-c", "core.symlinks=true", "apply", "--binary", "--whitespace=nowarn", "-")
}

// Do not inherit GIT_DIR, GIT_INDEX_FILE, object storage or user filters.
func isolatedGitEnvironment(dir string) ([]string, error) {
	env, err := processx.MinimalEnvironment(filepath.Join(dir, "environment"), nil)
	if err != nil {
		return nil, err
	}
	return append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_ATTR_NOSYSTEM=1"), nil
}

// Cancel identical replacements in the private index used to render the
// patch and changed paths. Stream all names to Git to avoid argv limits.
func (r Repo) workingTreePaths(ctx context.Context, base string, env []string) ([]string, error) {
	raw, err := gitBytesEnv(ctx, r.Root, env, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, fmt.Errorf("list untracked files: %w", err)
	}
	names := splitNUL(raw)
	if len(names) == 0 {
		return nil, nil
	}
	// A gitlink can never match a regular file or symlink. Keep its deletion
	// and the raw addition in the actual patch.
	deleted, err := gitBytesEnv(ctx, r.Root, env, "diff", "--cached", "--name-only", "-z", "--no-ext-diff", "--no-renames", "--ignore-submodules=all", "--diff-filter=D", base, "--")
	if err != nil {
		return nil, fmt.Errorf("list staged deletions: %w", err)
	}
	removed := make(map[string]bool)
	for _, name := range splitNUL(deleted) {
		removed[name] = true
	}
	var replacements []string
	for _, name := range names {
		if removed[name] {
			replacements = append(replacements, name)
		}
	}
	if len(replacements) == 0 {
		return names, nil
	}
	unchanged, err := r.unchangedReplacements(ctx, base, replacements)
	if err != nil {
		return nil, fmt.Errorf("compare untracked replacements: %w", err)
	}
	var restore bytes.Buffer
	kept := names[:0]
	for _, name := range names {
		if unchanged[name] {
			restore.WriteString(name)
			restore.WriteByte(0)
		} else {
			kept = append(kept, name)
		}
	}
	if restore.Len() == 0 {
		return kept, nil
	}
	// Restore only the copied index, then prevent a fresh comparison against
	// the worktree from invoking clean filters on these untracked paths.
	update := func(args ...string) error {
		// A split index can create sharedindex.* in the original Git directory
		// even with a private GIT_INDEX_FILE. Keep these writes self-contained.
		options := []string{"-c", "core.splitIndex=false", "-c", "core.hooksPath=" + os.DevNull, "--literal-pathspecs"}
		return gitInput(ctx, r.Root, env, restore.Bytes(), append(options, args...)...)
	}
	if err := update("restore", "--staged", "--source="+base, "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
		return nil, fmt.Errorf("restore unchanged entries in private index: %w", err)
	}
	// Sparse checkout clears skip-worktree for files present on disk. Mark
	// only the confirmed replacements unchanged so Git can still detect
	// edits to other files materialized outside the sparse checkout.
	if err := update("update-index", "--assume-unchanged", "-z", "--stdin"); err != nil {
		return nil, fmt.Errorf("mark unchanged entries in private index: %w", err)
	}
	return kept, nil
}

// A UTF-16LE working-tree file may be stored as UTF-8. Compare checkout
// bytes by materializing just the overlapping paths with the base's
// attributes and no user filters or hooks.
func (r Repo) unchangedReplacements(ctx context.Context, base string, names []string) (_ map[string]bool, returnErr error) {
	dir, err := os.MkdirTemp("", "cora-replacements-")
	if err != nil {
		return nil, err
	}
	defer func() { returnErr = errors.Join(returnErr, processx.RemoveAllWritable(dir)) }()
	env, err := isolatedGitEnvironment(dir)
	if err != nil {
		return nil, err
	}
	tree := filepath.Join(dir, "base")
	if err := r.isolatedClone(ctx, dir, env, tree, "--local", "--shared"); err != nil {
		return nil, err
	}
	if _, err := gitBytesEnv(ctx, tree, env, "read-tree", base); err != nil {
		return nil, err
	}
	input := []byte(strings.Join(names, "\x00") + "\x00")
	_, stderr, result := gitCaptureEnv(ctx, tree, env, input, "checkout-index", "-z", "--stdin")
	if result.Err != nil {
		return nil, errors.New(firstGitError(string(stderr), result.Err))
	}
	source, err := os.OpenRoot(r.Root)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	original, err := os.OpenRoot(tree)
	if err != nil {
		return nil, err
	}
	defer original.Close()
	unchanged := make(map[string]bool)
	for _, name := range names {
		mode, contents, err := readUntracked(source, filepath.FromSlash(name))
		if err != nil {
			return nil, err
		}
		oldMode, oldContents, err := readUntracked(original, filepath.FromSlash(name))
		if err != nil {
			return nil, err
		}
		unchanged[name] = mode == oldMode && bytes.Equal(contents, oldContents)
	}
	return unchanged, nil
}

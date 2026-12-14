package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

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
	// Do not inherit GIT_DIR, GIT_INDEX_FILE, object storage or user filters.
	env, err := processx.MinimalEnvironment(filepath.Join(dir, "environment"), nil)
	if err != nil {
		return nil, err
	}
	env = append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_ATTR_NOSYSTEM=1")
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

func applyWorkingTreePatch(ctx context.Context, root string, patch []byte) (returnErr error) {
	tracked, raw, hasRaw := bytes.Cut(patch, []byte(rawPatchBoundary))
	apply := func(data []byte) error {
		return gitInput(ctx, root, data, "apply", "--binary", "--whitespace=nowarn", "-")
	}
	if !hasRaw {
		return apply(tracked)
	}
	if len(tracked) > 0 {
		if err := apply(tracked); err != nil {
			return err
		}
	}
	// The untracked blobs already contain working-tree bytes. Override attributes
	// only during their application in the disposable clone. Leave the ordinary
	// tracked patch and all later reviewer commands under Git's usual rules.
	clone, err := os.OpenRoot(root)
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
	return apply(raw)
}

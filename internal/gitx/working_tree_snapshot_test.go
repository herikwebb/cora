package gitx

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/herikwebb/cora/internal/model"
)

func TestLiteralUntrackedSnapshotPreservesTrackedConversions(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	repo := Repo{Root: root}
	writeGitFile(t, filepath.Join(root, ".gitattributes"), "*.wide working-tree-encoding=UTF-16LE\n*.lines text eol=crlf\n")
	writeGitFile(t, filepath.Join(root, "tracked.wide"), "a\x00\n\x00")
	writeGitFile(t, filepath.Join(root, "tracked.lines"), "a\r\n")
	gitTest(t, root, "add", ".")
	gitTest(t, root, "commit", "-m", "test(git): require encoding and line-ending conversion")
	base := gitTestOutput(t, root, "rev-parse", "HEAD")
	writeGitFile(t, filepath.Join(root, "app.txt"), "feature\n")
	gitTest(t, root, "commit", "-am", "test(git): establish a separate feature head")
	head := gitTestOutput(t, root, "rev-parse", "HEAD")
	files := map[string]string{
		"tracked.wide":  "b\x00\n\x00",
		"tracked.lines": "b\r\n",
		"added.wide":    "a\x00d\x00d\x00e\x00d\x00\n\x00",
		"added.lines":   "literal LF\n",
	}
	for name, content := range files {
		writeGitFile(t, filepath.Join(root, name), content)
	}
	for _, tc := range []struct{ mode, base string }{{"uncommitted", ""}, {"full", base}, {"delta", head}} {
		t.Run(tc.mode, func(t *testing.T) {
			var target model.Target
			var err error
			if tc.base == "" {
				target, err = repo.ResolveTarget(ctx, TargetOptions{Uncommitted: true})
			} else {
				target, err = repo.ResolveAutoFixTarget(ctx, tc.base, tc.base, head)
			}
			if err != nil {
				t.Fatal(err)
			}
			if valid, err := repo.VerifyTarget(ctx, target); err != nil || !valid {
				t.Fatalf("target verification: %v, %v", valid, err)
			}
			patch, err := repo.ReviewDiff(ctx, target)
			if err != nil {
				t.Fatal(err)
			}
			// Materialization must use only the captured bytes.
			raw := filepath.Join(root, "added.wide")
			writeGitFile(t, raw, "changed after capture")
			defer writeGitFile(t, raw, files["added.wide"])
			workspace, err := repo.PrepareDisposableWorkspaceSnapshot(ctx, target, patch)
			if err != nil {
				t.Fatal(err)
			}
			defer workspace.Close(ctx)
			for name, expected := range files {
				got, err := os.ReadFile(filepath.Join(workspace.Root, name))
				if err != nil || !bytes.Equal(got, []byte(expected)) {
					t.Errorf("snapshot %s = %q, %v, want %q", name, got, err, expected)
				}
			}
			if attr := gitTestOutput(t, workspace.Root, "check-attr", "working-tree-encoding", "--", "added.wide"); !strings.HasSuffix(attr, ": UTF-16LE") {
				t.Fatalf("temporary attribute override persisted: %s", attr)
			}
		})
	}
}

func TestUncommittedIgnoresUnchangedUntrackedReplacement(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	repo := Repo{Root: root}
	opts := TargetOptions{Uncommitted: true}
	gitTest(t, root, "config", "core.splitIndex", "true")
	gitTest(t, root, "rm", "--cached", "app.txt")
	shared := filepath.Join(root, ".git", "sharedindex.*")
	before, err := filepath.Glob(shared)
	if err != nil || len(before) == 0 {
		t.Fatalf("set up split index: %v, %v", before, err)
	}
	t.Setenv("GIT_LITERAL_PATHSPECS", "1")
	if _, err := repo.ResolveTarget(ctx, opts); err == nil || !strings.Contains(err.Error(), "no net patch") || strings.Contains(err.Error(), "staged") {
		t.Fatalf("expected an empty patch error without assuming the cause: %v", err)
	}
	writeGitFile(t, filepath.Join(root, "new.txt"), "new\n")
	target, err := repo.ResolveTarget(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := repo.ReviewDiff(ctx, target)
	if err != nil || bytes.Contains(patch, []byte("app.txt")) {
		t.Fatalf("unchanged replacement in patch: %s, %v", patch, err)
	}
	paths, err := repo.ChangedPaths(ctx, target)
	if err != nil || !slices.Equal(paths, []string{"new.txt"}) {
		t.Fatalf("changed paths: %v, %v", paths, err)
	}
	if after, err := filepath.Glob(shared); err != nil || !slices.Equal(after, before) {
		t.Fatalf("comparison changed shared index files: %v -> %v, %v", before, after, err)
	}
	gitTest(t, root, "add", "app.txt")
	if ok, err := repo.VerifyTarget(ctx, target); err != nil || ok {
		t.Fatalf("expected the real index change to invalidate the target: %v, %v", ok, err)
	}
}

func TestSparseIndexIgnoresUnchangedUntrackedReplacement(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	for _, dir := range []string{"docs", "outside"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		writeGitFile(t, filepath.Join(root, dir, "file"), "before\n")
	}
	gitTest(t, root, "add", "docs", "outside")
	gitTest(t, root, "commit", "-m", "test(git): track files inside and outside the sparse checkout")
	gitTest(t, root, "sparse-checkout", "set", "--cone", "--sparse-index", "docs")
	gitTest(t, root, "rm", "--cached", "app.txt")
	writeGitFile(t, filepath.Join(root, ".git", "info", "attributes"), "app.txt filter=observe\n")
	gitTest(t, root, "config", "filter.observe.clean", "tee .git/observed | tr a-z A-Z")
	writeGitFile(t, filepath.Join(root, "docs", "file"), "after\n")

	repo := Repo{Root: root}
	target, err := repo.ResolveTarget(ctx, TargetOptions{Uncommitted: true})
	if err != nil {
		t.Fatal(err)
	}
	patch, err := repo.ReviewDiff(ctx, target)
	if err != nil || bytes.Contains(patch, []byte("app.txt")) || bytes.Contains(patch, []byte("outside/file")) {
		t.Errorf("unexpected sparse patch: %s, %v", patch, err)
	}
	if paths, err := repo.ChangedPaths(ctx, target); err != nil || !slices.Equal(paths, []string{"docs/file"}) {
		t.Errorf("sparse changed paths: %v, %v", paths, err)
	}
	if valid, err := repo.VerifyTarget(ctx, target); err != nil || !valid {
		t.Fatalf("sparse target verification: %v, %v", valid, err)
	}
	workspace, err := repo.PrepareDisposableWorkspaceSnapshot(ctx, target, patch)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close(ctx)
	for name, want := range map[string]string{"app.txt": "base\n", "docs/file": "after\n", "outside/file": "before\n"} {
		if got, err := os.ReadFile(filepath.Join(workspace.Root, name)); err != nil || string(got) != want {
			t.Errorf("snapshot %s = %q, %v, want %q", name, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".git", "observed")); !os.IsNotExist(err) {
		t.Errorf("sparse comparison ran the source clean filter: %v", err)
	}

	// A real edit outside the sparse cone must still invalidate the patch.
	if err := os.Mkdir(filepath.Join(root, "outside"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeGitFile(t, filepath.Join(root, "outside", "file"), "materialized\n")
	if valid, err := repo.VerifyTarget(ctx, target); err != nil || valid {
		t.Fatalf("changed sparse target verification: %v, %v", valid, err)
	}
	if paths, err := repo.ChangedPaths(ctx, target); err != nil || !slices.Equal(paths, []string{"docs/file", "outside/file"}) {
		t.Errorf("materialized changed paths: %v, %v", paths, err)
	}
}

func TestUncommittedRetainsChangedUntrackedReplacement(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		mode          os.FileMode
	}{
		{"content", "changed\n", 0o644},
		{"mode", "base\n", 0o755},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "mode" && runtime.GOOS == "windows" {
				t.Skip("requires Unix executable bit")
			}
			ctx := context.Background()
			root := newGitRepository(t)
			repo := Repo{Root: root}
			gitTest(t, root, "rm", "--cached", "app.txt")
			app := filepath.Join(root, "app.txt")
			writeGitFile(t, app, tc.content)
			if err := os.Chmod(app, tc.mode); err != nil {
				t.Fatal(err)
			}
			target, err := repo.ResolveTarget(ctx, TargetOptions{Uncommitted: true})
			if err != nil {
				t.Fatal(err)
			}
			workspace, err := repo.PrepareDisposableWorkspace(ctx, target)
			if err != nil {
				t.Fatal(err)
			}
			defer workspace.Close(ctx)
			out := filepath.Join(workspace.Root, "app.txt")
			if got, err := os.ReadFile(out); err != nil || string(got) != tc.content {
				t.Fatalf("replacement = %q, %v", got, err)
			}
			if info, err := os.Stat(out); err != nil || info.Mode()&0o100 != tc.mode&0o100 {
				t.Fatalf("replacement mode: %v, %v", info, err)
			}
		})
	}
}

func TestUntrackedReplacementComparesWorkingTreeBytes(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	repo := Repo{Root: root}
	writeGitFile(t, filepath.Join(root, ".gitattributes"), "*.wide working-tree-encoding=UTF-16LE\n*.lines text eol=crlf\n")
	writeGitFile(t, filepath.Join(root, "app.wide"), "a\x00\n\x00")
	writeGitFile(t, filepath.Join(root, "app.lines"), "a\r\n")
	gitTest(t, root, "add", ".")
	gitTest(t, root, "commit", "-m", "test(git): store normalized blobs")
	gitTest(t, root, "rm", "--cached", "app.wide", "app.lines")
	if _, err := repo.ResolveTarget(ctx, TargetOptions{Uncommitted: true}); err == nil || !strings.Contains(err.Error(), "no net patch") {
		t.Fatalf("identical replacements should cancel: %v", err)
	}
	// An LF replacement matches the normalized blob, but changes the checkout.
	writeGitFile(t, filepath.Join(root, "app.lines"), "a\n")
	target, err := repo.ResolveTarget(ctx, TargetOptions{Uncommitted: true})
	if err != nil {
		t.Fatal(err)
	}
	workspace, err := repo.PrepareDisposableWorkspace(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close(ctx)
	if got, err := os.ReadFile(filepath.Join(workspace.Root, "app.lines")); err != nil || string(got) != "a\n" {
		t.Fatalf("changed line ending = %q, %v", got, err)
	}
}

func TestReplacementCheckAndReplayShareIsolatedGitSettings(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	repo := Repo{Root: root}
	writeGitFile(t, filepath.Join(root, ".gitattributes"), "app.txt filter=stamp\n")
	gitTest(t, root, "add", ".gitattributes")
	gitTest(t, root, "commit", "-m", "test(git): request user-defined smudging")
	gitTest(t, root, "rm", "--cached", "app.txt")
	writeGitFile(t, filepath.Join(root, "new.txt"), "other change\n")
	global := filepath.Join(t.TempDir(), "config")
	writeGitFile(t, global, "[core]\nautocrlf = true\n[filter \"stamp\"]\nsmudge = tr a-z A-Z\n")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	for _, text := range []string{"base\n", "base\r\n"} {
		writeGitFile(t, filepath.Join(root, "app.txt"), text)
		target, err := repo.ResolveTarget(ctx, TargetOptions{Uncommitted: true})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"new.txt"}
		if text != "base\n" {
			want = []string{"app.txt", "new.txt"}
		}
		paths, err := repo.ChangedPaths(ctx, target)
		if err != nil || !slices.Equal(paths, want) {
			t.Fatalf("changed paths for %q = %v, %v", text, paths, err)
		}
		workspace, err := repo.PrepareDisposableWorkspace(ctx, target)
		if err != nil {
			t.Fatal(err)
		}
		defer workspace.Close(ctx)
		if got, err := os.ReadFile(filepath.Join(workspace.Root, "app.txt")); err != nil || string(got) != text {
			t.Fatalf("replacement = %q, %v, want %q", got, err, text)
		}
	}
}

func TestUntrackedFileReplacingGitlink(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	repo := Repo{Root: root}
	head := gitTestOutput(t, root, "rev-parse", "HEAD")
	gitTest(t, root, "update-index", "--add", "--cacheinfo", "160000", head, "module")
	gitTest(t, root, "commit", "-m", "test(git): add a gitlink")
	gitTest(t, root, "rm", "--cached", "module")
	writeGitFile(t, filepath.Join(root, "module"), "regular file\n")
	target, err := repo.ResolveTarget(ctx, TargetOptions{Uncommitted: true})
	if err != nil {
		t.Fatal(err)
	}
	workspace, err := repo.PrepareDisposableWorkspace(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close(ctx)
	if got, err := os.ReadFile(filepath.Join(workspace.Root, "module")); err != nil || string(got) != "regular file\n" {
		t.Fatalf("gitlink replacement = %q, %v", got, err)
	}
}

func TestBulkIndexRemovalsDoNotBecomeCommandArguments(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	repo := Repo{Root: root}
	dir := strings.Repeat("long", 40)
	if runtime.GOOS != "windows" {
		dir = filepath.Join(dir, dir, dir, dir)
	}
	if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
		t.Fatal(err)
	}
	// Individual path exclusions would exceed macOS's argument limit.
	for i := range 1700 {
		writeGitFile(t, filepath.Join(root, dir, fmt.Sprintf("file-%04d", i)), "same\n")
	}
	gitTest(t, root, "add", dir)
	gitTest(t, root, "commit", "-m", "test(git): track many files with long paths")
	gitTest(t, root, "rm", "-r", "--cached", dir)
	writeGitFile(t, filepath.Join(root, "app.txt"), "actual change\n")
	before, err := os.ReadFile(filepath.Join(root, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	target, err := repo.ResolveTarget(ctx, TargetOptions{Uncommitted: true})
	if err != nil {
		t.Fatal(err)
	}
	paths, err := repo.ChangedPaths(ctx, target)
	if err != nil || !slices.Equal(paths, []string{"app.txt"}) {
		t.Fatalf("changed paths = %d, %v", len(paths), err)
	}
	if after, err := os.ReadFile(filepath.Join(root, ".git", "index")); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("bulk comparison changed the real index: %v", err)
	}
}

func TestIsolatedCloneUsesOnlyProtectedOwnershipExceptions(t *testing.T) {
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(newGitRepository(t))
	if err != nil {
		t.Fatal(err)
	}
	repo := Repo{Root: root}
	dir := newGitRepository(t)
	env, err := isolatedGitEnvironment(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Exercise Git's actual ownership checks without changing file owners.
	env = append(env, "GIT_TEST_ASSUME_DIFFERENT_OWNER=1")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	dest := filepath.Join(dir, "clone")
	if _, err := gitBytesEnv(ctx, dir, env, "clone", "--no-checkout", "--no-hardlinks", "--", root, dest); err == nil {
		t.Skip("Git does not simulate ownership checks on local clones")
	}
	gitTest(t, dir, "config", "--global", "--add", "safe.directory", "*")
	gitTest(t, dir, "config", "--global", "--add", "safe.directory", "")
	gitTest(t, dir, "config", "--local", "--add", "safe.directory", "*")
	if err := repo.isolatedClone(ctx, dir, env, dest, "--no-hardlinks"); err == nil {
		t.Fatal("an empty global reset or a repository-local exception granted trust")
	}
	gitTest(t, dir, "config", "--global", "--add", "safe.directory", filepath.Join(root, ".git"))
	if err := repo.isolatedClone(ctx, dir, env, dest, "--no-hardlinks"); err != nil {
		t.Fatalf("explicit ownership exception lost: %v", err)
	}
	if err := repo.isolatedClone(ctx, dir, env, filepath.Join(dir, "shared"), "--local", "--shared"); err != nil {
		t.Fatalf("explicit ownership exception lost for replacement check: %v", err)
	}
}

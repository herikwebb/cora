package gitx

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResolveTargetsAndVerifyFingerprint(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	base := gitTestOutput(t, root, "rev-parse", "HEAD")
	baseFile, found, err := (Repo{Root: root}).ReadFileAt(ctx, base, "app.txt")
	if err != nil || !found || string(baseFile) != "base\n" {
		t.Fatalf("base file = %q, %v, %v", baseFile, found, err)
	}
	if _, found, err := (Repo{Root: root}).ReadFileAt(ctx, base, "missing.txt"); err != nil || found {
		t.Fatalf("missing file = found %v, error %v", found, err)
	}
	if _, _, err := (Repo{Root: root}).ReadFileAt(ctx, base, "../outside"); err == nil {
		t.Fatal("expected parent traversal path to fail")
	}
	gitTest(t, root, "switch", "-c", "feature")
	writeGitFile(t, filepath.Join(root, "app.txt"), "base\nfeature\n")
	gitTest(t, root, "add", "app.txt")
	gitTest(t, root, "commit", "-m", "feat(app): add feature")
	head := gitTestOutput(t, root, "rev-parse", "HEAD")

	repo, err := Discover(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	branch, err := repo.ResolveTarget(ctx, TargetOptions{Base: "main", RequireClean: true})
	if err != nil {
		t.Fatal(err)
	}
	if branch.Mode != "branch" || branch.BaseSHA != base || branch.HeadSHA != head || !branch.Finalizable {
		t.Fatalf("unexpected branch target: %#v", branch)
	}
	valid, err := repo.VerifyTarget(ctx, branch)
	if err != nil || !valid {
		t.Fatalf("verify target = %v, %v", valid, err)
	}
	changedPaths, err := repo.ChangedPaths(ctx, branch)
	if err != nil || len(changedPaths) != 1 || changedPaths[0] != "app.txt" {
		t.Fatalf("changed paths = %v, %v", changedPaths, err)
	}

	commit, err := repo.ResolveTarget(ctx, TargetOptions{Commit: "HEAD", RequireClean: true})
	if err != nil || commit.Mode != "commit" || commit.DiffHash != branch.DiffHash {
		t.Fatalf("unexpected commit target: %#v, %v", commit, err)
	}
	rangeTarget, err := repo.ResolveTarget(ctx, TargetOptions{Range: "main..HEAD", RequireClean: true})
	if err != nil || rangeTarget.Mode != "range" || rangeTarget.DiffHash != branch.DiffHash {
		t.Fatalf("unexpected range target: %#v, %v", rangeTarget, err)
	}

	gitTest(t, root, "switch", "main")
	workspace, err := repo.PrepareWorkspace(ctx, commit)
	if err != nil {
		t.Fatal(err)
	}
	if workspace.Root == repo.Root {
		t.Fatal("arbitrary commit should use a temporary worktree")
	}
	workspaceHead := gitTestOutput(t, workspace.Root, "rev-parse", "HEAD")
	if workspaceHead != head {
		t.Fatalf("workspace HEAD = %s, want %s", workspaceHead, head)
	}
	workspaceRoot := workspace.Root
	if err := workspace.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(workspaceRoot); !os.IsNotExist(err) {
		t.Fatalf("temporary workspace was not removed: %v", err)
	}

	writeGitFile(t, filepath.Join(root, "untracked.txt"), "one\n")
	if _, err := repo.ResolveTarget(ctx, TargetOptions{Base: "main", RequireClean: true}); err == nil {
		t.Fatal("expected clean-tree enforcement")
	}
	worktree, err := repo.ResolveTarget(ctx, TargetOptions{Uncommitted: true})
	if err != nil {
		t.Fatal(err)
	}
	if worktree.Finalizable || worktree.Mode != "uncommitted" {
		t.Fatalf("unexpected worktree target: %#v", worktree)
	}
	changedPaths, err = repo.ChangedPaths(ctx, worktree)
	if err != nil || len(changedPaths) != 1 || changedPaths[0] != "untracked.txt" {
		t.Fatalf("uncommitted changed paths = %v, %v", changedPaths, err)
	}
	diff, err := repo.ReviewDiff(ctx, worktree)
	if err != nil {
		t.Fatal(err)
	}
	if len(diff) == 0 {
		t.Fatal("working-tree review diff is empty")
	}
	writeGitFile(t, filepath.Join(root, "untracked.txt"), "two\n")
	valid, err = repo.VerifyTarget(ctx, worktree)
	if err != nil || valid {
		t.Fatalf("changed worktree should invalidate fingerprint: %v, %v", valid, err)
	}
}

func TestUncommittedRejectsStagedEditsUndoneInWorkingTree(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	repo := Repo{Root: root}
	app := filepath.Join(root, "app.txt")
	writeGitFile(t, app, "staged edit\n")
	gitTest(t, root, "add", "app.txt")
	opts := TargetOptions{Uncommitted: true}
	target, err := repo.ResolveTarget(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	writeGitFile(t, app, "base\n")
	if _, err := repo.ResolveTarget(ctx, opts); err == nil || !strings.Contains(err.Error(), "no net patch") {
		t.Fatalf("expected empty net patch to be rejected, got %v", err)
	}
	if valid, err := repo.VerifyTarget(ctx, target); err != nil || valid {
		t.Fatalf("expected previous patch to be stale, got %v, %v", valid, err)
	}
}

func TestUncommittedPrivateIndexPreservesRacyTimestamp(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	gitTest(t, root, "config", "core.trustctime", "false")
	gitTest(t, root, "config", "core.checkStat", "minimal")
	app := filepath.Join(root, "app.txt")
	// Simulate an edit within the filesystem timestamp granularity. Git
	// checks file contents when the cached stat and index times coincide.
	stamp := time.Unix(1700000000, 0)
	setTime := func(path string) {
		t.Helper()
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	writeGitFile(t, app, "staged\n")
	setTime(app)
	gitTest(t, root, "add", "app.txt")
	writeGitFile(t, app, "edited\n")
	setTime(app)
	setTime(filepath.Join(root, ".git", "index"))

	repo, err := Discover(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	target, err := repo.ResolveTarget(ctx, TargetOptions{Uncommitted: true})
	if err != nil {
		t.Fatal(err)
	}
	patch, err := repo.ReviewDiff(ctx, target)
	want := gitTestOutput(t, root, "--no-optional-locks", "diff", "--binary", "--no-ext-diff", "--no-textconv", "HEAD")
	if err != nil || !strings.Contains(string(patch), "+edited\n") || strings.TrimSpace(string(patch)) != want {
		t.Fatalf("working-tree patch = %s, %v; want %s", patch, err, want)
	}
}

func TestUncommittedPatchChecksumAndIndexDrift(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	repo, err := Discover(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "app.txt")
	writeGitFile(t, file, "first staged version\n")
	gitTest(t, root, "add", "app.txt")
	writeGitFile(t, file, "unstaged\n")
	writeGitFile(t, filepath.Join(root, "new file.bin"), "\x00\x01\xff")
	opts := TargetOptions{Uncommitted: true}
	target, err := repo.ResolveTarget(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	diff, err := repo.ReviewDiff(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("%x", sha256.Sum256(diff)); target.DiffHash != want {
		t.Fatalf("diff_hash = %s, want target.diff SHA-256 %s", target.DiffHash, want)
	}
	if ok, err := repo.VerifyTarget(ctx, target); err != nil || !ok {
		t.Fatalf("unchanged target = %v, %v", ok, err)
	}

	// Same patch, same porcelain status codes, different staged blob.
	writeGitFile(t, file, "second staged version\n")
	gitTest(t, root, "add", "app.txt")
	writeGitFile(t, file, "unstaged\n")
	next, err := repo.ResolveTarget(ctx, opts)
	if err != nil || next.DiffHash != target.DiffHash {
		t.Fatalf("same patch = %#v, %v", next, err)
	}
	if ok, err := repo.VerifyTarget(ctx, target); err != nil || ok {
		t.Fatalf("index drift = %v, %v", ok, err)
	}
}

func TestResolveAutoFixTargetCapturesFullBranchAndWorkingTree(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	base := gitTestOutput(t, root, "rev-parse", "HEAD")
	gitTest(t, root, "switch", "-c", "feature")
	writeGitFile(t, filepath.Join(root, "app.txt"), "base\nfeature\n")
	gitTest(t, root, "add", "app.txt")
	gitTest(t, root, "commit", "-m", "feat(app): add feature")
	head := gitTestOutput(t, root, "rev-parse", "HEAD")
	writeGitFile(t, filepath.Join(root, "app.txt"), "base\nfeature\nfixed\n")
	writeGitFile(t, filepath.Join(root, "new.txt"), "new file\n")
	repo, err := Discover(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	target, err := repo.ResolveAutoFixTarget(ctx, "main", base, head)
	if err != nil {
		t.Fatal(err)
	}
	if target.Mode != "working-tree" || !target.Finalizable || target.BaseSHA != base || target.HeadSHA != head {
		t.Fatalf("auto-fix target = %#v", target)
	}
	diff, err := repo.ReviewDiff(ctx, target)
	if err != nil || !strings.Contains(string(diff), "+feature") || !strings.Contains(string(diff), "+fixed") || !strings.Contains(string(diff), "new.txt") {
		t.Fatalf("full auto-fix diff:\n%s\nerror: %v", diff, err)
	}
	workspace, err := repo.PrepareDisposableWorkspace(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close(ctx)
	if info, err := os.Stat(filepath.Join(workspace.Root, ".git")); err != nil || !info.IsDir() {
		t.Fatalf("disposable workspace does not have independent Git data: %v", err)
	}
	if remotes := gitTestOutput(t, workspace.Root, "remote"); remotes != "" {
		t.Fatalf("disposable workspace retained remotes: %q", remotes)
	}
	if contents, err := os.ReadFile(filepath.Join(workspace.Root, "app.txt")); err != nil || string(contents) != "base\nfeature\nfixed\n" {
		t.Fatalf("materialized app.txt = %q, %v", contents, err)
	}
	if contents, err := os.ReadFile(filepath.Join(workspace.Root, "new.txt")); err != nil || string(contents) != "new file\n" {
		t.Fatalf("materialized new.txt = %q, %v", contents, err)
	}
	if valid, err := repo.VerifyTarget(ctx, target); err != nil || !valid {
		t.Fatalf("verify exact auto-fix target = %v, %v", valid, err)
	}
	sourceStatus := gitTestOutput(t, root, "status", "--short")
	writeGitFile(t, filepath.Join(workspace.Root, "reviewer.tmp"), "disposable\n")
	gitTest(t, workspace.Root, "add", ".")
	gitTest(t, workspace.Root, "-c", "user.name=CORA Reviewer", "-c", "user.email=reviewer@example.invalid", "commit", "-m", "test: mutate disposable clone")
	if status := gitTestOutput(t, root, "status", "--short"); status != sourceStatus {
		t.Fatalf("disposable Git mutation changed source status: before=%q after=%q", sourceStatus, status)
	}
	if current := gitTestOutput(t, root, "rev-parse", "HEAD"); current != head {
		t.Fatalf("disposable Git mutation changed source HEAD: %s", current)
	}
	writeGitFile(t, filepath.Join(root, "app.txt"), "changed again\n")
	if valid, err := repo.VerifyTarget(ctx, target); err != nil || valid {
		t.Fatalf("changed auto-fix target should be stale = %v, %v", valid, err)
	}
}

func TestPrepareDisposableWorkspaceSnapshotUsesCapturedPatch(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	base := gitTestOutput(t, root, "rev-parse", "HEAD")
	gitTest(t, root, "switch", "-c", "feature")
	writeGitFile(t, filepath.Join(root, "app.txt"), "base\nfeature\n")
	gitTest(t, root, "add", "app.txt")
	gitTest(t, root, "commit", "-m", "feat(app): add feature")
	head := gitTestOutput(t, root, "rev-parse", "HEAD")
	writeGitFile(t, filepath.Join(root, "app.txt"), "base\nfeature\nreviewed fix\n")

	repo, err := Discover(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	target, err := repo.ResolveAutoFixTarget(ctx, "main", base, head)
	if err != nil {
		t.Fatal(err)
	}
	capturedPatch, err := repo.ReviewDiff(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	writeGitFile(t, filepath.Join(root, "app.txt"), "base\nfeature\nunreviewed concurrent edit\n")

	workspace, err := repo.PrepareDisposableWorkspaceSnapshot(ctx, target, capturedPatch)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close(ctx)
	contents, err := os.ReadFile(filepath.Join(workspace.Root, "app.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(contents), "base\nfeature\nreviewed fix\n"; got != want {
		t.Fatalf("snapshot contents = %q, want %q", got, want)
	}
}

func TestDisposableWorkspaceCloseRepairsUntrustedPermissions(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	repo, err := Discover(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	head := gitTestOutput(t, root, "rev-parse", "HEAD")
	workspace, err := repo.createDisposableClone(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	workspaceRoot := workspace.Root
	locked := filepath.Join(workspaceRoot, "locked")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "artifact"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(locked, 0o700) }()

	if err := workspace.Close(ctx); err != nil {
		t.Fatalf("close permission-locked disposable workspace: %v", err)
	}
	if _, err := os.Stat(workspaceRoot); !os.IsNotExist(err) {
		t.Fatalf("disposable workspace survived cleanup: %v", err)
	}
}

func TestWorkspaceCloseCompletesAfterParentCancellation(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	repo, err := Discover(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	head := gitTestOutput(t, root, "rev-parse", "HEAD")
	workspace, err := repo.createTemporaryWorkspace(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	workspaceRoot := workspace.Root
	workspaceParent := workspace.parent

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := workspace.Close(canceled); err != nil {
		t.Fatalf("close with canceled parent: %v", err)
	}
	if _, err := os.Stat(workspaceParent); !os.IsNotExist(err) {
		t.Fatalf("temporary workspace survived cleanup: %v", err)
	}
	if listed := gitTestOutput(t, root, "worktree", "list", "--porcelain"); strings.Contains(listed, workspaceRoot) {
		t.Fatalf("canceled cleanup left Git worktree registration:\n%s", listed)
	}
}

func newGitRepository(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	gitTest(t, root, "init", "-b", "main")
	gitTest(t, root, "config", "user.name", "CORA Test")
	gitTest(t, root, "config", "user.email", "cora@example.invalid")
	writeGitFile(t, filepath.Join(root, "app.txt"), "base\n")
	gitTest(t, root, "add", "app.txt")
	gitTest(t, root, "commit", "-m", "chore: initialize test repository")
	return root
}

func gitTest(t *testing.T, root string, args ...string) {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", root}, args...)...)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
}

func gitTestOutput(t *testing.T, root string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", root}, args...)...)
	output, err := command.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	if len(output) > 0 && output[len(output)-1] == '\n' {
		output = output[:len(output)-1]
	}
	return string(output)
}

func writeGitFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestNormalizeRemoteIdentityRemovesCredentialsAndGitSuffix(t *testing.T) {
	tests := map[string]string{
		"git@github.com:herikwebb/cora.git":                 "github.com/herikwebb/cora",
		"https://token@github.com/herikwebb/cora.git?x=one": "github.com/herikwebb/cora",
	}
	for remote, want := range tests {
		if got := normalizeRemoteIdentity(remote); got != want {
			t.Errorf("normalizeRemoteIdentity(%q) = %q, want %q", remote, got, want)
		}
	}
}

func TestCloneIgnoresUnresolvableOwnershipException(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	cfg := filepath.Join(t.TempDir(), "global")
	writeGitFile(t, cfg, "[safe]\n    directory = ~absent-cora-test-fixture-363173/foo\n")
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	head := gitTestOutput(t, root, "rev-parse", "HEAD")
	workspace, err := (Repo{Root: root}).createDisposableClone(ctx, head)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close(ctx)
}

func TestAutoFixRejectsIndexOnlyRemovalOfUnchangedFile(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	base := gitTestOutput(t, root, "rev-parse", "HEAD")
	gitTest(t, root, "switch", "-c", "feature")
	writeGitFile(t, filepath.Join(root, "feat.txt"), "addition\n")
	gitTest(t, root, "add", "feat.txt")
	gitTest(t, root, "commit", "-m", "test(git): add a feature file")
	head := gitTestOutput(t, root, "rev-parse", "HEAD")
	repo := Repo{Root: root}
	target, err := repo.ResolveAutoFixTarget(ctx, "main", base, head)
	if err != nil {
		t.Fatal(err)
	}
	gitTest(t, root, "rm", "--cached", "app.txt")
	if valid, err := repo.VerifyTarget(ctx, target); valid || err == nil || !strings.Contains(err.Error(), "Git index") {
		t.Fatalf("accepted auto-fix after staged deletion: valid=%v err=%v", valid, err)
	}
	if _, err := repo.ResolveAutoFixTarget(ctx, "main", base, head); err == nil || !strings.Contains(err.Error(), "Git index") {
		t.Fatalf("resolved an auto-fix target after staged deletion: %v", err)
	}
	gitTest(t, root, "restore", "--staged", "app.txt")
	if valid, err := repo.VerifyTarget(ctx, target); !valid || err != nil {
		t.Fatalf("restoring the index did not restore the target: valid=%v err=%v", valid, err)
	}
}

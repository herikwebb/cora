package gitx

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestUntrackedPatchUsesRawContentsWithoutRunningFilters(t *testing.T) {
	ctx := context.Background()
	root := newGitRepository(t)
	writeGitFile(t, filepath.Join(root, ".gitattributes"), "scratch.txt filter=observe\n")
	gitTest(t, root, "add", ".gitattributes")
	gitTest(t, root, "commit", "-m", "test(git): set a clean filter on new files")
	gitTest(t, root, "config", "filter.observe.clean", "tee observed.txt | tr a-z A-Z")
	files := map[string]string{"scratch.txt": "raw contents\n", "-": "literal dash\n", "empty": "", "new file.bin": "\x00\x01\xff"}
	for name, contents := range files {
		writeGitFile(t, filepath.Join(root, name), contents)
	}
	repo := Repo{Root: root}
	target, err := repo.ResolveTarget(ctx, TargetOptions{Uncommitted: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "observed.txt")); !os.IsNotExist(err) {
		t.Fatalf("resolving target ran the clean filter: %v", err)
	}
	diff, err := repo.ReviewDiff(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(diff, []byte("diff --git a/- b/-\n")) || !bytes.Contains(diff, []byte("+raw contents\n")) {
		t.Fatalf("untracked patch changed file contents or paths:\n%s", diff)
	}
	if ok, err := repo.VerifyTarget(ctx, target); err != nil || !ok {
		t.Fatalf("unchanged target = %v, %v", ok, err)
	}
	if _, err := os.Stat(filepath.Join(root, "observed.txt")); !os.IsNotExist(err) {
		t.Fatalf("capture or verification ran the clean filter: %v", err)
	}
	template := t.TempDir()
	if err := os.Mkdir(filepath.Join(template, "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeGitFile(t, filepath.Join(template, "info", "attributes"), "*.txt text\n")
	t.Setenv("GIT_TEMPLATE_DIR", template)
	workspace, err := repo.PrepareDisposableWorkspaceSnapshot(ctx, target, diff)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close(ctx)
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(workspace.Root, name))
		if err != nil || string(got) != want {
			t.Errorf("materialized %q = %q, %v, want %q", name, got, err, want)
		}
	}
	writeGitFile(t, filepath.Join(root, "-"), "changed dash\n")
	if ok, err := repo.VerifyTarget(ctx, target); err != nil || ok {
		t.Fatalf("changed dash file = %v, %v", ok, err)
	}
}

func TestUntrackedPatchPreservesExecutableAndSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix symlinks and executable bits")
	}
	ctx := context.Background()
	root := newGitRepository(t)
	global := filepath.Join(t.TempDir(), "config")
	writeGitFile(t, global, "[core]\nsymlinks = false\n")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	script := filepath.Join(root, "run")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing target", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	repo := Repo{Root: root}
	target, err := repo.ResolveTarget(ctx, TargetOptions{Uncommitted: true})
	if err != nil {
		t.Fatal(err)
	}
	workspace, err := repo.PrepareDisposableWorkspace(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close(ctx)
	if info, err := os.Stat(filepath.Join(workspace.Root, "run")); err != nil || info.Mode()&0o100 == 0 {
		t.Fatalf("missing executable: %v, %v", info, err)
	}
	if got, err := os.Readlink(filepath.Join(workspace.Root, "link")); err != nil || got != "missing target" {
		t.Fatalf("materialized symlink = %q, %v", got, err)
	}
	if err := os.Chmod(script, 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.VerifyTarget(ctx, target); err != nil || ok {
		t.Fatalf("changed executable mode = %v, %v", ok, err)
	}
}

func TestUntrackedDirectoryStopsWorkingTreeReview(t *testing.T) {
	root := newGitRepository(t)
	writeGitFile(t, filepath.Join(root, "app.txt"), "also changed\n")
	gitTest(t, root, "init", "nested")
	writeGitFile(t, filepath.Join(root, "nested", "new.txt"), "not represented by a file diff\n")
	repo := Repo{Root: root}
	if _, err := repo.ResolveTarget(context.Background(), TargetOptions{Uncommitted: true}); err == nil || !strings.Contains(err.Error(), "nested") {
		t.Fatalf("expected an error naming the nested repository, got %v", err)
	}
}

package gitx

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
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

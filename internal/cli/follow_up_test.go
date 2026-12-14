package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/herikwebb/cora/internal/model"
	"github.com/herikwebb/cora/internal/record"
)

func TestFollowUpReviewsChangedCommitAndRetainsHistoryOnRetry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	t.Setenv("CORA_PROVIDER_QUEUE_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	gitCLI(t, root, "init", "-b", "main")
	gitCLI(t, root, "config", "user.name", "CORA Test")
	gitCLI(t, root, "config", "user.email", "cora@example.invalid")
	bin := filepath.Join(t.TempDir(), "reviewer")
	writeCLIFile(t, filepath.Join(root, ".cora", "config.toml"), fmt.Sprintf(`
minimum_approvals = 1
[reviewers.codex]
command = %q
[reviewers.claude]
enabled = false
`, bin))
	commit := func(contents string) {
		writeCLIFile(t, filepath.Join(root, "app.txt"), contents)
		gitCLI(t, root, "add", ".")
		gitCLI(t, root, "commit", "-m", "test(app): exercise "+contents)
	}
	commit("base")
	gitCLI(t, root, "switch", "-c", "feature")
	commit("feature")
	store := record.New(filepath.Join(root, ".git"))
	invoke := func(t *testing.T, report model.ReviewReport, args ...string) (model.Manifest, model.Decision) {
		t.Helper()
		contents, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		script := `#!/bin/sh
case "$1" in
  --version) echo "codex-cli test"; exit 0 ;;
  login) echo "Logged in using ChatGPT"; exit 0 ;;
  exec) ;;
  *) exit 1 ;;
esac
cat >/dev/null
while [ "$1" != "--output-last-message" ]; do shift || exit 1; done
cat > "$2" <<'REPORT'
` + string(contents) + "\nREPORT\n"
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := newRootCommand()
		cmd.SetArgs(append([]string{"-C", root}, args...))
		err = cmd.Execute()
		if slices.Contains(args, "--uncommitted") {
			if err != (stateError{state: model.StateIncomplete}) {
				t.Fatalf("advisory review error = %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		run, err := store.Resolve("latest")
		if err != nil {
			t.Fatal(err)
		}
		manifest, err := record.LoadManifest(run)
		if err != nil {
			t.Fatal(err)
		}
		decision, err := record.LoadDecision(run)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.ValidateReviewArtifacts(run, manifest); err != nil {
			t.Fatal(err)
		}
		return manifest, decision
	}
	report := model.ReviewReport{
		SchemaVersion: "1", Verdict: "approve", ContextComplete: true,
		Findings: []model.Finding{
			{ID: "F1", File: "app.txt", Line: 1, Severity: "minor", Claim: "Unexpected empty output", Evidence: "No default"},
			{ID: "F2", File: "app.txt", Line: 12, Severity: "note", Claim: "Retain the old spelling", Evidence: "The external format changed"},
		},
	}
	first, original := invoke(t, report, "review")
	if len(original.Findings) != 2 || original.FollowUp != nil {
		t.Fatalf("initial decision = %#v", original)
	}
	commit("fixed")
	report.Findings = nil
	report.Reassessments = []model.Reassessment{{FindingID: original.Findings[0].ID, Status: "resolved", Evidence: "A default now covers empty input"}}
	next, decision := invoke(t, report, "review", "--follow-up", "latest", "--accept-design", original.Findings[1].ID+"=Preserve the new format")
	if next.ParentRunID != "" || next.Target.DiffHash == first.Target.DiffHash || next.FollowUp == nil || next.FollowUp.RunID != first.RunID || len(next.CarriedFindings) != 0 || next.Reviewers[0].ReusedFromRunID != "" {
		t.Fatalf("not a fresh review: %#v", next)
	}
	comparison := decision.FollowUp
	if comparison == nil || len(comparison.Resolved) != 1 || len(comparison.AcceptedDesigns) != 1 || len(comparison.Unverified) != 0 {
		t.Fatalf("comparison = %#v", comparison)
	}
	var output bytes.Buffer
	printFollowUp(&output, comparison)
	for _, want := range []string{first.RunID, "Resolved (1)", "A default now covers empty input", "Preserve the new format"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("missing %q in %s", want, output.String())
		}
	}
	child, retried := invoke(t, report, "retry", next.RunID, "--reviewer", "codex")
	if child.ParentRunID != next.RunID || !reflect.DeepEqual(child.FollowUp, next.FollowUp) || !reflect.DeepEqual(retried.FollowUp, comparison) {
		t.Fatalf("retry lost comparison with %s: %#v", first.RunID, retried.FollowUp)
	}
	retryRun, err := store.Resolve(child.RunID)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("mismatched parent context", func(t *testing.T) {
		parent, err := store.Resolve(next.RunID)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(parent.Path, "manifest.json")
		changed := *next.FollowUp
		changed.RunID = "another-source"
		for _, history := range []*model.FollowUpContext{nil, &changed} {
			altered := next
			altered.FollowUp = history
			if err := record.WriteJSON(path, altered); err != nil {
				t.Fatal(err)
			}
			if _, err := store.ExactDiffReviewerLineage(retryRun, child.Target, child.RepositoryIdentity); err == nil || !strings.Contains(err.Error(), "different follow-up context") {
				t.Fatalf("mixed retry history error = %v", err)
			}
		}
		if err := record.WriteJSON(path, next); err != nil {
			t.Fatal(err)
		}
	})
	assessment := &child.Reviewers[0].Report.Reassessments[0]
	assessment.Status = "uncertain"
	if err := record.WriteJSON(filepath.Join(retryRun.Path, "manifest.json"), child); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ExactDiffReviewerLineage(retryRun, child.Target, child.RepositoryIdentity); err == nil || !strings.Contains(err.Error(), "follow-up assessments") {
		t.Fatalf("altered reassessment error = %v", err)
	}
	assessment.Status = "resolved"
	child.FollowUp.AcceptedDesigns[0].Reason = "changed after review"
	if err := store.ValidateReviewArtifacts(retryRun, child); err == nil || !strings.Contains(err.Error(), "follow-up context") {
		t.Fatalf("altered historical input error = %v", err)
	}
	child.FollowUp.RunID = "different-run"
	if err := store.ValidateReviewArtifacts(retryRun, child); err == nil || !strings.Contains(err.Error(), "follow-up source") {
		t.Fatalf("changed comparison source error = %v", err)
	}
	child.FollowUp = nil
	for _, want := range []string{"follow-up source", "missing its context and decision hash"} {
		if err := record.WriteJSON(filepath.Join(retryRun.Path, "manifest.json"), child); err != nil {
			t.Fatal(err)
		}
		if err := store.ValidateReviewArtifacts(retryRun, child); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("removed comparison error = %v, want %s", err, want)
		}
		cmd := newRootCommand()
		cmd.SetArgs([]string{"-C", root, "retry", child.RunID, "--reviewer", "codex"})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("removed comparison on retry error = %v, want %s", err, want)
		}
		child.DecisionHash = ""
	}
	if _, err := loadFollowUp(store, first.RunID, "another-repo", nil); err == nil {
		t.Fatal("accepted an unrelated repository")
	}
	t.Run("uncommitted", func(t *testing.T) {
		writeCLIFile(t, filepath.Join(root, "app.txt"), "working fix")
		writeCLIFile(t, filepath.Join(root, "new.txt"), "new file")
		manifest, advisory := invoke(t, report, "review", "--uncommitted", "--follow-up", first.RunID, "--accept-design", original.Findings[1].ID+"=Preserve the new format")
		if manifest.Target.Mode != "uncommitted" || manifest.Target.Finalizable || advisory.State != model.StateIncomplete ||
			!strings.Contains(advisory.Reason, "advisory") || !reflect.DeepEqual(advisory.FollowUp, comparison) {
			t.Fatalf("uncommitted follow-up = %+v", advisory)
		}
	})
	writeCLIFile(t, filepath.Join(original.RecordPath, "target.diff"), "corrupt")
	if _, err := loadFollowUp(store, first.RunID, first.RepositoryIdentity, nil); err == nil || !strings.Contains(err.Error(), "target.diff") {
		t.Fatalf("tampered patch error = %v", err)
	}
}

func TestFollowUpCarriesUnverifiedAndAcceptedDecisions(t *testing.T) {
	decision := model.Decision{RunID: "previous", FollowUp: &model.FollowUpReport{
		Unverified:      []model.FindingComparison{{Previous: model.ConsolidatedFinding{ID: "a"}}},
		AcceptedDesigns: []model.DesignDecision{{FindingID: "b", Reason: "Existing contract"}},
	}}
	history, err := followUpContext(decision, nil)
	if err != nil || len(history.Findings) != 1 || history.Findings[0].ID != "a" || len(history.AcceptedDesigns) != 1 || history.AcceptedDesigns[0].FindingID != "b" {
		t.Fatalf("history = %#v, %v", history, err)
	}
	for _, invalid := range [][]string{{"a"}, {"a=  "}, {"other=missing"}, {"a=x", "a=y"}} {
		if _, err := followUpContext(decision, invalid); err == nil {
			t.Fatalf("accepted choices %q", invalid)
		}
	}
}

func TestNewFollowUpFindingsAreGroupedByCause(t *testing.T) {
	var out bytes.Buffer
	report := &model.FollowUpReport{New: []model.ConsolidatedFinding{
		{ID: "new", ChangeRelation: model.ChangeRegression},
		{ID: "old", ChangeRelation: model.ChangePreExisting},
		{ID: "legacy"},
	}}
	printFollowUp(&out, report)
	for _, want := range []string{
		"Newly reported regressions (1)\n    new",
		"Newly discovered pre-existing issues (1)\n    old",
		"New findings with uncertain origin (1)\n    legacy",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("wanted %q in %s", want, out.String())
		}
	}
}

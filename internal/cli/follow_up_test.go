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
	"time"

	"github.com/herikwebb/cora/internal/model"
	"github.com/herikwebb/cora/internal/record"
	"github.com/herikwebb/cora/internal/verdict"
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
		if manifest.FollowUp != nil {
			prompt, err := os.ReadFile(filepath.Join(run.Path, "prompt.md"))
			if err != nil || !bytes.Contains(prompt, []byte(`"reassessments": null`)) {
				t.Fatalf("follow-up prompt lacks guidance for targeted passes: %v", err)
			}
		}
		return manifest, decision
	}
	report := model.ReviewReport{
		SchemaVersion: "1", Verdict: "approve", ContextComplete: true,
		Findings: []model.Finding{
			{ID: "F1", File: "app.txt", Line: 1, Severity: "minor", Claim: "Unexpected empty output", Evidence: "No default"},
			{ID: "F2", File: "app.txt", Line: 12, Severity: "note", Kind: model.KindPreference, Claim: "Retain the old spelling", Evidence: "The external format changed"},
		},
	}
	first, original := invoke(t, report, "review")
	if len(original.Findings) != 2 || original.FollowUp != nil {
		t.Fatalf("initial decision = %#v", original)
	}
	commit("fixed")
	report.Findings = nil
	report.Reassessments = []model.Reassessment{
		{FindingID: original.Findings[0].ID, Status: "resolved", Evidence: "A default now covers empty input"},
		{FindingID: original.Findings[1].ID, Status: "resolved", Evidence: "Clients accept the new spelling"},
	}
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
	t.Run("selective retry reopens an accepted design", func(t *testing.T) {
		lineage, err := store.ExactDiffReviewerLineage(retryRun, child.Target, child.RepositoryIdentity)
		if err != nil {
			t.Fatal(err)
		}
		// A fresh reviewer reports the same issue, making the retained
		// reviewer's previously hidden evidence visible in the comparison.
		reopened := verdict.CompareFollowUp(child.FollowUp, original.Findings[1:], lineage.Reviewers)
		accepted := &child.Reviewers[0].Report.Reassessments[1]
		if len(reopened.Unresolved) != 1 || reopened.Unresolved[0].Assessments["codex"] != *accepted {
			t.Fatalf("reopened design = %+v", reopened)
		}
		saved := accepted.Evidence
		accepted.Evidence = "altered after review"
		if err := record.WriteJSON(filepath.Join(retryRun.Path, "manifest.json"), child); err != nil {
			t.Fatal(err)
		}
		accepted.Evidence = saved
		if _, err := store.ExactDiffReviewerLineage(retryRun, child.Target, child.RepositoryIdentity); err == nil || !strings.Contains(err.Error(), "follow-up assessments") {
			t.Fatalf("altered design evidence error = %v", err)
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

func TestAcceptedPreferenceRetainsExplicitObjectionsAcrossReviews(t *testing.T) {
	first := model.Decision{RunID: "first", Findings: []model.ConsolidatedFinding{{ID: "old", Kind: model.KindPreference, Claim: "Retain the response format"}}}
	choice := []string{"old=Keep the new response format"}
	accepted, err := followUpContext(first, choice)
	if err != nil {
		t.Fatal(err)
	}
	if silent := verdict.CompareFollowUp(accepted, nil, nil); len(silent.Unverified) != 0 || len(silent.AcceptedDesigns) != 1 {
		t.Fatalf("undisputed choice: %+v", silent)
	}
	reviewer := func(status string) []model.ReviewerResult {
		return []model.ReviewerResult{{Reviewer: "codex", Status: "completed", Report: &model.ReviewReport{
			Verdict: "approve", ContextComplete: true,
			Reassessments: []model.Reassessment{{FindingID: "old", Status: status, Evidence: "Checked the existing client"}},
		}}}
	}
	for _, status := range []string{"uncertain", "unresolved"} {
		objection := verdict.CompareFollowUp(accepted, nil, reviewer(status))
		if len(objection.Unverified) != 1 || objection.Unverified[0].Assessments["codex"].Evidence == "" || len(objection.AcceptedDesigns) != 1 {
			t.Fatalf("%s objection lost: %+v", status, objection)
		}
		// Accept the choice only after the reviewer objected.
		history, err := followUpContext(first, nil)
		if err != nil {
			t.Fatal(err)
		}
		second := model.Decision{RunID: "second", FollowUp: verdict.CompareFollowUp(history, nil, reviewer(status))}
		next, err := followUpContext(second, choice)
		if err != nil || len(next.Findings) != 1 || !next.Findings[0].RequiresVerification || second.FollowUp.Unverified[0].Previous.RequiresVerification {
			t.Fatalf("verification requirement: %+v, %v", next, err)
		}
		silent := verdict.CompareFollowUp(next, nil, nil)
		if len(silent.Unverified) != 1 || len(silent.AcceptedDesigns) != 1 {
			t.Fatalf("silence cleared objection: %+v", silent)
		}
		if resolved := verdict.CompareFollowUp(next, nil, reviewer("resolved")); len(resolved.Resolved) != 1 {
			t.Fatalf("explicit recheck failed: %+v", resolved)
		}
	}
}

func TestAcceptedDesignCannotRetireAnUnverifiedDefectAcrossReviews(t *testing.T) {
	first := model.Decision{RunID: "first", Findings: []model.ConsolidatedFinding{{ID: "old", Kind: model.KindDefect, Claim: "Empty response"}}}
	history, err := followUpContext(first, []string{"old=Retain the API contract"})
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{model.KindUncertain, model.KindPreference} {
		second := model.Decision{RunID: "second", Findings: []model.ConsolidatedFinding{{ID: "moved", SourceIDs: []string{"old"}, Kind: kind}}}
		second.FollowUp = verdict.CompareFollowUp(history, second.Findings, nil)
		next, err := followUpContext(second, nil)
		if err != nil || len(next.Findings) != 1 || !next.Findings[0].RequiresVerification || second.Findings[0].RequiresVerification {
			t.Fatalf("lost prior verification requirement or mutated decision: %+v, %v", next, err)
		}
		third := model.Decision{RunID: "third", FollowUp: verdict.CompareFollowUp(next, nil, nil)}
		if len(third.FollowUp.Unverified) != 1 || len(third.FollowUp.AcceptedDesigns) != 1 {
			t.Fatalf("unverified defect dropped after %s classification: %+v", kind, third.FollowUp)
		}
		remaining, err := followUpContext(third, nil)
		if err != nil || len(remaining.Findings) != 1 || remaining.Findings[0].ID != "moved" {
			t.Fatalf("lost unresolved finding: %+v, %v", remaining, err)
		}
		resolved := verdict.CompareFollowUp(remaining, nil, []model.ReviewerResult{{
			Reviewer: "codex", Status: "completed", Report: &model.ReviewReport{
				Verdict: "approve", ContextComplete: true,
				Reassessments: []model.Reassessment{{FindingID: "moved", Status: "resolved", Evidence: "The response now contains the default value"}},
			},
		}})
		if len(resolved.Resolved) != 1 || len(resolved.Unverified) != 0 {
			t.Fatalf("explicit recheck did not close finding: %+v", resolved)
		}
	}
}

func TestFollowUpDoesNotShareDesignAcceptanceAcrossCombinedFindings(t *testing.T) {
	read := model.Finding{ID: "read", File: "app.go", Line: 10, Kind: model.KindPreference, Severity: "minor", Claim: "Missing read timeout"}
	write := model.Finding{ID: "write", File: "app.go", Line: 100, Kind: model.KindDefect, Severity: "minor", Claim: "Missing write timeout"}
	review := func(findings ...model.Finding) []model.ReviewerResult {
		return []model.ReviewerResult{{Reviewer: "codex", Status: "completed", Report: &model.ReviewReport{Verdict: "approve", ContextComplete: true, Findings: findings}}}
	}
	first := verdict.Evaluate("first", model.Target{}, review(read, write), nil, nil, 1, time.Now())
	if len(first.Findings) != 2 {
		t.Fatalf("initial findings = %+v", first.Findings)
	}
	read.ID, write.ID = first.Findings[0].ID, first.Findings[1].ID
	previous, err := followUpContext(first, []string{read.ID + "=Keep the current read behavior"})
	if err != nil {
		t.Fatal(err)
	}
	read.Line = 99
	for _, reviewers := range [][]model.ReviewerResult{review(write, read), review(read, write)} {
		second := verdict.Evaluate("second", model.Target{}, reviewers, nil, nil, 1, time.Now())
		if len(second.Findings) != 1 {
			t.Fatalf("expected combined finding: %+v", second.Findings)
		}
		second.FollowUp = verdict.CompareFollowUp(previous, second.Findings, reviewers)
		next, err := followUpContext(second, nil)
		if err != nil || len(next.Findings) != 2 || next.AcceptedDesigns[0].AppliesTo(write.ID) {
			t.Fatalf("design choice spread after consolidation: %+v, %v", next, err)
		}
		for _, issue := range next.Findings {
			if issue.RequiresVerification != (issue.ID == write.ID) {
				t.Fatalf("shared verification requirements: %+v", next.Findings)
			}
		}
		third := review()
		third[0].Report.Reassessments = []model.Reassessment{{FindingID: write.ID, Status: "uncertain", Evidence: "Write timeout remains unclear"}}
		report := verdict.CompareFollowUp(next, nil, third)
		if !slices.ContainsFunc(report.Unverified, func(item model.FindingComparison) bool {
			return item.Previous.ID == write.ID && item.Assessments["codex"].Status == "uncertain"
		}) {
			t.Fatalf("write concern disappeared on third review: %+v", report)
		}
	}
}

func TestFollowUpKeepsDistinctIssuesAtReusedLocations(t *testing.T) {
	first := model.Decision{RunID: "first", Findings: []model.ConsolidatedFinding{
		{ID: "read", File: "app.go", Line: 10, Kind: model.KindPreference, Claim: "Missing timeout"},
		{ID: "write", File: "app.go", Line: 100, Kind: model.KindDefect, Claim: "Missing timeout"},
	}}
	moved := first.Findings[0]
	moved.SourceIDs = []string{"write"}
	for _, choice := range [][]string{nil, {"read=Keep read behavior"}, {"write=Keep write behavior"}} {
		history, err := followUpContext(first, choice)
		if err != nil {
			t.Fatal(err)
		}
		second := model.Decision{RunID: "second", Findings: []model.ConsolidatedFinding{moved}}
		second.FollowUp = verdict.CompareFollowUp(history, second.Findings, nil)
		next, err := followUpContext(second, nil)
		if err != nil || len(next.Findings) == 0 || next.Findings[0].ID != "write" || !next.Findings[0].RequiresVerification || second.Findings[0].ID != "read" ||
			len(second.FollowUp.Unresolved) != 1 || second.FollowUp.Unresolved[0].CurrentID != "read" {
			t.Fatalf("moved finding lost its identity or decision link: %+v, %+v, %v", next, second, err)
		}
		var output bytes.Buffer
		printFollowUp(&output, second.FollowUp)
		if !strings.Contains(output.String(), "current finding read, use write") {
			t.Fatalf("missing comparison ID in %s", output.String())
		}
		if len(choice) > 0 {
			accepted := next.AcceptedDesigns[0]
			if accepted.AppliesTo("read") == accepted.AppliesTo("write") {
				t.Fatalf("design applies to both issues: %+v", accepted)
			}
			other := "read"
			if accepted.AppliesTo(other) {
				other = "write"
			}
			silent := verdict.CompareFollowUp(next, nil, nil)
			if !slices.ContainsFunc(silent.Unverified, func(entry model.FindingComparison) bool { return entry.Previous.ID == other }) {
				t.Fatalf("choice hid a separate issue: %+v", silent)
			}
			continue
		}
		third := verdict.CompareFollowUp(next, nil, []model.ReviewerResult{{Reviewer: "codex", Status: "completed", Report: &model.ReviewReport{
			Verdict: "approve", ContextComplete: true, Reassessments: []model.Reassessment{{FindingID: "read", Status: "resolved", Evidence: "Read timeout added"}},
		}}})
		if len(third.Resolved) != 1 || third.Resolved[0].Previous.ID != "read" || len(third.Unverified) != 1 || third.Unverified[0].Previous.ID != "write" {
			t.Fatalf("one answer resolved two concerns: %+v", third)
		}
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

func TestFindingKindIsIndependentOfSeverityAndConfidence(t *testing.T) {
	decision := model.Decision{Findings: []model.ConsolidatedFinding{
		{ID: "a", Severity: "minor", Kind: model.KindDefect, Claim: "API fails", Confidence: .99},
		{ID: "b", Severity: "minor", Kind: model.KindPreference, Claim: "Choose a different layout", Confidence: .55},
	}}
	var out bytes.Buffer
	printConsolidatedDetails(&out, decision)
	if strings.Count(out.String(), "Severity: Medium") != 2 ||
		!strings.Contains(out.String(), "Kind: demonstrated defect\n    Confidence: 99%") ||
		!strings.Contains(out.String(), "Kind: design preference\n    Confidence: 55%") {
		t.Fatalf("missing distinct assessments: %s", out.String())
	}
}

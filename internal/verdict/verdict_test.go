package verdict

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/herikwebb/cora/internal/model"
)

func TestEvaluate(t *testing.T) {
	approve := completedReview("codex", "approve")
	claudeApprove := completedReview("claude", "approve")
	geminiApprove := completedReview("gemini", "approve")
	requestChanges := completedReview("claude", "request_changes")
	abstain := completedReview("claude", "abstain")
	incomplete := model.ReviewerResult{Reviewer: "claude", Status: "incomplete"}
	majorFinding := completedReview("claude", "approve")
	majorFinding.Report.Findings = []model.Finding{{ID: "F1", Severity: "major", Claim: "bug", Evidence: "line 1"}}

	tests := []struct {
		name      string
		target    model.Target
		reviewers []model.ReviewerResult
		checks    []model.CheckResult
		minimum   int
		want      string
	}{
		{name: "consensus", target: finalTarget(), reviewers: []model.ReviewerResult{approve, claudeApprove}, minimum: 2, want: model.StateApproved},
		{name: "three provider consensus", target: finalTarget(), reviewers: []model.ReviewerResult{approve, claudeApprove, geminiApprove}, minimum: 3, want: model.StateApproved},
		{name: "Gemini counts toward quorum", target: finalTarget(), reviewers: []model.ReviewerResult{approve, geminiApprove}, minimum: 2, want: model.StateApproved},
		{name: "Gemini dissent blocks majority approval", target: finalTarget(), reviewers: []model.ReviewerResult{approve, claudeApprove, completedReview("gemini", "request_changes")}, minimum: 2, want: model.StateChangesRequested},
		{name: "Gemini incomplete fails closed despite quorum", target: finalTarget(), reviewers: []model.ReviewerResult{approve, claudeApprove, {Reviewer: "gemini", Status: "incomplete"}}, minimum: 2, want: model.StateIncomplete},
		{name: "explicit request outranks approval", target: finalTarget(), reviewers: []model.ReviewerResult{approve, requestChanges}, minimum: 2, want: model.StateChangesRequested},
		{name: "blocking finding", target: finalTarget(), reviewers: []model.ReviewerResult{approve, majorFinding}, minimum: 2, want: model.StateChangesRequested},
		{name: "request outranks abstention", target: finalTarget(), reviewers: []model.ReviewerResult{requestChanges, abstain}, minimum: 2, want: model.StateChangesRequested},
		{name: "abstention needs human", target: finalTarget(), reviewers: []model.ReviewerResult{approve, abstain}, minimum: 2, want: model.StateNeedsHuman},
		{name: "incomplete fails closed", target: finalTarget(), reviewers: []model.ReviewerResult{requestChanges, incomplete}, minimum: 2, want: model.StateIncomplete},
		{name: "failed check", target: finalTarget(), reviewers: []model.ReviewerResult{approve, claudeApprove}, checks: []model.CheckResult{{Name: "test", Status: "failed"}}, minimum: 2, want: model.StateChangesRequested},
		{name: "quorum not met", target: finalTarget(), reviewers: []model.ReviewerResult{approve}, minimum: 2, want: model.StateIncomplete},
		{name: "working tree is advisory", target: model.Target{Finalizable: false}, reviewers: []model.ReviewerResult{approve, claudeApprove}, minimum: 2, want: model.StateIncomplete},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			decision := Evaluate("run", test.target, test.reviewers, test.checks, []string{"blocker", "major"}, test.minimum, time.Unix(1, 0))
			if decision.State != test.want {
				t.Fatalf("state = %q, want %q (reason: %s)", decision.State, test.want, decision.Reason)
			}
		})
	}
}

func TestEvaluateDeduplicatesEquivalentFindings(t *testing.T) {
	codex := completedReview("codex", "request_changes")
	codex.Report.Findings = []model.Finding{{
		ID: "C1", Severity: "major", Confidence: 0.9, File: "app.go", Line: 42,
		Claim: "Concurrent writes can corrupt the shared cache", Evidence: "Both goroutines write the map", SuggestedFix: "Add a mutex",
	}}
	claude := completedReview("claude", "request_changes")
	claude.Report.Findings = []model.Finding{{
		ID: "A1", Severity: "minor", Confidence: 0.8, File: "app.go", Line: 43,
		Claim: "Shared cache can be corrupted by concurrent writes", Evidence: "The map is written without synchronization", SuggestedFix: "Protect it with a lock",
	}}
	decision := Evaluate("run", finalTarget(), []model.ReviewerResult{codex, claude}, nil, []string{"blocker", "major"}, 2, time.Unix(1, 0))
	if len(decision.Findings) != 1 || decision.OpenFindings["major"] != 1 || decision.OpenFindings["minor"] != 0 {
		t.Fatalf("consolidated findings = %#v, counts = %#v", decision.Findings, decision.OpenFindings)
	}
	finding := decision.Findings[0]
	if len(finding.Reviewers) != 2 || len(finding.Evidence) != 2 || len(finding.SuggestedFixes) != 2 {
		t.Fatalf("merged finding lost source detail: %#v", finding)
	}
}

func TestGeminiCorroborationRemovesSingleReviewerCrossExamination(t *testing.T) {
	codex := completedReview("codex", "request_changes")
	codex.Report.Findings = []model.Finding{blockingFinding("C1")}
	gemini := completedReview("gemini", "request_changes")
	gemini.Report.Findings = []model.Finding{blockingFinding("G1")}
	reviewers := []model.ReviewerResult{codex, completedReview("claude", "approve"), gemini}
	if candidates := BlockingCandidates(reviewers); len(candidates) != 0 {
		t.Fatalf("Gemini corroboration was not recognized: %#v", candidates)
	}
	decision := Evaluate("run", finalTarget(), reviewers, nil, []string{"blocker", "major"}, 2, time.Unix(1, 0))
	if decision.State != model.StateChangesRequested || len(decision.Findings) != 1 || !slices.Equal(decision.Findings[0].Reviewers, []string{"codex", "gemini"}) {
		t.Fatalf("Gemini corroborated consensus = %#v", decision)
	}
}

func TestEvaluateCountsApprovedNonBlockingFindings(t *testing.T) {
	review := completedReview("codex", "approve")
	review.Report.Findings = []model.Finding{
		{ID: "M1", Severity: "minor", File: "alpha.go", Line: 1, Claim: "alpha diagnostic lacks context"},
		{ID: "M2", Severity: "minor", File: "beta.go", Line: 2, Claim: "beta retry is unnecessarily noisy"},
		{ID: "M3", Severity: "minor", File: "gamma.go", Line: 3, Claim: "gamma error omits the operation"},
		{ID: "N1", Severity: "note", File: "delta.go", Line: 4, Claim: "delta name could be clearer"},
		{ID: "N2", Severity: "note", File: "epsilon.go", Line: 5, Claim: "epsilon comment is stale"},
	}
	decision := Evaluate("run", finalTarget(), []model.ReviewerResult{review}, nil, []string{"blocker", "major"}, 1, time.Unix(1, 0))
	if decision.State != model.StateApproved || decision.BlockingFindings != 0 || decision.NonBlockingFindings != 5 {
		t.Fatalf("decision finding summary = state=%s blocking=%d non-blocking=%d; want approved, 0, 5",
			decision.State, decision.BlockingFindings, decision.NonBlockingFindings)
	}
}

func TestEvaluateFindingCountsHonorConfiguredBlockingSeverities(t *testing.T) {
	review := completedReview("codex", "approve")
	review.Report.Findings = []model.Finding{
		{ID: "M1", Severity: "minor", File: "alpha.go", Line: 1, Claim: "alpha diagnostic lacks context"},
		{ID: "N1", Severity: "note", File: "beta.go", Line: 2, Claim: "beta name could be clearer"},
	}
	decision := Evaluate("run", finalTarget(), []model.ReviewerResult{review}, nil, []string{"blocker", "major", "minor"}, 1, time.Unix(1, 0))
	if decision.BlockingFindings != 1 || decision.NonBlockingFindings != 1 {
		t.Fatalf("decision finding counts = blocking=%d non-blocking=%d; want 1, 1",
			decision.BlockingFindings, decision.NonBlockingFindings)
	}
}

func TestEvaluateDeduplicatesSemanticReviewFindings(t *testing.T) {
	tests := []struct {
		name, file, left, right string
		line                    int
	}{
		{
			name: "scheduled workflow namespace binding", file: "backend/src/apiserver/server/run_server.go", line: 757,
			left:  "The new destination-namespace rule does not close the scheduled-workflow confused-deputy path: destinationNamespace is derived from the attacker-controlled experiment ID rather than the ScheduledWorkflow namespace.",
			right: "The confused-deputy protection compares the referenced pipeline only with the requested destination namespace, without binding either value to the namespace of the ScheduledWorkflow.",
		},
		{
			name: "vacuous deletion assertion", file: "backend/src/apiserver/resource/resource_manager_test.go", line: 4373,
			left:  "The workflow still exists assertion is vacuous because the fake Delete never removes the entry.",
			right: "The test does not verify that the workflow was left undeleted; its post-condition passes even if a delete was issued.",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			first := completedReview("codex", "approve")
			first.Report.Findings = []model.Finding{{ID: "C", Severity: "minor", File: test.file, Line: test.line, Claim: test.left}}
			second := completedReview("claude", "approve")
			second.Report.Findings = []model.Finding{{ID: "A", Severity: "minor", File: test.file, Line: test.line + 1, Claim: test.right}}
			decision := Evaluate("run", finalTarget(), []model.ReviewerResult{first, second}, nil, []string{"blocker", "major"}, 2, time.Unix(1, 0))
			if len(decision.Findings) != 1 {
				t.Fatalf("findings were not merged: %#v", decision.Findings)
			}
		})
	}
}

func TestEvaluateKeepsDifferentDefectsAtSameLine(t *testing.T) {
	first := completedReview("codex", "approve")
	first.Report.Findings = []model.Finding{{ID: "C", Severity: "minor", File: "server.go", Line: 100, Claim: "The cache write races with concurrent readers and can panic."}}
	second := completedReview("claude", "approve")
	second.Report.Findings = []model.Finding{{ID: "A", Severity: "minor", File: "server.go", Line: 100, Claim: "The returned authorization error exposes the tenant namespace."}}
	decision := Evaluate("run", finalTarget(), []model.ReviewerResult{first, second}, nil, []string{"blocker", "major"}, 2, time.Unix(1, 0))
	if len(decision.Findings) != 2 {
		t.Fatalf("different defects were merged: %#v", decision.Findings)
	}
}

func TestEvaluateQualifiesApprovalWithNonBlockingFindings(t *testing.T) {
	codex := completedReview("codex", "approve")
	codex.Report.Findings = []model.Finding{{ID: "C", Severity: "minor", File: "app.go", Line: 5, Claim: "The diagnostic omits useful context."}}
	decision := Evaluate("run", finalTarget(), []model.ReviewerResult{codex, completedReview("claude", "approve")}, nil, []string{"blocker", "major"}, 2, time.Unix(1, 0))
	if decision.State != model.StateApproved || decision.OutcomeQualifier != "non_blocking_findings" {
		t.Fatalf("qualified approval = %#v", decision)
	}
}

func TestTargetedSecurityReviewIsRequiredButDoesNotInflateOrdinaryQuorum(t *testing.T) {
	security := completedReview("claude-security", "approve")
	security.EscalationCause = "security_sensitive"

	withoutOrdinaryQuorum := Evaluate(
		"run", finalTarget(), []model.ReviewerResult{completedReview("codex", "approve"), security},
		nil, []string{"blocker", "major"}, 2, time.Unix(1, 0),
	)
	if withoutOrdinaryQuorum.State != model.StateIncomplete || withoutOrdinaryQuorum.Reason != "approval quorum not met: got 1, need 2" {
		t.Fatalf("targeted approval satisfied ordinary quorum: %#v", withoutOrdinaryQuorum)
	}

	withOrdinaryQuorum := Evaluate(
		"run", finalTarget(), []model.ReviewerResult{completedReview("codex", "approve"), completedReview("claude", "approve"), security},
		nil, []string{"blocker", "major"}, 2, time.Unix(1, 0),
	)
	if withOrdinaryQuorum.State != model.StateApproved {
		t.Fatalf("required targeted review prevented valid ordinary quorum: %#v", withOrdinaryQuorum)
	}

	security.Status = "incomplete"
	security.Report = nil
	security.Error = "security review timed out"
	failClosed := Evaluate(
		"run", finalTarget(), []model.ReviewerResult{completedReview("codex", "approve"), completedReview("claude", "approve"), security},
		nil, []string{"blocker", "major"}, 2, time.Unix(1, 0),
	)
	if failClosed.State != model.StateIncomplete {
		t.Fatalf("incomplete targeted security review did not fail closed: %#v", failClosed)
	}
}

func TestDeferredTargetedReviewPreservesKnownChangesButBlocksLaterApproval(t *testing.T) {
	deferred := model.ReviewerResult{
		Reviewer: "claude-security", Status: "deferred", FailureKind: "outcome_fixed",
		Error: "ordinary findings already require changes", EscalationCause: "security_sensitive",
	}
	changes := completedReview("codex", "request_changes")
	changes.Report.Findings = []model.Finding{{ID: "major", Severity: "major", File: "app.go", Line: 1, Claim: "reachable defect"}}
	withKnownChanges := Evaluate(
		"run", finalTarget(), []model.ReviewerResult{changes, completedReview("claude", "approve"), deferred},
		nil, []string{"blocker", "major"}, 2, time.Unix(1, 0),
	)
	if withKnownChanges.State != model.StateChangesRequested || withKnownChanges.Reviewers["claude-security"] != "deferred" {
		t.Fatalf("deferred security review obscured known changes: %#v", withKnownChanges)
	}

	withoutChanges := Evaluate(
		"run", finalTarget(), []model.ReviewerResult{completedReview("codex", "approve"), completedReview("claude", "approve"), deferred},
		nil, []string{"blocker", "major"}, 2, time.Unix(1, 0),
	)
	if withoutChanges.State != model.StateIncomplete || !strings.Contains(withoutChanges.Reason, "deferred") {
		t.Fatalf("deferred required review allowed approval: %#v", withoutChanges)
	}
}

func TestEvaluateTreatsMinorAsBlockingWhenPolicyIncludesIt(t *testing.T) {
	codex := completedReview("codex", "approve")
	codex.Report.Findings = []model.Finding{{ID: "C", Severity: "minor", File: "app.go", Line: 5, Claim: "Missing validation"}}
	decision := Evaluate("run", finalTarget(), []model.ReviewerResult{codex, completedReview("claude", "approve")}, nil, []string{"blocker", "major", "minor"}, 2, time.Unix(1, 0))
	if decision.State != model.StateChangesRequested {
		t.Fatalf("strict minor decision = %#v", decision)
	}
}

func TestCrossExaminationCanDisproveUncorroboratedMajor(t *testing.T) {
	reporter := completedReview("codex", "request_changes")
	reporter.Report.Findings = []model.Finding{blockingFinding("C1")}
	reporter.Report.Findings[0].ChangeRelation = model.ChangeRegression
	reviewers := []model.ReviewerResult{reporter, completedReview("claude", "approve")}
	candidate := BlockingCandidates(reviewers)[0]
	examinations := []model.CrossExamination{{
		FindingID: candidate.ID, Reviewer: "claude-cross-examination", Status: "completed",
		Disposition: "disproved", OriginalSeverity: "major", EffectiveSeverity: "note", ChangeRelation: model.ChangeUncertain,
		Rationale: "the validated value is used instead", Reachability: &model.Reachability{
			Status: "not_demonstrated", Path: []string{"handler.go:20 rejects the value"}, Impact: "the alleged sink is never reached",
		},
	}}
	decision := EvaluateWithCrossExaminations("run", finalTarget(), reviewers, nil, []string{"blocker", "major"}, 2, examinations, time.Unix(1, 0))
	if decision.State != model.StateApproved || decision.OutcomeQualifier != "cross_examined" {
		t.Fatalf("cross-examined decision = %#v", decision)
	}
	if len(decision.Findings) != 0 || len(decision.RejectedFindings) != 1 || decision.RejectedFindings[0].Disposition != "disproved" {
		t.Fatalf("rejected findings = %#v, open = %#v", decision.RejectedFindings, decision.Findings)
	}
	if decision.RejectedFindings[0].ChangeRelation != model.ChangeUncertain || reporter.Report.Findings[0].ChangeRelation != model.ChangeRegression {
		t.Fatalf("disputed regression = %+v, original = %+v", decision.RejectedFindings[0], reporter.Report.Findings[0])
	}
}

func TestDisprovalReconcilesClassificationsWithoutEditingReports(t *testing.T) {
	reporter := completedReview("codex", "request_changes")
	claim := blockingFinding("F1")
	claim.Kind, claim.ChangeRelation = model.KindDefect, model.ChangeRegression
	reporter.Report.Findings = []model.Finding{claim}
	reviewers := []model.ReviewerResult{reporter, completedReview("claude", "approve")}
	for _, examiner := range []model.CrossExamination{
		{Kind: model.KindUncertain, ChangeRelation: model.ChangeUncertain},
		{Kind: model.KindPreference, ChangeRelation: model.ChangePreExisting},
		{Kind: model.KindDefect, ChangeRelation: model.ChangeRegression},
	} {
		examiner.FindingID = BlockingCandidates(reviewers)[0].ID
		examiner.Status, examiner.Disposition = "completed", "disproved"
		examiner.Reachability = &model.Reachability{Status: model.ReachabilityNotDemonstrated}
		decision := EvaluateWithCrossExaminations("run", finalTarget(), reviewers, nil, []string{"major"}, 2, []model.CrossExamination{examiner}, time.Now())
		if len(decision.RejectedFindings) != 1 || decision.RejectedFindings[0].Kind != model.KindUncertain ||
			decision.RejectedFindings[0].ChangeRelation != model.ChangeUncertain || reporter.Report.Findings[0] != claim {
			t.Fatalf("disproval = %+v, original = %+v", decision.RejectedFindings, reporter.Report.Findings)
		}
	}
}

func TestDisprovalClearsEchoedClassifications(t *testing.T) {
	for _, labels := range []struct{ relation, kind string }{
		{model.ChangeRegression, model.KindDefect},
		{model.ChangePreExisting, model.KindPreference},
	} {
		findings := []model.ConsolidatedFinding{{ID: "F1", ChangeRelation: labels.relation, Kind: labels.kind}}
		exams := []model.CrossExamination{{FindingID: "F1", Status: "completed", Disposition: "disproved", ChangeRelation: labels.relation, Kind: labels.kind}}
		_, rejected, _ := applyCrossExaminations(findings, exams, false)
		if len(rejected) != 1 || rejected[0].ChangeRelation != model.ChangeUncertain || rejected[0].Kind != model.KindUncertain ||
			findings[0].ChangeRelation != labels.relation || exams[0].ChangeRelation != labels.relation ||
			findings[0].Kind != labels.kind || exams[0].Kind != labels.kind {
			t.Fatalf("disproved %+v = %+v, original = %+v, examination = %+v", labels, rejected, findings, exams)
		}
	}
}

func TestCrossExaminationDemotionRespectsBlockingPolicy(t *testing.T) {
	reporter := completedReview("codex", "request_changes")
	reporter.Report.Findings = []model.Finding{blockingFinding("C1")}
	reviewers := []model.ReviewerResult{reporter, completedReview("claude", "approve")}
	candidate := BlockingCandidates(reviewers)[0]
	examinations := []model.CrossExamination{{
		FindingID: candidate.ID, Reviewer: "claude-cross-examination", Status: "completed",
		Disposition: "demoted", OriginalSeverity: "major", EffectiveSeverity: "minor",
		Rationale: "the behavior is reachable but has only diagnostic impact",
	}}

	standard := EvaluateWithCrossExaminations("run", finalTarget(), reviewers, nil, []string{"blocker", "major"}, 2, examinations, time.Unix(1, 0))
	if standard.State != model.StateApproved || len(standard.Findings) != 1 || standard.Findings[0].Severity != "minor" {
		t.Fatalf("standard demotion decision = %#v", standard)
	}
	strict := EvaluateWithCrossExaminations("run", finalTarget(), reviewers, nil, []string{"blocker", "major", "minor"}, 2, examinations, time.Unix(1, 0))
	if strict.State != model.StateChangesRequested {
		t.Fatalf("strict demotion decision = %#v", strict)
	}
}

func TestCrossExaminationClassificationsRequireAgreement(t *testing.T) {
	original := model.ConsolidatedFinding{ID: "issue", Severity: "major", Kind: model.KindDefect, ChangeRelation: model.ChangeRegression}
	for _, tc := range []struct{ disposition, severity, kind, relation, wantKind, wantRelation string }{
		{"demoted", "minor", model.KindDefect, model.ChangePreExisting, model.KindDefect, model.ChangeUncertain},
		{"confirmed", "major", model.KindUncertain, model.ChangeRegression, model.KindUncertain, model.ChangeRegression},
		{"confirmed", "major", "", "", model.KindUncertain, model.ChangeUncertain},
	} {
		examination := model.CrossExamination{
			FindingID: original.ID, Status: "completed", Reviewer: "claude-cross-examination",
			Disposition: tc.disposition, EffectiveSeverity: tc.severity, Kind: tc.kind, ChangeRelation: tc.relation,
		}
		open, _, incomplete := applyCrossExaminations([]model.ConsolidatedFinding{original}, []model.CrossExamination{examination}, false)
		if incomplete || len(open) != 1 || open[0].Kind != tc.wantKind || open[0].ChangeRelation != tc.wantRelation {
			t.Fatalf("examiner %+v produced %+v", examination, open)
		}
	}
}

func TestCarriedLegacyFindingGetsLabelsOnlyInNewConsensus(t *testing.T) {
	old := []model.ConsolidatedFinding{{ID: "legacy", Severity: "minor"}}
	merged := mergeCarriedFindings(nil, old)
	if len(merged) != 1 || merged[0].Kind != model.KindUncertain || merged[0].ChangeRelation != model.ChangeUncertain {
		t.Fatalf("missing classification defaults: %+v", merged)
	}
	if old[0].Kind != "" || old[0].ChangeRelation != "" {
		t.Fatalf("changed legacy finding: %+v", old)
	}
}

func TestCrossExaminationConfirmedOrIncompleteFailsClosed(t *testing.T) {
	reporter := completedReview("codex", "request_changes")
	reporter.Report.Findings = []model.Finding{blockingFinding("C1")}
	reviewers := []model.ReviewerResult{reporter, completedReview("claude", "approve")}
	candidate := BlockingCandidates(reviewers)[0]

	confirmed := []model.CrossExamination{{
		FindingID: candidate.ID, Reviewer: "claude-cross-examination", Status: "completed",
		Disposition: "confirmed", OriginalSeverity: "major", EffectiveSeverity: "major",
		Reachability: blockingFinding("cross").Reachability,
	}}
	decision := EvaluateWithCrossExaminations("run", finalTarget(), reviewers, nil, []string{"blocker", "major"}, 2, confirmed, time.Unix(1, 0))
	if decision.State != model.StateChangesRequested {
		t.Fatalf("confirmed decision = %#v", decision)
	}

	incomplete := []model.CrossExamination{{
		FindingID: candidate.ID, Reviewer: "claude-cross-examination", Status: "incomplete",
		OriginalSeverity: "major", Error: "cross-examiner timed out",
	}}
	decision = EvaluateWithCrossExaminations("run", finalTarget(), reviewers, nil, []string{"blocker", "major"}, 2, incomplete, time.Unix(1, 0))
	if decision.State != model.StateIncomplete {
		t.Fatalf("incomplete cross-examination decision = %#v", decision)
	}
}

func TestBlockingCandidatesExcludesCorroboratedFindings(t *testing.T) {
	codex := completedReview("codex", "request_changes")
	codex.Report.Findings = []model.Finding{blockingFinding("C1")}
	claude := completedReview("claude", "request_changes")
	claudeFinding := blockingFinding("A1")
	claudeFinding.Line = codex.Report.Findings[0].Line + 1
	claude.Report.Findings = []model.Finding{claudeFinding}
	if candidates := BlockingCandidates([]model.ReviewerResult{codex, claude}); len(candidates) != 0 {
		t.Fatalf("corroborated finding was selected for cross-examination: %#v", candidates)
	}
}

func TestBlockingCandidatesExcludeTargetedSecurityFindings(t *testing.T) {
	security := completedReview("claude-security", "request_changes")
	security.EscalationCause = "security_sensitive"
	security.Report.Findings = []model.Finding{blockingFinding("SEC-1")}

	if candidates := BlockingCandidates([]model.ReviewerResult{security}); len(candidates) != 0 {
		t.Fatalf("targeted Fable finding triggered a redundant Fable cross-examination: %#v", candidates)
	}
	decision := Evaluate(
		"run", finalTarget(), []model.ReviewerResult{completedReview("codex", "approve"), completedReview("claude", "approve"), security},
		nil, []string{"blocker", "major"}, 2, time.Unix(1, 0),
	)
	if decision.State != model.StateChangesRequested || decision.OpenFindings["major"] != 1 {
		t.Fatalf("targeted security finding did not block directly: %#v", decision)
	}
}

func TestBlockingCandidatesDeduplicatesParaphrasedFindingsAcrossSeverityAndLocations(t *testing.T) {
	codex := completedReview("codex", "request_changes")
	codex.Report.Findings = []model.Finding{{
		ID: "CORA-001", Severity: "major", Confidence: 0.99,
		File: "backend/src/apiserver/resource/resource_manager.go", Line: 2242,
		Claim:        "A V2 run remains permanently nonterminal if its Workflow disappears before the first successful workflow report.",
		Evidence:     "CreateRun stores a V2 Workflow only in PipelineRuntimeManifest, leaving WorkflowRuntimeManifest empty. A terminal report after deletion reaches validateStoredWorkflowReportIdentity, which rejects the empty manifest before UpdateRun can persist the terminal state.",
		SuggestedFix: "Validate against PipelineRuntimeManifest when WorkflowRuntimeManifest is empty.",
		Reachability: &model.Reachability{
			Status:  "demonstrated",
			Trigger: "A terminal snapshot of a V2 run arrives after its Workflow was deleted and before an earlier report succeeded.",
			Path: []string{
				"CreateRun writes PipelineRuntimeManifest but leaves WorkflowRuntimeManifest empty",
				"validateStoredWorkflowReportIdentity rejects the empty stored manifest",
			},
			Impact: "The run remains nonterminal and the persistence agent retries forever.",
		},
	}}
	claude := completedReview("claude", "approve")
	claude.Report.Findings = []model.Finding{{
		ID: "v2-stored-manifest-fallback", Severity: "minor", Confidence: 0.75,
		File: "backend/src/apiserver/resource/resource_manager.go", Line: 1810,
		Claim:        "The stored-identity fallback for finalizing a run whose workflow was deleted can never succeed for a V2 run that had no prior successful report, because WorkflowRuntimeManifest is empty; the run stays non-terminal while the persistence agent retries forever.",
		Evidence:     "Only V1 creation sets WorkflowRuntimeManifest. The terminal-report fallback calls validateStoredWorkflowReportIdentity, which returns an internal error for the empty manifest before the run update.",
		SuggestedFix: "When WorkflowRuntimeManifest is empty, fall back to the V2 PipelineRuntimeManifest.",
		Reachability: &model.Reachability{
			Status:  "demonstrated",
			Trigger: "A V2 workflow is deleted before the persistence agent completes a successful report.",
			Path: []string{
				"terminal report enters the stored identity fallback",
				"validateStoredWorkflowReportIdentity finds an empty WorkflowRuntimeManifest",
			},
			Impact: "The run cannot be finalized and its report is retried indefinitely.",
		},
	}}

	reviewers := []model.ReviewerResult{codex, claude}
	if candidates := BlockingCandidates(reviewers); len(candidates) != 0 {
		t.Fatalf("semantically corroborated finding was selected for cross-examination: %#v", candidates)
	}
	decision := Evaluate("run", finalTarget(), reviewers, nil, []string{"blocker", "major"}, 2, time.Unix(1, 0))
	if len(decision.Findings) != 1 || len(decision.Findings[0].Reviewers) != 2 || decision.Findings[0].Severity != "major" {
		t.Fatalf("paraphrased findings were not consolidated: %#v", decision.Findings)
	}
}

func TestBlockingCandidatesKeepsUnrelatedDistantFindingsSeparate(t *testing.T) {
	codex := completedReview("codex", "request_changes")
	codex.Report.Findings = []model.Finding{{
		ID: "race", Severity: "major", File: "server.go", Line: 100,
		Claim:    "Concurrent cache writes race with readers and can panic the server.",
		Evidence: "The request handler mutates a shared map without synchronization.",
	}}
	claude := completedReview("claude", "request_changes")
	claude.Report.Findings = []model.Finding{{
		ID: "auth", Severity: "major", File: "server.go", Line: 500,
		Claim:    "The download handler skips tenant authorization and exposes private data.",
		Evidence: "The handler reads an object using an unscoped user-provided identifier.",
	}}

	candidates := BlockingCandidates([]model.ReviewerResult{codex, claude})
	if len(candidates) != 2 {
		t.Fatalf("unrelated distant findings were merged: %#v", candidates)
	}
}

func TestConsolidationPreservesMajorReachabilityWhenMinorHasHigherConfidence(t *testing.T) {
	major := completedReview("codex", "request_changes")
	major.Report.Findings = []model.Finding{{
		ID: "major", Severity: "major", Confidence: 0.8, File: "server.go", Line: 100,
		Claim: "Untrusted input reaches the command runner.", Evidence: "The handler forwards request.Command without validation.",
		Reachability: &model.Reachability{
			Status: "demonstrated", Trigger: "A caller controls request.Command",
			Path: []string{"handler reads request.Command", "runner executes the value"}, Impact: "arbitrary command execution",
		},
	}}
	minor := completedReview("claude", "approve")
	minor.Report.Findings = []model.Finding{{
		ID: "minor", Severity: "minor", Confidence: 0.95, File: "server.go", Line: 101,
		Claim: "The request command reaches the runner without validation.", Evidence: "The handler forwards request.Command directly.",
	}}

	decision := Evaluate("run", finalTarget(), []model.ReviewerResult{minor, major}, nil, []string{"blocker", "major"}, 2, time.Unix(1, 0))
	if len(decision.Findings) != 1 {
		t.Fatalf("consolidated findings = %#v", decision.Findings)
	}
	finding := decision.Findings[0]
	if finding.Severity != "major" || finding.Reachability == nil || finding.Reachability.Status != "demonstrated" || finding.Claim != major.Report.Findings[0].Claim {
		t.Fatalf("major representation was lost to higher-confidence minor: %#v", finding)
	}
}

func TestBlockingCandidatesWithCarriedAllowsExplicitHistoricalResolution(t *testing.T) {
	carried := model.ConsolidatedFinding{
		ID: "prior-race", Severity: "major", File: "scheduler.go", Line: 80,
		Claim:     "Recurring runs can overlap before the previous state update.",
		Reviewers: []string{"codex"}, CarriedFromRunIDs: []string{"run-prior"},
	}
	approvals := []model.ReviewerResult{completedReview("codex", "approve"), completedReview("claude", "approve")}
	candidates := BlockingCandidatesWithCarried(approvals, []model.ConsolidatedFinding{carried})
	if len(candidates) != 1 || candidates[0].ID != carried.ID {
		t.Fatalf("sole-reviewer carried candidate = %#v", candidates)
	}
	carried.Reviewers = []string{"claude", "codex"}
	if candidates := BlockingCandidatesWithCarried(approvals, []model.ConsolidatedFinding{carried}); len(candidates) != 0 {
		t.Fatalf("historically corroborated finding was selected again: %#v", candidates)
	}
}

func TestEvaluateRetainsPartialReportEvidenceAndFailsClosed(t *testing.T) {
	partial := model.ReviewerResult{
		Reviewer: "claude", Status: "partial", Error: "max turns",
		Report: &model.ReviewReport{
			Verdict: "abstain", ContextComplete: false,
			Findings:      []model.Finding{{ID: "A", Severity: "minor", File: "app.go", Line: 5, Claim: "Possible resource leak"}},
			ResidualRisks: []string{"auth.go was not reviewed"},
		},
	}
	decision := Evaluate("run", finalTarget(), []model.ReviewerResult{completedReview("codex", "approve"), partial}, nil, []string{"blocker", "major"}, 2, time.Unix(1, 0))
	if decision.State != model.StateIncomplete || decision.Reviewers["claude"] != "partial" || len(decision.Findings) != 1 || len(decision.ResidualRisks) != 1 {
		t.Fatalf("partial report was not retained fail-closed: %#v", decision)
	}
	if decision.ReviewerErrors["claude"] != "max turns" {
		t.Fatalf("partial reviewer error = %#v", decision.ReviewerErrors)
	}
}

func TestEvaluateCarriesUnresolvedFindingAcrossSameDiff(t *testing.T) {
	carried := model.ConsolidatedFinding{
		ID: "prior-race", Severity: "major", Confidence: 0.95, File: "scheduler.go", Line: 80,
		Claim:     "Recurring runs can overlap before the prior execution becomes visible.",
		Evidence:  []string{"The next tick reads stale state before the prior write commits."},
		Reviewers: []string{"codex"}, SourceIDs: []string{"C1"}, CarriedFromRunIDs: []string{"run-prior"},
	}
	decision := EvaluateWithCarriedFindings(
		"run", finalTarget(), []model.ReviewerResult{completedReview("codex", "approve"), completedReview("claude", "approve")},
		nil, []string{"blocker", "major"}, 2, nil, []model.ConsolidatedFinding{carried}, time.Unix(1, 0),
	)
	if decision.State != model.StateChangesRequested || len(decision.Findings) != 1 || decision.Findings[0].ID != carried.ID {
		t.Fatalf("carried finding decision = %#v", decision)
	}
}

func TestEvaluateMergesCurrentAndCarriedEquivalentFinding(t *testing.T) {
	current := completedReview("claude", "request_changes")
	current.Report.Findings = []model.Finding{{
		ID: "current", Severity: "major", Confidence: 0.8, File: "scheduler.go", Line: 81,
		Claim:    "The next recurring execution races the previous run's state update.",
		Evidence: "The scheduler reads the stale running marker.",
	}}
	carried := model.ConsolidatedFinding{
		ID: "prior", Severity: "major", Confidence: 0.95, File: "scheduler.go", Line: 80,
		Claim:     "Recurring runs can overlap before the previous state update.",
		Evidence:  []string{"The prior execution has not committed its running marker."},
		Reviewers: []string{"codex"}, CarriedFromRunIDs: []string{"run-prior"},
	}
	decision := EvaluateWithCarriedFindings(
		"run", finalTarget(), []model.ReviewerResult{completedReview("codex", "approve"), current},
		nil, []string{"blocker", "major"}, 2, nil, []model.ConsolidatedFinding{carried}, time.Unix(1, 0),
	)
	if len(decision.Findings) != 1 || len(decision.Findings[0].CarriedFromRunIDs) != 1 || len(decision.Findings[0].Reviewers) != 2 || len(decision.Findings[0].HistoricalFindingIDs) != 1 || decision.Findings[0].HistoricalFindingIDs[0] != carried.ID {
		t.Fatalf("current and carried findings were not merged: %#v", decision.Findings)
	}
}

func TestCarryForwardFindingsExcludePartialSeverityPromotion(t *testing.T) {
	completed := completedReview("codex", "approve")
	completed.Report.Findings = []model.Finding{{
		ID: "minor", Severity: "minor", Confidence: 0.8, File: "app.go", Line: 12,
		Claim: "The retry path can duplicate a harmless log entry.", Evidence: "Both retry branches emit the same log line.", SuggestedFix: "Deduplicate the log call.",
	}}
	partial := model.ReviewerResult{
		Reviewer: "claude", Status: "partial", Error: "review timed out",
		Report: &model.ReviewReport{
			SchemaVersion: model.SchemaVersion, Verdict: "abstain", ContextComplete: false,
			Findings: []model.Finding{{
				ID: "checkpoint-major", Severity: "major", Confidence: 0.99, File: "app.go", Line: 13,
				Claim: "The retry path can duplicate a harmless log entry.", Evidence: "Both retry branches emit the same log line.", SuggestedFix: "Deduplicate the log call.",
				Reachability: &model.Reachability{Status: "demonstrated", Trigger: "a retry occurs", Path: []string{"both retry branches log"}, Impact: "a duplicate log entry"},
			}},
		},
	}

	decision := Evaluate("run", finalTarget(), []model.ReviewerResult{completed, partial}, nil, []string{"blocker", "major"}, 2, time.Unix(1, 0))
	if decision.State != model.StateIncomplete || len(decision.Findings) != 1 || decision.Findings[0].Severity != "major" {
		t.Fatalf("current fail-closed decision = %#v", decision)
	}
	if len(decision.CarryForwardFindings) != 1 || decision.CarryForwardFindings[0].Severity != "minor" || !slices.Equal(decision.CarryForwardFindings[0].Reviewers, []string{"codex"}) {
		t.Fatalf("partial severity was promoted into durable history: %#v", decision.CarryForwardFindings)
	}
}

func TestCarryForwardFindingsExcludeCompletedAbstentionEvidence(t *testing.T) {
	abstained := model.ReviewerResult{
		Reviewer: "claude", Status: "completed",
		Report: &model.ReviewReport{
			SchemaVersion: model.SchemaVersion, Verdict: "abstain", ContextComplete: false,
			Findings: []model.Finding{{
				ID: "checkpoint-only", Severity: "minor", Confidence: 0.9, File: "app.go", Line: 12,
				Claim: "A recovery checkpoint reported a possible leak.", Evidence: "The checkpoint names the error path.", SuggestedFix: "Close the resource.",
			}},
		},
	}

	decision := Evaluate("run", finalTarget(), []model.ReviewerResult{completedReview("codex", "approve"), abstained}, nil, []string{"blocker", "major"}, 2, time.Unix(1, 0))
	if decision.State != model.StateIncomplete || len(decision.Findings) != 1 {
		t.Fatalf("abstention evidence was not retained in the current decision: %#v", decision)
	}
	if len(decision.CarryForwardFindings) != 0 {
		t.Fatalf("abstention evidence became durable review history: %#v", decision.CarryForwardFindings)
	}
}

func TestIncompleteCrossExaminationPreservesOriginalReachability(t *testing.T) {
	review := completedReview("codex", "request_changes")
	originalReachability := &model.Reachability{
		Status: "demonstrated", Trigger: "an attacker submits input", Path: []string{"handler", "sink"}, Impact: "command execution",
	}
	review.Report.Findings = []model.Finding{{
		ID: "command", Severity: "major", Confidence: 0.95, File: "app.go", Line: 20,
		Claim: "Untrusted input reaches a command sink.", Evidence: "The handler forwards the value.", SuggestedFix: "Validate the value.", Reachability: originalReachability,
	}}
	candidate := BlockingCandidates([]model.ReviewerResult{review})[0]
	decision := EvaluateWithCrossExaminations(
		"run", finalTarget(), []model.ReviewerResult{review, completedReview("claude", "approve")}, nil,
		[]string{"blocker", "major"}, 2,
		[]model.CrossExamination{{FindingID: candidate.ID, Reviewer: "claude-cross-examination", Status: "incomplete", Error: "timeout"}},
		time.Unix(1, 0),
	)
	if decision.State != model.StateIncomplete || len(decision.Findings) != 1 || decision.Findings[0].Reachability == nil || decision.Findings[0].Reachability.Status != "demonstrated" {
		t.Fatalf("incomplete cross-examination erased original reachability: %#v", decision)
	}
}

func completedReview(name, reportVerdict string) model.ReviewerResult {
	return model.ReviewerResult{
		Reviewer: name,
		Status:   "completed",
		Report: &model.ReviewReport{
			SchemaVersion:   model.SchemaVersion,
			Verdict:         reportVerdict,
			ContextComplete: true,
		},
	}
}

func blockingFinding(id string) model.Finding {
	return model.Finding{
		ID: id, Severity: "major", Confidence: 0.95, File: "handler.go", Line: 20,
		Claim: "Untrusted command input reaches process execution", Evidence: "handler passes command into runner", SuggestedFix: "validate the command",
		Reachability: &model.Reachability{
			Status: "demonstrated", Trigger: "an authenticated request provides command input",
			Path:   []string{"handler.go:20 accepts input", "runner.go:45 invokes the process"},
			Impact: "attacker-selected input is executed", Preconditions: []string{"the runner is enabled"},
		},
	}
}

func finalTarget() model.Target {
	return model.Target{BaseSHA: "base", HeadSHA: "head", DiffHash: "diff", Finalizable: true}
}

func TestNewDecisionLabelsUnmatchedLegacyFindings(t *testing.T) {
	carried := []model.ConsolidatedFinding{{ID: "prior", Severity: "minor"}}
	decision := EvaluateWithCarriedFindings("run", finalTarget(), []model.ReviewerResult{completedReview("codex", "approve")},
		nil, []string{"major"}, 1, nil, carried, time.Now())
	contents, err := json.Marshal(decision)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(contents), `"change_relation":"uncertain"`) != 2 || carried[0].ChangeRelation != "" {
		t.Fatalf("new decision or historical finding lost its expected attribution: %s, %+v", contents, carried)
	}
}

func TestChangeRelationNeedsAgreementAndPreservesApprovalPolicy(t *testing.T) {
	for _, tc := range []struct{ first, second, want string }{
		{"regression", "regression", "regression"},
		{"pre_existing", "pre_existing", "pre_existing"},
		{"regression", "pre_existing", "uncertain"},
		{"uncertain", "regression", "uncertain"},
		{"", "", "uncertain"},
	} {
		first, second := completedReview("codex", "approve"), completedReview("claude", "approve")
		a, b := blockingFinding("A"), blockingFinding("B")
		a.ChangeRelation, b.ChangeRelation = tc.first, tc.second
		a.Confidence, b.Confidence = .99, .55
		first.Report.Findings, second.Report.Findings = []model.Finding{a}, []model.Finding{b}
		decision := Evaluate("run", finalTarget(), []model.ReviewerResult{first, second}, nil, []string{"blocker", "major"}, 2, time.Now())
		if decision.State != model.StateChangesRequested || len(decision.Findings) != 1 || decision.Findings[0].ChangeRelation != tc.want {
			t.Fatalf("%+v: got %+v", tc, decision)
		}
		carried := mergeCarriedFindings(consolidateFindings([]findingWithReviewer{{"codex", a}}), consolidateFindings([]findingWithReviewer{{"claude", b}}))
		if len(carried) != 1 || carried[0].ChangeRelation != tc.want {
			t.Fatalf("%+v: carried = %+v", tc, carried)
		}
	}
}

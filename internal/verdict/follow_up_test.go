package verdict

import (
	"testing"

	"github.com/herikwebb/cora/internal/model"
)

func TestFollowUpResolutionRequiresExplicitCompleteAgreement(t *testing.T) {
	prior := &model.FollowUpContext{RunID: "before", Findings: []model.ConsolidatedFinding{{ID: "old", File: "a", Claim: "old issue"}}}
	resolved := func(name string) model.ReviewerResult {
		return model.ReviewerResult{Reviewer: name, Status: "completed", Report: &model.ReviewReport{
			Verdict: "approve", ContextComplete: true, Reassessments: []model.Reassessment{{FindingID: "old", Status: "resolved", Evidence: "Guard added"}},
		}}
	}
	for name, mutate := range map[string]func(*model.ReviewerResult){
		"missing":    func(r *model.ReviewerResult) { r.Report = nil },
		"partial":    func(r *model.ReviewerResult) { r.Status = "partial" },
		"incomplete": func(r *model.ReviewerResult) { r.Report.ContextComplete = false },
		"abstaining": func(r *model.ReviewerResult) { r.Report.Verdict = "abstain" },
		"silent":     func(r *model.ReviewerResult) { r.Report.Reassessments = nil },
		"uncertain":  func(r *model.ReviewerResult) { r.Report.Reassessments[0].Status = "uncertain" },
		"irrelevant": func(r *model.ReviewerResult) { r.Report.Reassessments[0].FindingID = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			reviewers := []model.ReviewerResult{resolved("claude"), resolved("codex")}
			mutate(&reviewers[0])
			report := CompareFollowUp(prior, nil, reviewers)
			if len(report.Resolved) > 0 || len(report.Unverified) != 1 {
				t.Fatalf("comparison = %#v", report)
			}
		})
	}
	reviewers := []model.ReviewerResult{resolved("claude"), resolved("codex")}
	if report := CompareFollowUp(prior, nil, reviewers); len(report.Resolved) != 1 || len(report.Resolved[0].Assessments) != 2 {
		t.Fatalf("comparison = %#v", report)
	}
}

func TestFollowUpFreshDefectWinsOverAcceptedChoiceAndResolution(t *testing.T) {
	prior := &model.FollowUpContext{RunID: "before", Findings: []model.ConsolidatedFinding{
		{ID: "old", File: "a", Claim: "old issue"},
		{ID: "moved", File: "b", Line: 5, Claim: "same claim"},
	}, AcceptedDesigns: []model.DesignDecision{{FindingID: "old", Reason: "Operator choice"}}}
	current := []model.ConsolidatedFinding{
		{ID: "different-id", SourceIDs: []string{"old"}, File: "renamed", Claim: "new wording", Severity: "major"},
		{ID: "other", File: "b", Line: 240, Claim: "Same claim"},
		{ID: "new", File: "b", Line: 5, Claim: "a distinct defect"},
	}
	reviewers := []model.ReviewerResult{{
		Reviewer: "codex", Status: "completed", Report: &model.ReviewReport{
			Verdict: "approve", ContextComplete: true, Reassessments: []model.Reassessment{
				{FindingID: "old", Status: "resolved", Evidence: "Guard added"},
				{FindingID: "moved", Status: "resolved", Evidence: "Path removed"},
			},
		},
	}}
	report := CompareFollowUp(prior, current, reviewers)
	if len(report.Unresolved) != 2 || report.Unresolved[0].CurrentID != "different-id" || report.Unresolved[1].CurrentID != "other" ||
		len(report.New) != 1 || report.New[0].ID != "new" || len(report.AcceptedDesigns) != 1 || len(report.Resolved) > 0 || current[0].Severity != "major" {
		t.Fatalf("comparison = %#v", report)
	}
}

func TestDesignRationaleDoesNotRetireADemonstratedDefect(t *testing.T) {
	prior := &model.FollowUpContext{
		Findings:        []model.ConsolidatedFinding{{ID: "defect", Kind: model.KindDefect}},
		AcceptedDesigns: []model.DesignDecision{{FindingID: "defect", Reason: "Keep the API contract"}},
	}
	report := CompareFollowUp(prior, nil, []model.ReviewerResult{completedReview("codex", "approve")})
	if len(report.Unverified) != 1 || len(report.AcceptedDesigns) != 1 || len(report.Resolved) > 0 {
		t.Fatalf("unverified defect disappeared: %+v", report)
	}
}

func TestConflictingFindingKindsRemainUncertain(t *testing.T) {
	a, b := blockingFinding("a"), blockingFinding("b")
	a.Kind, b.Kind = model.KindPreference, model.KindDefect
	a.Confidence, b.Confidence = .99, .55
	first, second := findingWithReviewer{"codex", a}, findingWithReviewer{"claude", b}
	one := consolidateFindings([]findingWithReviewer{first})
	two := consolidateFindings([]findingWithReviewer{second})
	if one[0].Kind != model.KindPreference || two[0].Kind != model.KindDefect {
		t.Fatalf("evidence type inferred from confidence: %+v, %+v", one, two)
	}
	for _, result := range [][]model.ConsolidatedFinding{
		consolidateFindings([]findingWithReviewer{first, second}),
		mergeCarriedFindings(one, two),
	} {
		if len(result) != 1 || result[0].Kind != model.KindUncertain {
			t.Fatalf("disputed classification = %+v", result)
		}
	}
}

package verdict

import (
	"slices"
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
	reviewers := []model.ReviewerResult{
		resolved("claude"), resolved("codex"),
		{Reviewer: "claude-security", Status: "deferred"},
		{Reviewer: "claude-escalation", Status: "incomplete"},
	}
	if report := CompareFollowUp(prior, nil, reviewers); len(report.Resolved) != 1 || len(report.Resolved[0].Assessments) != 2 {
		t.Fatalf("comparison = %#v", report)
	}
}

func TestUnlinkedReassessmentIsUncertainOnlyInComparison(t *testing.T) {
	prior := &model.FollowUpContext{Findings: []model.ConsolidatedFinding{{ID: "old", Claim: "Previous claim"}}}
	r := completedReview("codex", "request_changes")
	r.Report.Findings = []model.Finding{blockingFinding("F1")}
	r.Report.Reassessments = []model.Reassessment{{FindingID: "old", Status: "unresolved", Evidence: "Still reproducible"}}
	current := BlockingCandidates([]model.ReviewerResult{r})
	report := CompareFollowUp(prior, current, []model.ReviewerResult{r})
	if len(report.Unverified) != 1 || report.Unverified[0].Assessments["codex"].Status != "uncertain" ||
		len(report.New) != 1 || r.Report.Reassessments[0].Status != "unresolved" {
		t.Fatalf("comparison = %+v, original = %+v", report, r.Report)
	}
}

func TestFollowUpReservesExplicitLinksBeforeMatchingMovedClaims(t *testing.T) {
	prior := &model.FollowUpContext{Findings: []model.ConsolidatedFinding{
		{ID: "first", File: "app.go", Line: 10, Claim: "Missing timeout"},
		{ID: "second", File: "app.go", Line: 100, Claim: "Missing timeout"},
	}}
	reviewer := completedReview("codex", "approve")
	reviewer.Report.Reassessments = []model.Reassessment{{FindingID: "first", Status: "resolved", Evidence: "Timeout added at line 10"}}
	current := []model.ConsolidatedFinding{prior.Findings[1]}
	report := CompareFollowUp(prior, current, []model.ReviewerResult{reviewer})
	if len(report.Resolved) != 1 || report.Resolved[0].Previous.ID != "first" || len(report.Unresolved) != 1 || report.Unresolved[0].CurrentID != "second" {
		t.Fatalf("explicit match duplicated: %+v", report)
	}
	current[0].ID = "unknown"
	report = CompareFollowUp(prior, current, nil)
	if len(report.Unverified) != 2 || len(report.New) != 1 || len(report.Unresolved) != 0 {
		t.Fatalf("ambiguous claims linked: %+v", report)
	}
}

func TestFollowUpReservesOldLocationAfterExplicitMove(t *testing.T) {
	old := model.ConsolidatedFinding{ID: "old", File: "app.go", Line: 10, Claim: "Missing timeout"}
	moved, fresh := old, old
	moved.ID, moved.Line, moved.SourceIDs = "moved", 100, []string{"old"}
	fresh.SourceIDs = []string{"new"}
	for _, current := range [][]model.ConsolidatedFinding{{fresh, moved}, {moved, fresh}} {
		prior := &model.FollowUpContext{Findings: []model.ConsolidatedFinding{old}, AcceptedDesigns: []model.DesignDecision{{FindingID: "old"}}}
		report := CompareFollowUp(prior, current, nil)
		if len(report.Unresolved) != 1 || report.Unresolved[0].CurrentID != moved.ID || len(report.Unresolved[0].AdditionalCurrentIDs) != 0 ||
			len(report.New) != 1 || report.New[0].ID != fresh.ID {
			t.Fatalf("new issue linked to moved issue: %+v", report)
		}
		if report.AcceptedDesigns[0].AppliesTo(report.ComparisonID(fresh.ID)) || !report.AcceptedDesigns[0].AppliesTo(report.ComparisonID(moved.ID)) {
			t.Fatalf("design followed the old location: %+v", report)
		}
	}
}

func TestFollowUpExplicitLinkWinsOverReusedLocation(t *testing.T) {
	a := model.Finding{ID: "F1", File: "app.go", Line: 10, Claim: "Missing timeout", Severity: "minor"}
	b := a
	b.ID, b.Line = "F2", 100
	old := consolidateFindings([]findingWithReviewer{{"codex", a}, {"codex", b}})
	if len(old) != 2 {
		t.Fatalf("expected two separate findings: %+v", old)
	}
	b.ID, b.Line = old[1].ID, 10
	current := consolidateFindings([]findingWithReviewer{{"codex", b}})
	reviewer := completedReview("codex", "approve")
	reviewer.Report.Findings = []model.Finding{b}
	reviewer.Report.Reassessments = []model.Reassessment{
		{FindingID: old[0].ID, Status: "resolved", Evidence: "First timeout fixed"},
		{FindingID: old[1].ID, Status: "unresolved", Evidence: "Second timeout still missing"},
	}
	report := CompareFollowUp(&model.FollowUpContext{Findings: old}, current, []model.ReviewerResult{reviewer})
	if current[0].ID != old[0].ID || len(report.Resolved) != 1 || report.Resolved[0].Previous.ID != old[0].ID ||
		len(report.Unresolved) != 1 || report.Unresolved[0].Previous.ID != old[1].ID || len(report.New) != 0 {
		t.Fatalf("location collision: %+v", report)
	}
}

func TestFollowUpRevisitingPatchDoesNotReuseCarriedSourceLinks(t *testing.T) {
	read := model.Finding{ID: "read", File: "app.go", Line: 10, Claim: "Missing timeout", Severity: "minor"}
	write := read
	write.ID, write.Line = "write", 100
	prior := consolidateFindings([]findingWithReviewer{{"codex", read}, {"codex", write}})
	// The earlier patch moved the write timeout off line 10. A subsequent
	// patch introduced a distinct read timeout at that location.
	carried := prior[1]
	carried.CarriedFromRunIDs = []string{"earlier-patch"}
	carried.SourceIDs = []string{prior[0].ID}
	write.ID = prior[1].ID
	reviewer := completedReview("codex", "approve")
	reviewer.Report.Findings = []model.Finding{write}
	reviewer.Report.Reassessments = []model.Reassessment{
		{FindingID: prior[0].ID, Status: "resolved", Evidence: "Read timeout not present on this patch"},
		{FindingID: prior[1].ID, Status: "unresolved", Evidence: "Write is still unbounded"},
	}
	current := mergeCarriedFindings(consolidateFindings([]findingWithReviewer{{"codex", write}}), []model.ConsolidatedFinding{carried})
	report := CompareFollowUp(&model.FollowUpContext{Findings: prior}, current, []model.ReviewerResult{reviewer})
	if len(current) != 1 || !slices.Contains(current[0].SourceIDs, prior[0].ID) || !slices.Contains(current[0].SourceIDs, prior[1].ID) ||
		len(report.Resolved) != 1 || report.Resolved[0].Previous.ID != prior[0].ID ||
		len(report.Unresolved) != 1 || report.Unresolved[0].Previous.ID != prior[1].ID {
		t.Fatalf("carried links replaced current evidence: %+v, %+v", report, current)
	}
}

func TestFollowUpLinksEveryCurrentLocationOfAcceptedDesign(t *testing.T) {
	prior := &model.FollowUpContext{Findings: []model.ConsolidatedFinding{{ID: "old"}}, AcceptedDesigns: []model.DesignDecision{{FindingID: "old"}}}
	current := []model.ConsolidatedFinding{
		{ID: "a", File: "source.go", SourceIDs: []string{"old"}},
		{ID: "b", File: "sink.go", SourceIDs: []string{"old"}},
	}
	report := CompareFollowUp(prior, current, nil)
	if len(report.Unresolved) != 1 || report.Unresolved[0].CurrentID != "a" || len(report.Unresolved[0].AdditionalCurrentIDs) != 1 ||
		report.Unresolved[0].AdditionalCurrentIDs[0] != "b" || len(report.New) != 0 {
		t.Fatalf("missing explicit links: %+v", report)
	}
	if !report.AcceptedDesigns[0].AppliesTo("a") || !report.AcceptedDesigns[0].AppliesTo("b") || len(prior.AcceptedDesigns[0].LinkedIDs) != 0 {
		t.Fatalf("incorrect decision lineage: %+v", report.AcceptedDesigns)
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
		prior := &model.FollowUpContext{Findings: result, AcceptedDesigns: []model.DesignDecision{{FindingID: result[0].ID, Reason: "Preserve the contract"}}}
		if report := CompareFollowUp(prior, nil, nil); len(report.Unverified) != 1 {
			t.Fatalf("disputed defect lost after accepting a design rationale: %+v", report)
		}
	}
}

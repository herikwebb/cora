package verdict

import (
	"slices"
	"strings"

	"github.com/herikwebb/cora/internal/model"
)

// CompareFollowUp explains a fresh decision. The comparison never adds,
// retires or edits a finding used to evaluate that decision.
func CompareFollowUp(prior *model.FollowUpContext, current []model.ConsolidatedFinding, reviewers []model.ReviewerResult) *model.FollowUpReport {
	if prior == nil {
		return nil
	}
	report := &model.FollowUpReport{
		RunID: prior.RunID, AcceptedDesigns: append([]model.DesignDecision{}, prior.AcceptedDesigns...),
		Resolved: []model.FindingComparison{}, Unresolved: []model.FindingComparison{},
		Unverified: []model.FindingComparison{}, New: []model.ConsolidatedFinding{},
	}
	matched := make(map[string]bool)
	for _, old := range prior.Findings {
		entry := model.FindingComparison{Previous: old, Assessments: make(map[string]model.Reassessment)}
		allResolved := true
		for _, reviewer := range reviewers {
			// Targeted passes do not reassess the full history, even when
			// deferred or unable to complete.
			if isTargetedSecurityReviewer(reviewer) || reviewer.Reviewer == "claude-escalation" {
				continue
			}
			r := reviewer.Report
			if reviewer.Status != "completed" || r == nil || !r.ContextComplete || r.Verdict == "abstain" {
				allResolved = false
				continue
			}
			for _, item := range r.Reassessments {
				if item.FindingID == old.ID {
					// A provider may have used its own finding ID. Preserve
					// the report and qualify only the unlinked assessment.
					if item.Status == "unresolved" && !slices.ContainsFunc(r.Findings, func(f model.Finding) bool { return f.ID == item.FindingID }) {
						item.Status = "uncertain"
					}
					entry.Assessments[reviewer.Reviewer] = item
				}
			}
			item := entry.Assessments[reviewer.Reviewer]
			if item.Status != "resolved" || strings.TrimSpace(item.Evidence) == "" {
				allResolved = false
			}
		}
		entry.CurrentID = matchFollowUp(old, current)
		switch {
		case entry.CurrentID != "":
			matched[entry.CurrentID] = true
			report.Unresolved = append(report.Unresolved, entry)
		case slices.ContainsFunc(prior.AcceptedDesigns, func(d model.DesignDecision) bool { return d.FindingID == old.ID }):
			// A human choice has its own category and never proves a fix.
		case allResolved && len(entry.Assessments) > 0:
			report.Resolved = append(report.Resolved, entry)
		default:
			report.Unverified = append(report.Unverified, entry)
		}
	}
	for _, finding := range current {
		if !matched[finding.ID] {
			report.New = append(report.New, finding)
		}
	}
	return report
}

func matchFollowUp(old model.ConsolidatedFinding, current []model.ConsolidatedFinding) string {
	// A reviewer can preserve the previous CORA ID even across moves and
	// rewording. Local provider IDs such as "F1" can repeat across runs.
	var moved []string
	for _, f := range current {
		if f.ID == old.ID || slices.Contains(f.HistoricalFindingIDs, old.ID) || slices.Contains(f.SourceIDs, old.ID) {
			return f.ID
		}
		if f.File == old.File && normalizedText(f.Claim) == normalizedText(old.Claim) {
			moved = append(moved, f.ID)
		}
	}
	if len(moved) == 1 {
		return moved[0]
	}
	return ""
}

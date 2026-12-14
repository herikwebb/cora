package verdict

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
		ReassessmentHash: FollowUpReassessmentHash(reviewers),
		Resolved:         []model.FindingComparison{}, Unresolved: []model.FindingComparison{},
		Unverified: []model.FindingComparison{}, New: []model.ConsolidatedFinding{},
	}
	links, matched := matchFollowUp(prior.Findings, current)
	for _, old := range prior.Findings {
		assessments, allResolved := FollowUpAssessments(old.ID, reviewers)
		entry := model.FindingComparison{Previous: old, Assessments: assessments}
		ids := links[old.ID]
		switch {
		case len(ids) > 0:
			entry.CurrentID, entry.AdditionalCurrentIDs = ids[0], ids[1:]
			report.Unresolved = append(report.Unresolved, entry)
			for i, decision := range prior.AcceptedDesigns {
				if decision.AppliesTo(old.ID) {
					updated := &report.AcceptedDesigns[i]
					updated.LinkedIDs = slices.Clone(updated.LinkedIDs)
					for _, id := range ids {
						if !updated.AppliesTo(id) {
							updated.LinkedIDs = append(updated.LinkedIDs, id)
						}
					}
				}
			}
		case slices.ContainsFunc(prior.AcceptedDesigns, func(d model.DesignDecision) bool { return d.AppliesTo(old.ID) }):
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

// FollowUpReassessmentHash binds every reusable recheck, including evidence
// hidden by an accepted choice that another reviewer may reopen on retry.
func FollowUpReassessmentHash(reviewers []model.ReviewerResult) string {
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	for _, reviewer := range reviewers {
		r := reviewer.Report
		if isTargetedSecurityReviewer(reviewer) || reviewer.Status != "completed" || r == nil ||
			!r.ContextComplete || r.Verdict == "abstain" || len(r.Reassessments) == 0 {
			continue
		}
		// Strings and string-only reassessments always encode into a hash.
		_ = encoder.Encode(reviewer.Reviewer)
		_ = encoder.Encode(r.Reassessments)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// FollowUpAssessments derives the evidence recorded for a prior finding.
// Retries use the same qualification rules when checking saved assessments.
func FollowUpAssessments(id string, reviewers []model.ReviewerResult) (map[string]model.Reassessment, bool) {
	assessments := make(map[string]model.Reassessment)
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
			if item.FindingID == id {
				// A provider may have used its own finding ID. Preserve
				// the report and qualify only the unlinked assessment.
				if item.Status == "unresolved" && !slices.ContainsFunc(r.Findings, func(f model.Finding) bool { return f.ID == item.FindingID }) {
					item.Status = "uncertain"
				}
				assessments[reviewer.Reviewer] = item
			}
		}
		item := assessments[reviewer.Reviewer]
		if item.Status != "resolved" || strings.TrimSpace(item.Evidence) == "" {
			allResolved = false
		}
	}
	return assessments, allResolved
}

// Link every explicit reference before trying to infer line moves. Different
// reviewers may trace a single old issue to separate locations in this run.
func matchFollowUp(previous, current []model.ConsolidatedFinding) (map[string][]string, map[string]bool) {
	links := make(map[string][]string)
	matched := make(map[string]bool)
	for _, f := range current {
		for _, old := range previous {
			if slices.Contains(f.SourceIDs, old.ID) {
				links[old.ID] = append(links[old.ID], f.ID)
				matched[f.ID] = true
			}
		}
	}
	// Reserve both ends of every explicit link. A new issue can inherit
	// the old location-derived ID even when the old issue moved elsewhere.
	for _, f := range current {
		if matched[f.ID] {
			continue
		}
		for _, old := range previous {
			if len(links[old.ID]) == 0 && (f.ID == old.ID || slices.Contains(f.HistoricalFindingIDs, old.ID)) {
				links[old.ID] = append(links[old.ID], f.ID)
				matched[f.ID] = true
			}
		}
	}
	type key struct{ file, claim string }
	left, right := make(map[key][]string), make(map[key][]string)
	for _, old := range previous {
		if len(links[old.ID]) == 0 {
			k := key{old.File, normalizedText(old.Claim)}
			left[k] = append(left[k], old.ID)
		}
	}
	for _, f := range current {
		if !matched[f.ID] {
			k := key{f.File, normalizedText(f.Claim)}
			right[k] = append(right[k], f.ID)
		}
	}
	for k, ids := range left {
		if k.claim != "" && len(ids) == 1 && len(right[k]) == 1 {
			links[ids[0]] = right[k]
			matched[right[k][0]] = true
		}
	}
	return links, matched
}

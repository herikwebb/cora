package verdict

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	links, matched := matchFollowUp(prior.Findings, current, reviewers)
	report.ComparisonIDs = comparisonIDs(prior, current, links)
	for id, count := range matched {
		if count > 1 {
			// Combined issues retain their separate prior comparison IDs.
			delete(report.ComparisonIDs, id)
		}
	}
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
					for _, currentID := range ids {
						if matched[currentID] > 1 {
							continue
						}
						id := report.ComparisonID(currentID)
						if !updated.AppliesTo(id) {
							updated.LinkedIDs = append(updated.LinkedIDs, id)
						}
					}
				}
			}
		case !entry.NeedsFollowUpEvidence() && slices.ContainsFunc(prior.AcceptedDesigns, func(d model.DesignDecision) bool { return d.AppliesTo(old.ID) }):
			// A human choice has its own category and never proves a fix.
		case allResolved && len(entry.Assessments) > 0:
			report.Resolved = append(report.Resolved, entry)
		default:
			report.Unverified = append(report.Unverified, entry)
		}
	}
	for _, finding := range current {
		if matched[finding.ID] == 0 {
			report.New = append(report.New, finding)
		}
	}
	return report
}

// FollowUpReassessmentHash includes silent and incomplete ordinary reviewers.
// Losing one of them could turn an unverified finding into a resolution.
func FollowUpReassessmentHash(reviewers []model.ReviewerResult) string {
	return followUpReassessmentHash(reviewers, false)
}

// MatchesFollowUpReassessmentHash also recognizes earlier records that only
// hashed nonempty rechecks. Their resolution status is validated separately.
func MatchesFollowUpReassessmentHash(expected string, reviewers []model.ReviewerResult) bool {
	return expected == FollowUpReassessmentHash(reviewers) || expected == followUpReassessmentHash(reviewers, true)
}

func eligibleForRecheck(reviewer model.ReviewerResult) bool {
	r := reviewer.Report
	return reviewer.Status == "completed" && r != nil && r.ContextComplete && (r.Verdict == "approve" || r.Verdict == "request_changes")
}

func followUpReassessmentHash(reviewers []model.ReviewerResult, legacy bool) string {
	hash := sha256.New()
	encoder := json.NewEncoder(hash)
	for _, reviewer := range reviewers {
		if isTargetedSecurityReviewer(reviewer) || (!legacy && reviewer.Reviewer == "claude-escalation") {
			continue
		}
		eligible := eligibleForRecheck(reviewer)
		if legacy && (!eligible || len(reviewer.Report.Reassessments) == 0) {
			continue
		}
		_ = encoder.Encode(reviewer.Reviewer)
		if !legacy {
			_ = encoder.Encode(eligible)
		}
		if eligible {
			_ = encoder.Encode(reviewer.Report.Reassessments)
		}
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
		if !eligibleForRecheck(reviewer) {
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

// A location may now hold a different concern. Reserve prior identities for
// their own rechecks and design choices, without renaming consensus findings.
func comparisonIDs(prior *model.FollowUpContext, current []model.ConsolidatedFinding, links map[string][]string) map[string]string {
	reserved, used := make(map[string]bool), make(map[string]bool)
	for _, old := range prior.Findings {
		reserved[old.ID] = true
	}
	for _, decision := range prior.AcceptedDesigns {
		reserved[decision.FindingID] = true
		for _, id := range decision.LinkedIDs {
			reserved[id] = true
		}
	}
	for _, f := range current {
		used[f.ID] = true
	}
	aliases := make(map[string]string)
	for _, f := range current {
		if !reserved[f.ID] || slices.Contains(links[f.ID], f.ID) {
			continue
		}
		// Keep the original comparison ID for a simple move where possible.
		var id string
		for _, old := range prior.Findings {
			if ids := links[old.ID]; len(ids) == 1 && ids[0] == f.ID && !used[old.ID] {
				id = old.ID
				break
			}
		}
		for n := 2; id == ""; n++ {
			if candidate := fmt.Sprintf("%s-%d", f.ID, n); !reserved[candidate] && !used[candidate] {
				id = candidate
			}
		}
		aliases[f.ID], used[id] = id, true
	}
	return aliases
}

// SourceIDs on a carried finding also include historical reviewer IDs.
// Reconstruct the current links before that merge, leaving consensus intact.
func currentSourceIDs(current []model.ConsolidatedFinding, reviewers []model.ReviewerResult) map[string][]string {
	if !slices.ContainsFunc(current, func(f model.ConsolidatedFinding) bool { return len(f.CarriedFromRunIDs) > 0 }) {
		return nil
	}
	var findings []findingWithReviewer
	for _, reviewer := range reviewers {
		if reviewer.Report != nil {
			for _, finding := range reviewer.Report.Findings {
				findings = append(findings, findingWithReviewer{reviewer.Reviewer, finding})
			}
		}
	}
	ids := make(map[string][]string)
	for _, finding := range consolidateFindings(findings) {
		ids[finding.ID] = finding.SourceIDs
	}
	return ids
}

// Link every explicit reference before trying to infer line moves. Different
// reviewers may trace a single old issue to separate locations in this run.
func matchFollowUp(previous, current []model.ConsolidatedFinding, reviewers []model.ReviewerResult) (map[string][]string, map[string]int) {
	links := make(map[string][]string)
	matched := make(map[string]int)
	fresh := currentSourceIDs(current, reviewers)
	for _, f := range current {
		sources := f.SourceIDs
		if len(f.CarriedFromRunIDs) > 0 {
			sources = fresh[f.ID]
		}
		for _, old := range previous {
			if slices.Contains(sources, old.ID) {
				links[old.ID] = append(links[old.ID], f.ID)
				matched[f.ID]++
			}
		}
	}
	// Reserve both ends of every explicit link. A new issue can inherit
	// the old location-derived ID even when the old issue moved elsewhere.
	for _, f := range current {
		if matched[f.ID] > 0 {
			continue
		}
		for _, old := range previous {
			if len(links[old.ID]) == 0 && (f.ID == old.ID || slices.Contains(f.HistoricalFindingIDs, old.ID)) {
				links[old.ID] = append(links[old.ID], f.ID)
				matched[f.ID]++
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
		if matched[f.ID] == 0 {
			k := key{f.File, normalizedText(f.Claim)}
			right[k] = append(right[k], f.ID)
		}
	}
	for k, ids := range left {
		if k.claim != "" && len(ids) == 1 && len(right[k]) == 1 {
			links[ids[0]] = right[k]
			matched[right[k][0]]++
		}
	}
	return links, matched
}

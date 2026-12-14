package cli

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/herikwebb/cora/internal/model"
	"github.com/herikwebb/cora/internal/record"
)

func loadFollowUp(store record.Store, id, identity string, choices []string) (*model.FollowUpContext, error) {
	run, err := store.Resolve(id)
	if err != nil {
		return nil, err
	}
	manifest, err := record.LoadManifest(run)
	if err != nil {
		return nil, err
	}
	if manifest.RepositoryIdentity == "" || manifest.RepositoryIdentity != identity {
		return nil, fmt.Errorf("run %s belongs to a different repository identity", run.ID)
	}
	if manifest.FinishedAt.IsZero() || manifest.DecisionHash == "" {
		return nil, fmt.Errorf("run %s has no finished, verifiable decision", run.ID)
	}
	if err := store.ValidateReviewArtifacts(run, manifest); err != nil {
		return nil, fmt.Errorf("validate prior run %s: %w", run.ID, err)
	}
	decision, err := record.LoadDecision(run)
	if err != nil {
		return nil, err
	}
	return followUpContext(decision, choices)
}

func followUpContext(decision model.Decision, choices []string) (*model.FollowUpContext, error) {
	history := &model.FollowUpContext{
		RunID: decision.RunID, DiffHash: decision.DiffHash, Findings: slices.Clone(decision.Findings),
	}
	if prior := decision.FollowUp; prior != nil {
		history.AcceptedDesigns = slices.Clone(prior.AcceptedDesigns)
		// Preserve unresolved verification requirements across reclassification
		// and moves without changing the current reviewers' findings.
		pending := make(map[string]bool)
		for _, entry := range prior.Unresolved {
			if entry.NeedsFollowUpEvidence() {
				pending[entry.CurrentID] = true
				for _, id := range entry.AdditionalCurrentIDs {
					pending[id] = true
				}
			}
		}
		for i, finding := range history.Findings {
			if pending[finding.ID] {
				history.Findings[i].RequiresVerification = true
			}
			history.Findings[i].ID = prior.ComparisonID(finding.ID)
		}
		// A silent or interrupted pass cannot make an old concern disappear.
		for _, entry := range prior.Unverified {
			entry.Previous.RequiresVerification = entry.NeedsFollowUpEvidence()
			history.Findings = append(history.Findings, entry.Previous)
		}
	}
	for _, choice := range choices {
		id, reason, _ := strings.Cut(choice, "=")
		id, reason = strings.TrimSpace(id), strings.TrimSpace(reason)
		if id == "" || reason == "" {
			return nil, fmt.Errorf("--accept-design expects FINDING_ID=reason")
		}
		i := slices.IndexFunc(history.Findings, func(f model.ConsolidatedFinding) bool { return f.ID == id })
		if i < 0 {
			return nil, fmt.Errorf("finding %q is absent from run %s", id, decision.RunID)
		}
		if slices.ContainsFunc(history.AcceptedDesigns, func(d model.DesignDecision) bool { return d.AppliesTo(id) }) {
			return nil, fmt.Errorf("a design decision for %s is already recorded", id)
		}
		history.AcceptedDesigns = append(history.AcceptedDesigns, model.DesignDecision{
			RunID: decision.RunID, FindingID: id, Claim: history.Findings[i].Claim, Reason: reason,
		})
	}
	return history, nil
}

func printFollowUp(w io.Writer, report *model.FollowUpReport) {
	if report == nil {
		return
	}
	fmt.Fprintf(w, "Follow-up to %s (advisory comparison)\n", report.RunID)
	for _, id := range slices.Sorted(maps.Keys(report.ComparisonIDs)) {
		fmt.Fprintf(w, "  For current finding %s, use %s in the next follow-up.\n", id, report.ComparisonID(id))
	}
	for _, group := range []struct {
		name  string
		items []model.FindingComparison
	}{{"Resolved", report.Resolved}, {"Unresolved", report.Unresolved}, {"Unverified", report.Unverified}} {
		fmt.Fprintf(w, "  %s (%d)\n", group.name, len(group.items))
		for _, item := range group.items {
			old := item.Previous
			fmt.Fprintf(w, "    %s %s:%d %s", old.ID, old.File, old.Line, old.Claim)
			if item.CurrentID != "" && (item.CurrentID != old.ID || len(item.AdditionalCurrentIDs) > 0) {
				fmt.Fprintf(w, " (now %s)", strings.Join(append([]string{item.CurrentID}, item.AdditionalCurrentIDs...), ", "))
			}
			fmt.Fprintln(w)
			for _, reviewer := range slices.Sorted(maps.Keys(item.Assessments)) {
				a := item.Assessments[reviewer]
				fmt.Fprintf(w, "      %s (%s) %s\n", reviewer, a.Status, a.Evidence)
			}
		}
	}
	groups := make(map[string][]model.ConsolidatedFinding)
	for _, f := range report.New {
		label := changeRelationLabel(f.ChangeRelation)
		groups[label] = append(groups[label], f)
	}
	for _, group := range []struct{ name, label string }{
		{"Newly reported regressions", "regression"},
		{"Newly discovered pre-existing issues", "pre-existing"},
		{"New findings with uncertain origin", "uncertain"},
	} {
		items := groups[group.label]
		fmt.Fprintf(w, "  %s (%d)\n", group.name, len(items))
		for _, f := range items {
			fmt.Fprintf(w, "    %s %s:%d %s (%s, %.0f%% confidence)\n", f.ID, f.File, f.Line, f.Claim, findingKindLabel(f.Kind), f.Confidence*100)
		}
	}
	fmt.Fprintf(w, "  Accepted design decisions (%d)\n", len(report.AcceptedDesigns))
	for _, d := range report.AcceptedDesigns {
		fmt.Fprintf(w, "    %s %s — %s\n", d.FindingID, d.Claim, d.Reason)
	}
}

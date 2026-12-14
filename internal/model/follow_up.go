package model

import "slices"

// Reassessment is a reviewer's explicit recheck of a prior consolidated ID.
type Reassessment struct {
	FindingID string `json:"finding_id"`
	Status    string `json:"status"`
	Evidence  string `json:"evidence"`
}

type DesignDecision struct {
	RunID     string   `json:"run_id"`
	FindingID string   `json:"finding_id"`
	LinkedIDs []string `json:"linked_ids,omitempty"`
	Claim     string   `json:"claim"`
	Reason    string   `json:"reason"`
}

func (d DesignDecision) AppliesTo(id string) bool {
	return d.FindingID == id || slices.Contains(d.LinkedIDs, id)
}

// FollowUpContext freezes the historical input separately from exact-diff
// retry lineage. No approvals or checks are inherited from this run.
type FollowUpContext struct {
	RunID           string                `json:"run_id"`
	DiffHash        string                `json:"diff_hash"`
	Findings        []ConsolidatedFinding `json:"findings"`
	AcceptedDesigns []DesignDecision      `json:"accepted_designs,omitempty"`
}

type FindingComparison struct {
	Previous             ConsolidatedFinding     `json:"previous"`
	CurrentID            string                  `json:"current_id,omitempty"`
	AdditionalCurrentIDs []string                `json:"additional_current_ids,omitempty"`
	Assessments          map[string]Reassessment `json:"assessments,omitempty"`
}

type FollowUpReport struct {
	RunID            string                `json:"run_id"`
	ReassessmentHash string                `json:"reassessments_sha256,omitempty"`
	Resolved         []FindingComparison   `json:"resolved"`
	Unresolved       []FindingComparison   `json:"unresolved"`
	Unverified       []FindingComparison   `json:"unverified"`
	New              []ConsolidatedFinding `json:"new"`
	AcceptedDesigns  []DesignDecision      `json:"accepted_designs"`
}

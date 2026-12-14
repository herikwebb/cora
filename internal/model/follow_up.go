package model

// Reassessment is a reviewer's explicit recheck of a prior consolidated ID.
type Reassessment struct {
	FindingID string `json:"finding_id"`
	Status    string `json:"status"`
	Evidence  string `json:"evidence"`
}

type DesignDecision struct {
	RunID     string `json:"run_id"`
	FindingID string `json:"finding_id"`
	Claim     string `json:"claim"`
	Reason    string `json:"reason"`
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
	Previous    ConsolidatedFinding     `json:"previous"`
	CurrentID   string                  `json:"current_id,omitempty"`
	Assessments map[string]Reassessment `json:"assessments,omitempty"`
}

type FollowUpReport struct {
	RunID           string                `json:"run_id"`
	Resolved        []FindingComparison   `json:"resolved"`
	Unresolved      []FindingComparison   `json:"unresolved"`
	Unverified      []FindingComparison   `json:"unverified"`
	New             []ConsolidatedFinding `json:"new"`
	AcceptedDesigns []DesignDecision      `json:"accepted_designs"`
}

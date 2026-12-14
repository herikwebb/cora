package record

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/herikwebb/cora/internal/model"
	"github.com/herikwebb/cora/internal/verdict"
)

func newReviewArtifactFixture(t *testing.T) (Store, Run, model.Manifest, model.Decision) {
	t.Helper()
	store := New(t.TempDir())
	run, err := store.Create(time.Unix(1, 0), "head")
	if err != nil {
		t.Fatal(err)
	}
	artifacts := map[string][]byte{
		"target.diff":        []byte("diff --git a/app.go b/app.go\n"),
		"prompt.md":          []byte("review the exact target\n"),
		"policy.md":          []byte("network access prohibited\n"),
		"review.schema.json": []byte(`{"type":"object"}`),
	}
	for name, contents := range artifacts {
		if err := WriteFile(filepath.Join(run.Path, name), contents); err != nil {
			t.Fatal(err)
		}
	}
	target := model.Target{BaseSHA: "base", HeadSHA: "head", DiffHash: artifactHash(artifacts["target.diff"])}
	decision := model.Decision{
		SchemaVersion: model.SchemaVersion,
		RunID:         run.ID,
		BaseSHA:       target.BaseSHA,
		HeadSHA:       target.HeadSHA,
		DiffHash:      target.DiffHash,
		State:         model.StateApproved,
	}
	decisionHash, err := WriteHashedJSON(filepath.Join(run.Path, "decision.json"), decision)
	if err != nil {
		t.Fatal(err)
	}
	manifest := model.Manifest{
		SchemaVersion: model.SchemaVersion,
		RunID:         run.ID,
		FinishedAt:    time.Unix(2, 0),
		ReviewScope:   "full",
		Target:        target,
		PromptHash:    artifactHash(artifacts["prompt.md"]),
		PolicyHash:    artifactHash(artifacts["policy.md"]),
		SchemaHash:    artifactHash(artifacts["review.schema.json"]),
		DecisionHash:  decisionHash,
	}
	return store, run, manifest, decision
}

func TestRetryRequiresEveryOrdinaryReviewerEvenWithoutRechecks(t *testing.T) {
	store, run, manifest, decision := newReviewArtifactFixture(t)
	manifest.FollowUp = &model.FollowUpContext{RunID: "previous", Findings: []model.ConsolidatedFinding{{ID: "old"}}}
	manifest.Reviewers = []model.ReviewerResult{
		{Reviewer: "codex", Status: "completed", Report: &model.ReviewReport{Verdict: "approve", ContextComplete: true, Reassessments: []model.Reassessment{{FindingID: "old", Status: "resolved", Evidence: "Guard added"}}}},
		{Reviewer: "claude", Status: "completed", Report: &model.ReviewReport{Verdict: "approve", ContextComplete: true}},
	}
	context, err := json.Marshal(manifest.FollowUp)
	if err != nil {
		t.Fatal(err)
	}
	prompt := []byte("review\nFollow-up context: " + string(context) + "\n")
	if err := WriteFile(filepath.Join(run.Path, "prompt.md"), prompt); err != nil {
		t.Fatal(err)
	}
	manifest.PromptHash = artifactHash(prompt)
	decision.FollowUp = verdict.CompareFollowUp(manifest.FollowUp, nil, manifest.Reviewers)
	if len(decision.FollowUp.Unverified) != 1 {
		t.Fatal("silent reviewer did not prevent resolution")
	}
	write := func() {
		t.Helper()
		manifest.DecisionHash, err = WriteHashedJSON(filepath.Join(run.Path, "decision.json"), decision)
		if err != nil {
			t.Fatal(err)
		}
		if err := WriteJSON(filepath.Join(run.Path, "manifest.json"), manifest); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if _, err := store.ExactDiffReviewerLineage(run, manifest.Target, ""); err != nil {
		t.Fatal(err)
	}
	manifest.Reviewers[1].Status = "incomplete"
	if err := store.ValidateReviewArtifacts(run, manifest); err == nil {
		t.Fatal("changed eligibility accepted")
	}
	manifest.Reviewers = manifest.Reviewers[:1]
	for _, hash := range []string{decision.FollowUp.ReassessmentHash, ""} {
		// Even an older comparison without a digest must still agree on resolution.
		decision.FollowUp.ReassessmentHash = hash
		write()
		if _, err := store.ExactDiffReviewerLineage(run, manifest.Target, ""); err == nil || !strings.Contains(err.Error(), "follow-up assessments") {
			t.Fatalf("missing silent reviewer error = %v", err)
		}
	}
}

func TestValidateReviewArtifactsRejectsTamperedCoreArtifacts(t *testing.T) {
	store, run, manifest, decision := newReviewArtifactFixture(t)
	if err := store.ValidateReviewArtifacts(run, manifest); err != nil {
		t.Fatalf("validate intact artifacts: %v", err)
	}

	for _, name := range []string{"target.diff", "prompt.md", "policy.md", "review.schema.json", "decision.json"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(run.Path, name)
			original, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if writeErr := os.WriteFile(path, append(append([]byte(nil), original...), 'x'), 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}
			validationErr := store.ValidateReviewArtifacts(run, manifest)
			if validationErr == nil || !strings.Contains(validationErr.Error(), name) {
				t.Fatalf("tampered %s validation error = %v", name, validationErr)
			}
			if writeErr := os.WriteFile(path, original, 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}
		})
	}

	verified, err := store.LoadVerifiedDecision(run, manifest)
	if err != nil || verified.RunID != run.ID {
		t.Fatalf("verified decision: %+v, %v", verified, err)
	}
	replacement := decision
	replacement.Findings = []model.ConsolidatedFinding{{ID: "different-finding"}}
	if err := WriteJSON(filepath.Join(run.Path, "decision.json"), replacement); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.LoadVerifiedDecision(run, manifest); err == nil || !strings.Contains(err.Error(), "recorded hash") || changed.RunID != "" || len(verified.Findings) != 0 {
		t.Fatalf("accepted replacement decision: %+v, %v", changed, err)
	}
	decision.HeadSHA = "different-head"
	tamperedHash, err := WriteHashedJSON(filepath.Join(run.Path, "decision.json"), decision)
	if err != nil {
		t.Fatal(err)
	}
	tamperedManifest := manifest
	tamperedManifest.DecisionHash = tamperedHash
	if err := store.ValidateReviewArtifacts(run, tamperedManifest); err == nil || !strings.Contains(err.Error(), "not bound") {
		t.Fatalf("semantically mismatched decision validation error = %v", err)
	}
}

func artifactHash(contents []byte) string {
	digest := sha256.Sum256(contents)
	return hex.EncodeToString(digest[:])
}

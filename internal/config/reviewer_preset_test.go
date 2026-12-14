package config

import (
	"strings"
	"testing"
)

func TestReviewerPresetsUseTrustedConfigAndRecordEffectiveValues(t *testing.T) {
	personal, err := ApplyRepository(Defaults(), "personal", []byte(`
[reviewer_presets.deep]
codex_model = "personal"
[reviewer_presets.quick]
claude_effort = "low"
[reviewer_presets.shared]
codex_model = "private"
`))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ApplyRepository(personal, "base", []byte(`
[reviewers.codex]
model = "project"
[reviewer_presets.deep]
codex_model = "trusted"
codex_effort = "medium"
claude_model = "claude-opus-5-5"
claude_effort = "xhigh"
gemini_model = "alternate"
[reviewer_presets.shared]
codex_effort = "high"
`))
	if err != nil {
		t.Fatal(err)
	}
	if personal.ReviewerPresets["deep"].CodexModel != "personal" || cfg.ReviewerPresets["quick"].ClaudeEffort != "low" {
		t.Fatal("base settings leaked into personal presets or erased unrelated presets")
	}
	if cfg.ReviewerPresets["shared"] != (ReviewerPreset{CodexEffort: "high"}) {
		t.Fatal("same-name preset unexpectedly retained personal settings")
	}
	if err := cfg.ApplyReviewerOverrides("deep", ReviewerPreset{CodexEffort: "ultra"}); err != nil {
		t.Fatal(err)
	}
	policy := SnapshotReviewPolicy(cfg)
	if policy.Codex.Model != "trusted" || policy.Codex.Effort != "ultra" ||
		policy.Claude.Model != "claude-opus-5-5" || policy.Claude.Effort != "xhigh" ||
		policy.Gemini.Model != "alternate" || policy.Gemini.Enabled || cfg.Escalation.Model != "fable" || cfg.AutoFix != personal.AutoFix {
		t.Fatalf("unexpected policy after applying overrides: %+v", policy)
	}
	restored, err := ApplyReviewPolicy(Defaults(), policy)
	if err != nil || restored.Reviewers != cfg.Reviewers {
		t.Fatalf("retry did not retain settings without the preset: %+v, %v", restored.Reviewers, err)
	}
}

func TestRejectInvalidReviewerPresets(t *testing.T) {
	for _, field := range []string{
		`codex_model = " "`, `claude_model = "--debug"`, `gemini_model = ""`,
		`codex_effort = "ultracode"`, `claude_effort = "ultra"`, `gemini_effort = "high"`,
		`enabled = true`, `command = "other"`,
	} {
		if _, err := ApplyRepository(Defaults(), "config", []byte("[reviewer_presets.deep]\n"+field)); err == nil {
			t.Errorf("accepted invalid preset field %s", field)
		}
	}
	cfg := Defaults()
	if err := cfg.ApplyReviewerOverrides("missing", ReviewerPreset{}); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("unknown preset error = %v", err)
	}
}

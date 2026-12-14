package config

import (
	"fmt"
	"strings"
	"unicode"
)

type ReviewerPresets map[string]ReviewerPreset

// ReviewerPreset can tune the initial reviewers without changing the quorum,
// enabling a provider, or replacing a trusted command.
type ReviewerPreset struct {
	CodexModel   string `toml:"codex_model"`
	CodexEffort  string `toml:"codex_effort"`
	ClaudeModel  string `toml:"claude_model"`
	ClaudeEffort string `toml:"claude_effort"`
	GeminiModel  string `toml:"gemini_model"`
}

func (p ReviewerPreset) validate(source string) error {
	for _, model := range []string{p.CodexModel, p.ClaudeModel, p.GeminiModel} {
		if strings.HasPrefix(model, "-") || strings.IndexFunc(model, unicode.IsSpace) >= 0 || strings.IndexFunc(model, unicode.IsControl) >= 0 {
			return fmt.Errorf("%s has invalid model name %q", source, model)
		}
	}
	if err := validateEffort(source+".codex_effort", p.CodexEffort, true); err != nil {
		return err
	}
	return validateEffort(source+".claude_effort", p.ClaudeEffort, false)
}

func (c *Config) ApplyReviewerOverrides(preset string, overrides ReviewerPreset) error {
	if err := overrides.validate("reviewer flags"); err != nil {
		return err
	}
	if preset != "" {
		selected, ok := c.ReviewerPresets[preset]
		if !ok {
			return fmt.Errorf("unknown reviewer preset %q", preset)
		}
		selected.apply(&c.Reviewers)
	}
	overrides.apply(&c.Reviewers)
	return nil
}

func (p ReviewerPreset) apply(reviewers *Reviewers) {
	if p.CodexModel != "" {
		reviewers.Codex.Model = p.CodexModel
	}
	if p.CodexEffort != "" {
		reviewers.Codex.Effort = p.CodexEffort
	}
	if p.ClaudeModel != "" {
		reviewers.Claude.Model = p.ClaudeModel
	}
	if p.ClaudeEffort != "" {
		reviewers.Claude.Effort = p.ClaudeEffort
	}
	if p.GeminiModel != "" {
		reviewers.Gemini.Model = p.GeminiModel
	}
}

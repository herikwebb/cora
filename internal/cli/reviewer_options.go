package cli

import (
	"errors"
	"strings"

	"github.com/herikwebb/cora/internal/config"
	"github.com/spf13/cobra"
)

type reviewerOptions struct {
	Preset string
	config.ReviewerPreset
}

func (o *reviewerOptions) addFlags(command *cobra.Command) {
	bind := func(name, usage string, dest *string) {
		command.Flags().Func(name, usage, func(value string) error {
			if strings.TrimSpace(value) == "" {
				return errors.New("value cannot be empty")
			}
			*dest = value
			return nil
		})
	}
	bind("preset", "use reviewer preset `name` before individual overrides", &o.Preset)
	bind("codex-model", "override the Codex reviewer `model`", &o.CodexModel)
	bind("codex-effort", "override the Codex reviewer `effort`", &o.CodexEffort)
	bind("claude-model", "override the ordinary Claude reviewer `model`", &o.ClaudeModel)
	bind("claude-effort", "override the ordinary Claude reviewer `effort`", &o.ClaudeEffort)
	bind("gemini-model", "override the Gemini reviewer `model`", &o.GeminiModel)
}

func (o reviewerOptions) apply(cfg *config.Config) error {
	return cfg.ApplyReviewerOverrides(o.Preset, o.ReviewerPreset)
}

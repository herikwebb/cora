package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlanReviewerOverrides(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AppData", t.TempDir())
	root := t.TempDir()
	gitCLI(t, root, "init", "-b", "main")
	gitCLI(t, root, "config", "user.name", "CORA Test")
	gitCLI(t, root, "config", "user.email", "cora@example.invalid")
	writeCLIFile(t, filepath.Join(root, ".cora", "config.toml"), `
[reviewer_presets.deep]
codex_model = "base-model"
codex_effort = "ultra"
claude_model = "claude-opus-5-5"
`)
	gitCLI(t, root, "add", ".")
	gitCLI(t, root, "commit", "-m", "chore: configure trusted reviewer preset")
	writeCLIFile(t, filepath.Join(root, ".cora", "config.toml"), `
[reviewer_presets.deep]
claude_model = "untrusted"
`)

	plan := func(args ...string) (reviewPlan, error) {
		command := newRootCommand()
		command.SetArgs(append([]string{"plan", "-C", root, "--uncommitted", "--json"}, args...))
		var out bytes.Buffer
		command.SetOut(&out)
		var result reviewPlan
		if err := command.Execute(); err != nil {
			return result, err
		}
		err := json.Unmarshal(out.Bytes(), &result)
		return result, err
	}
	got, err := plan("--codex-model", "gpt-6.3-astra", "--preset", "deep", "--claude-effort", "xhigh")
	if err != nil {
		t.Fatal(err)
	}
	codex, claude := findPlannedReviewer(t, got.Reviewers, "codex"), findPlannedReviewer(t, got.Reviewers, "claude")
	if codex.Model != "gpt-6.3-astra" || codex.Effort != "ultra" || claude.Model != "claude-opus-5-5" || claude.Effort != "xhigh" {
		t.Fatalf("planned reviewers = %+v, %+v", codex, claude)
	}
	if _, err := plan("--claude-effort", "ultra"); err == nil || !strings.Contains(err.Error(), "claude") {
		t.Fatalf("invalid Claude effort error = %v", err)
	}
}

func TestReviewerOptionsStayScopedToFreshReviews(t *testing.T) {
	for _, name := range []string{"codex-model", "codex-effort", "claude-model", "claude-effort", "gemini-model", "preset"} {
		for _, subcommand := range []string{"review", "plan", "doctor"} {
			cmd := newRootCommand()
			cmd.SetArgs([]string{subcommand, "--" + name + "="})
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "value cannot be empty") {
				t.Fatalf("%s --%s empty error = %v", subcommand, name, err)
			}
		}
		cmd := newRootCommand()
		cmd.SetArgs([]string{"review", "--auto-fix", "--resume", "loop", "--" + name, "override"})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--resume") {
			t.Fatalf("%s changed a resumed review: %v", name, err)
		}
	}
}

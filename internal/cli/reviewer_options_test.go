package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/herikwebb/cora/internal/model"
	"github.com/herikwebb/cora/internal/record"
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

func writeApprovalFixture(t *testing.T, bin, reviewedPath string) {
	t.Helper()
	report, err := json.Marshal(model.ReviewReport{
		SchemaVersion: model.SchemaVersion, Verdict: "approve", ContextComplete: true, Summary: "approved",
		Findings: []model.Finding{}, ReviewedPaths: []string{reviewedPath}, OmittedPaths: []string{}, ResidualRisks: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, bin+".report", string(report))
}

func TestFreshReviewsUseSelectedReviewerOptions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell reviewer")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CORA_PROVIDER_QUEUE_DIR", t.TempDir())
	bin := filepath.Join(t.TempDir(), "reviewer")
	writeApprovalFixture(t, bin, "app.txt")
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
case "$1" in
  --version) echo 'codex-cli test'; exit 0 ;;
  login) echo 'Logged in using ChatGPT'; exit 0 ;;
  exec) ;;
  *) exit 1 ;;
esac
cat >/dev/null
echo '{"type":"turn.completed","usage":{"input_tokens":20,"cached_input_tokens":0,"output_tokens":10}}'
printf '%s\n' "$@" > "$0.args"
while [ "$1" != "--output-last-message" ]; do shift || exit 1; done
cat "$0.report" > "$2"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"review", "auto-fix"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			gitCLI(t, root, "init", "-b", "main")
			gitCLI(t, root, "config", "user.name", "Test")
			gitCLI(t, root, "config", "user.email", "test@example.invalid")
			writeCLIFile(t, filepath.Join(root, ".cora", "config.toml"), fmt.Sprintf(`
minimum_approvals = 1
[reviewers.codex]
command = %q
model = "configured"
effort = "low"
[reviewers.claude]
enabled = false
[escalation]
enabled = false
[reviewer_presets.deep]
codex_model = "preset"
codex_effort = "ultra"
`, bin))
			gitCLI(t, root, "add", ".")
			gitCLI(t, root, "commit", "-m", "test(cli): configure trusted preset")
			gitCLI(t, root, "switch", "-c", "feature")
			writeCLIFile(t, filepath.Join(root, "app.txt"), "change")
			gitCLI(t, root, "add", "app.txt")
			gitCLI(t, root, "commit", "-m", "test(cli): change sample input")

			// Use a model with known pricing so auto-fix can enforce its cost limit.
			const selected = "gpt-5.6"
			writeCLIFile(t, bin+".args", "")
			args := []string{"-C", root, "review", "--base", "main", "--codex-model", selected, "--preset", "deep"}
			if mode == "auto-fix" {
				args = append(args, "--auto-fix")
			}
			cmd := newRootCommand()
			cmd.SetArgs(args)
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(bin + ".args")
			if err != nil {
				t.Fatal(err)
			}
			for _, pair := range []string{"--model\n" + selected + "\n", "--config\nmodel_reasoning_effort=\"ultra\"\n"} {
				if !bytes.Contains(got, []byte(pair)) {
					t.Errorf("reviewer did not receive %q", pair)
				}
			}
			assertPolicy := func(policy *model.AutoFixReviewPolicy) {
				t.Helper()
				if policy == nil || policy.Codex.Model != selected || policy.Codex.Effort != "ultra" {
					t.Fatalf("unexpected saved policy: %+v", policy)
				}
			}
			store := record.New(filepath.Join(root, ".git"))
			run, err := store.Resolve("latest")
			if err != nil {
				t.Fatal(err)
			}
			manifest, err := record.LoadManifest(run)
			if err != nil {
				t.Fatal(err)
			}
			assertPolicy(manifest.ReviewPolicy)
			if mode == "auto-fix" {
				parent, err := store.ResolveAutoFix(manifest.AutoFixLoopID)
				if err != nil {
					t.Fatal(err)
				}
				loop, err := record.LoadAutoFixLoop(parent)
				if err != nil {
					t.Fatal(err)
				}
				assertPolicy(loop.ReviewPolicy)
			}
		})
	}
}

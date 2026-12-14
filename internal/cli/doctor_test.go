package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/herikwebb/cora/internal/config"
)

func doctorFixture(t *testing.T, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	name := filepath.Join(t.TempDir(), "reviewer")
	if err := os.WriteFile(name, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return name
}

func runDoctorCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := newRootCommand()
	root.SetArgs(args)
	var out bytes.Buffer
	root.SetOut(&out)
	err := root.Execute()
	return out.String(), err
}

func TestDoctorAndPlanProbeTrustedSettingsOnlyWhenRequested(t *testing.T) {
	command := doctorFixture(t, `
[ -z "$OPENAI_API_KEY" ] && [ ! -e .git ] || exit 1
echo "$*" >> "$0.calls"
case "$*" in
  --version) echo 'codex-cli 0.177.4' ;;
  'debug models --bundled') echo '{"models":[{"slug":"gpt-6.3-astra","supported_reasoning_levels":[{"effort":"ultra"}]}]}' ;;
  'login status') echo 'Logged in using ChatGPT' ;;
  *) exit 2 ;;
esac
`)
	t.Setenv("OPENAI_API_KEY", "must-not-leak")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	settings := fmt.Sprintf(`minimum_approvals = 1
[reviewers.codex]
command = %q
model = "gpt-6.3-astra"
effort = "ultra"
[reviewers.claude]
enabled = false
`, command)
	root := t.TempDir()
	gitCLI(t, root, "init", "-b", "main")
	gitCLI(t, root, "config", "user.name", "CORA Test")
	gitCLI(t, root, "config", "user.email", "cora@example.invalid")
	configPath := filepath.Join(root, ".cora", "config.toml")
	writeCLIFile(t, configPath, settings)
	gitCLI(t, root, "add", ".")
	gitCLI(t, root, "commit", "-m", "chore: configure reviewer")
	// No diff required. A trusted revision supplies the overrides.
	out, err := runDoctorCLI(t, "-C", root, "doctor", "--base", "main", "--json")
	var report doctorReport
	if err != nil || json.Unmarshal([]byte(out), &report) != nil || !report.Ready || len(report.Checks) != 1 {
		t.Fatalf("doctor = %s, %v", out, err)
	}
	check := report.Checks[0]
	if check.Tool != command || check.ToolVersion != "codex-cli 0.177.4" || check.Auth != "chatgpt" || check.ModelSupport != "supported" {
		t.Fatalf("check = %+v", check)
	}
	gitCLI(t, root, "switch", "-c", "feature")
	writeCLIFile(t, configPath, `[reviewers.codex]
command = "untrusted-command"`)
	gitCLI(t, root, "commit", "-am", "test: change untrusted config")
	runPlan := func(preflight bool) reviewPlan {
		t.Helper()
		args := []string{"-C", root, "plan", "--base", "main", "--json"}
		if preflight {
			args = append(args, "--preflight")
		}
		out, err := runDoctorCLI(t, args...)
		var plan reviewPlan
		if err != nil || json.Unmarshal([]byte(out), &plan) != nil {
			t.Fatalf("plan = %s, %v", out, err)
		}
		return plan
	}
	if plan := runPlan(false); len(plan.Preflight) != 0 {
		t.Fatal("ordinary plan ran diagnostics")
	}
	const expected = "--version\ndebug models --bundled\nlogin status\n"
	if calls, err := os.ReadFile(command + ".calls"); err != nil || string(calls) != expected {
		t.Fatalf("unexpected CLI calls: %q %v", calls, err)
	}
	// The config edit triggers a mandatory security pass. Keep that existing
	// blocker alongside the successful local Codex check.
	plan := runPlan(true)
	if plan.Ready || !containsSubstring(plan.BlockingIssues, "Claude is disabled") || len(plan.Preflight) != 1 || plan.Preflight[0].Tool != command || plan.Preflight[0].Error != "" {
		t.Fatalf("plan preflight = %+v, %v", plan.Preflight, plan.BlockingIssues)
	}
	if calls, err := os.ReadFile(command + ".calls"); err != nil || string(calls) != expected+expected {
		t.Fatalf("unexpected CLI calls: %q %v", calls, err)
	}
	if err := os.Chmod(command, 0o600); err != nil {
		t.Fatal(err)
	}
	blocked := runPlan(true)
	if blocked.Ready || !containsSubstring(blocked.BlockingIssues, "find Codex CLI") || !containsSubstring(blocked.BlockingIssues, "Claude is disabled") {
		t.Fatalf("missing provider did not add a plan blocker: %v", blocked.BlockingIssues)
	}
	if _, err := os.Stat(filepath.Join(root, ".git", "cora")); !os.IsNotExist(err) {
		t.Fatal("preflight created run state")
	}
}

func TestDoctorChecksPersonalConfigOutsideRepositoryAndReportsFailures(t *testing.T) {
	command := doctorFixture(t, `
case "$*" in
  --version) echo 'codex-cli 0.177.4' ;;
  'debug models --bundled') echo '{"models":[{"slug":"model","supported_reasoning_levels":[{"effort":"high"}]}]}' ;;
  'login status') echo 'API key' ;;
  *) exit 2 ;;
esac
`)
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	personal, err := config.UserPath()
	if err != nil {
		t.Fatal(err)
	}
	settings := fmt.Sprintf(`minimum_approvals = 1
[reviewers.codex]
command = %q
model = "model"
effort = "ultra"
[reviewers.claude]
enabled = false
`, command)
	writeCLIFile(t, personal, settings)
	out, err := runDoctorCLI(t, "doctor", "--json")
	var report doctorReport
	if err == nil || commandErrorExitCode(err, &bytes.Buffer{}) != 10 || json.Unmarshal([]byte(out), &report) != nil || report.Ready || len(report.Checks) != 1 || report.Checks[0].ModelSupport != "unsupported" || !containsSubstring(report.BlockingIssues, "ultra") {
		t.Fatalf("mismatch = %s, %v", out, err)
	}
	out, err = runDoctorCLI(t, "doctor", "--json", "--codex-effort", "high", "--allow-api-billing")
	var overridden doctorReport
	if err != nil || json.Unmarshal([]byte(out), &overridden) != nil || !overridden.Ready || len(overridden.Checks) != 1 ||
		overridden.Checks[0].ModelSupport != "supported" || overridden.Checks[0].Effort != "high" {
		t.Fatalf("doctor did not probe the one-run override: %s, %v", out, err)
	}
	writeCLIFile(t, personal, strings.Replace(settings, "ultra", "high", 1))
	if out, err := runDoctorCLI(t, "doctor"); err == nil || !strings.Contains(out, "BLOCKED:") || !strings.Contains(out, "API billing") {
		t.Fatalf("default billing policy = %q, %v", out, err)
	}
	if out, err := runDoctorCLI(t, "doctor", "--allow-api-billing"); err != nil || !strings.Contains(out, "Ready: true") || !strings.Contains(out, "api-or-other") || !strings.Contains(out, command) {
		t.Fatalf("explicit billing policy = %q, %v", out, err)
	}
	for _, login := range []string{
		":", "echo 'Unauthenticated'", "echo 'Logged in: false' >&2", "echo 'Not logged in'",
		"echo 'API key'; echo 'Not logged in' >&2", "echo 'Logged in using ChatGPT'; echo 'API key' >&2",
	} {
		script := "#!/bin/sh\ncase $1 in --version) echo wrapper ;; login) " + login + " ;; *) exit 2 ;; esac\n"
		if err := os.WriteFile(command, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		out, err = runDoctorCLI(t, "doctor", "--allow-api-billing", "--json")
		var failed doctorReport
		if err == nil || json.Unmarshal([]byte(out), &failed) != nil || failed.Ready || !containsSubstring(failed.BlockingIssues, "authentication check failed") || len(failed.Checks) != 1 || failed.Checks[0].Auth != "" {
			t.Fatalf("negative login %q = %s, %v", login, out, err)
		}
	}
}

func TestPreflightIncludesConditionalRolesAndRedactsAuthFailures(t *testing.T) {
	cfg := config.Defaults()
	cfg.Reviewers.Codex.Enabled = false
	cfg.MinimumApprovals = 1
	cfg.Reviewers.Claude.Command = doctorFixture(t, `
case "$*" in
  --version) echo '2.1.203 (Claude Code)' ;;
  'auth status') echo secret-account-details >&2; exit 3 ;;
  *) exit 9 ;;
esac
`)
	cfg.Escalation.Effort = "ultracode"
	cfg.Escalation.AdjudicateDisagreements = true
	report, err := runProviderChecks(context.Background(), nil, cfg, plannedReviewers(cfg, false))
	if err != nil || report.Ready || len(report.Checks) != 2 || len(report.BlockingIssues) != 2 {
		t.Fatalf("report = %+v, %v", report, err)
	}
	if !slices.Equal(report.Checks[1].Reviewers, []string{"claude-escalation", "claude-cross-examination"}) || !containsSubstring(report.BlockingIssues, "2.1.205") {
		t.Fatalf("conditional roles = %+v", report.Checks)
	}
	if !containsSubstring(report.BlockingIssues, "authentication check failed") || strings.Contains(fmt.Sprint(report), "secret-account-details") {
		t.Fatalf("authentication failure = %+v", report)
	}
}

func TestProviderSetupNeverExecutesWrapperChangedByBranch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CORA_PROVIDER_QUEUE_DIR", t.TempDir())
	root := t.TempDir()
	t.Chdir(root)
	gitCLI(t, root, "init", "-b", "main")
	gitCLI(t, root, "config", "user.name", "CORA Test")
	gitCLI(t, root, "config", "user.email", "cora@example.invalid")
	writeCLIFile(t, filepath.Join(root, ".cora", "config.toml"), `minimum_approvals=1
[reviewers.codex]
command="./wrapper"
[reviewers.claude]
enabled=false
[escalation]
enabled=false
`)
	if err := os.WriteFile("wrapper", []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitCLI(t, root, "add", ".")
	gitCLI(t, root, "commit", "-m", "chore: configure wrapper")
	gitCLI(t, root, "switch", "-c", "feature")
	marker := filepath.Join(t.TempDir(), "executed")
	if err := os.WriteFile("wrapper", []byte("#!/bin/sh\necho ran > '"+marker+"'\nexit 42\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitCLI(t, root, "commit", "-am", "test: modify wrapper")
	out, err := runDoctorCLI(t, "doctor", "--base", "main", "--json")
	if err == nil || !strings.Contains(out, "outside the reviewed checkout") {
		t.Fatalf("doctor = %s, %v", out, err)
	}
	out, err = runDoctorCLI(t, "plan", "--base", "main", "--preflight", "--json")
	var plan reviewPlan
	if err != nil || json.Unmarshal([]byte(out), &plan) != nil || plan.Ready || !containsSubstring(plan.BlockingIssues, "outside the reviewed checkout") {
		t.Fatalf("plan = %s, %v", out, err)
	}
	if _, err := runDoctorCLI(t, "review", "--base", "main"); err == nil {
		t.Fatal("review accepted a wrapper in the checkout")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("executed wrapper changed by reviewed branch")
	}
}

func TestDoctorRequiresDiscoveryInsideCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	personal, err := config.UserPath()
	if err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, personal, `minimum_approvals=1
[reviewers.codex]
command="./wrapper"
[reviewers.claude]
enabled=false
[escalation]
enabled=false
`)
	root := t.TempDir()
	gitCLI(t, root, "init", "-b", "main")
	dir := filepath.Join(root, "nested")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	if err := os.WriteFile("wrapper", []byte("#!/bin/sh\necho ran > \"$0.ran\"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir()) // Git is unavailable.
	if out, err := runDoctorCLI(t, "doctor"); err == nil || !strings.Contains(err.Error(), "cannot verify the checkout") {
		t.Fatalf("doctor ignored failed Git discovery: %s, %v", out, err)
	}
	if _, err := os.Stat("wrapper.ran"); !os.IsNotExist(err) {
		t.Fatal("executed a checkout wrapper after discovery failed")
	}
}

func TestDoctorNeverStartsGitFromCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture and symlinks")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root, external := t.TempDir(), t.TempDir()
	gitCLI(t, root, "init", "-b", "main")
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(external, "executed")
	git := filepath.Join(bin, "git")
	if err := os.WriteFile(git, []byte("#!/bin/sh\necho ran > '"+marker+"'\nexit 2\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(git, filepath.Join(external, "git")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(bin)
	for _, entry := range []string{bin, external} {
		t.Setenv("PATH", entry)
		for _, args := range [][]string{{"doctor"}, {"doctor", "--base", "HEAD"}} {
			if _, err := runDoctorCLI(t, args...); err == nil || !strings.Contains(err.Error(), "outside the reviewed checkout") {
				t.Fatalf("accepted Git from %q for %v: %v", entry, args, err)
			}
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("executed Git from the checkout")
	}
}

func TestDoctorReportsInterruptedDiscovery(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	gitCLI(t, root, "init", "-b", "main")
	for _, args := range [][]string{{"doctor"}, {"doctor", "--base", "HEAD"}} {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		command := newRootCommand()
		command.SetArgs(append([]string{"-C", root}, args...))
		err := command.ExecuteContext(ctx)
		if !errors.Is(err, context.Canceled) || commandErrorExitCode(err, &bytes.Buffer{}) != 130 {
			t.Fatalf("interrupted %v: %v", args, err)
		}
	}
}

func TestDoctorProtectsImplicitAndRelativeGitWorkTrees(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	repository := t.TempDir()
	gitCLI(t, repository, "init", "-b", "main")
	t.Setenv("GIT_DIR", filepath.Join(repository, ".git"))
	t.Chdir(t.TempDir())
	for _, workTree := range []string{"", "relative"} {
		start := t.TempDir()
		bin := filepath.Join(start, workTree, "bin")
		if err := os.MkdirAll(bin, 0o700); err != nil {
			t.Fatal(err)
		}
		git := filepath.Join(bin, "git")
		if err := os.WriteFile(git, []byte("#!/bin/sh\necho ran > \"$0.ran\"\nexit 2\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_WORK_TREE", workTree)
		t.Setenv("PATH", bin)
		if _, err := runDoctorCLI(t, "-C", start, "doctor"); err == nil || !strings.Contains(err.Error(), "outside the reviewed checkout") {
			t.Fatalf("work tree %q did not exclude local Git: %v", workTree, err)
		}
		if _, err := os.Stat(git + ".ran"); !os.IsNotExist(err) {
			t.Fatalf("ran Git in work tree %q", workTree)
		}
	}
}

func TestDoctorKeepsLaunchCheckoutWhenTargetLinksOutsideGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture and symlinks")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	personal, err := config.UserPath()
	if err != nil {
		t.Fatal(err)
	}
	root, external := t.TempDir(), t.TempDir()
	gitCLI(t, root, "init", "-b", "main")
	t.Chdir(root)
	if err := os.Symlink(external, "subproject"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("wrapper", []byte("#!/bin/sh\necho ran > \"$0.ran\"\nexit 2\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root)
	for _, command := range []string{"./wrapper", "wrapper"} {
		writeCLIFile(t, personal, fmt.Sprintf(`minimum_approvals=1
[reviewers.codex]
command=%q
[reviewers.claude]
enabled=false
[escalation]
enabled=false
`, command))
		out, err := runDoctorCLI(t, "-C", "subproject", "doctor", "--json")
		if err == nil || !strings.Contains(out, "outside the reviewed checkout") {
			t.Fatalf("accepted launch checkout command %q: %s, %v", command, out, err)
		}
	}
	if _, err := os.Stat("wrapper.ran"); !os.IsNotExist(err) {
		t.Fatal("ran a wrapper from the launch checkout")
	}
}

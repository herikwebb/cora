package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/herikwebb/cora/internal/config"
	"github.com/herikwebb/cora/internal/gitx"
	"github.com/herikwebb/cora/internal/model"
	"github.com/herikwebb/cora/internal/record"
)

func TestPythonProfileConfiguration(t *testing.T) {
	ctx := context.Background()
	repo := gitx.Repo{Root: t.TempDir()}
	cfg, err := config.ApplyRepository(config.Defaults(), "config.toml", []byte(`python_interpreter = "missing"`))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := applyValidationProfiles(ctx, repo, model.Target{}, cfg, []string{"go"}, ""); err != nil {
		t.Fatalf("unselected Python profile: %v", err)
	}
	if _, _, err := applyValidationProfiles(ctx, repo, model.Target{}, cfg, []string{"python"}, ""); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing configured interpreter error = %v", err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	expanded, profiles, err := applyValidationProfiles(ctx, repo, model.Target{}, cfg, []string{"go", "python"}, executable)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{executable, "-m", "pytest"}
	if !slices.Equal(profiles, []string{"go", "python"}) || len(expanded.Checks) != 3 || !slices.Equal(expanded.Checks[2].Command, want) {
		t.Fatalf("expanded profiles = %v, checks = %#v", profiles, expanded.Checks)
	}
	restored, err := config.ApplyReviewPolicy(cfg, config.SnapshotReviewPolicy(expanded))
	if err != nil || len(restored.Checks) != 3 || !slices.Equal(restored.Checks[2].Command, want) {
		t.Fatalf("restored checks = %#v, err = %v", restored.Checks, err)
	}
	cfg.ValidationProfiles = []config.ValidationProfile{{Name: "python", Checks: expanded.Checks[:1]}}
	if _, _, err := applyValidationProfiles(ctx, repo, model.Target{}, cfg, nil, executable); err == nil || !strings.Contains(err.Error(), "custom python profile") {
		t.Fatalf("custom profile collision = %v", err)
	}
	cfg.ValidationProfiles = []config.ValidationProfile{{Name: "extra", Checks: expanded.Checks[2:]}}
	if _, _, err := applyValidationProfiles(ctx, repo, model.Target{}, cfg, []string{"python", "extra"}, executable); err == nil || !strings.Contains(err.Error(), "shadows") {
		t.Fatalf("additional profile collision = %v", err)
	}
	cfg.ValidationProfiles = nil
	cfg.Checks = []config.Check{{Name: "python-test", Command: []string{"custom"}}}
	if _, _, err := applyValidationProfiles(ctx, repo, model.Target{}, cfg, nil, executable); err == nil || !strings.Contains(err.Error(), "shadows") {
		t.Fatalf("custom check collision = %v", err)
	}
}

func TestPythonSelectionInMixedRepository(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	gitCLI(t, root, "init", "-b", "main")
	gitCLI(t, root, "config", "user.name", "CORA Test")
	gitCLI(t, root, "config", "user.email", "cora@example.invalid")
	writeCLIFile(t, filepath.Join(root, "package.json"), "{}")
	writeCLIFile(t, filepath.Join(root, "pytest.ini"), "[pytest]\n")
	gitCLI(t, root, "add", ".")
	gitCLI(t, root, "commit", "-m", "test: add Python and Node markers")
	repo, err := gitx.Discover(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	python, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name       string
		profiles   []string
		configured []config.Check
		want       []string
	}{
		{name: "python only", want: []string{"python-test"}},
		{name: "explicit auto", profiles: []string{"auto"}, want: []string{"node-test", "python-test"}},
		{name: "configured check", configured: []config.Check{{Name: "lint", Command: []string{"lint"}}}, want: []string{"lint", "python-test"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Defaults()
			cfg.AllowUnsafeChecks = true
			cfg.Checks = tt.configured
			expanded, _, err := applyValidationProfiles(ctx, repo, model.Target{HeadSHA: "HEAD"}, cfg, tt.profiles, python)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, check := range expanded.Checks {
				got = append(got, check.Name)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("checks = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPythonFlagRejectsEmptyPathAndResumeOverride(t *testing.T) {
	for _, args := range [][]string{
		{"review", "--python="}, {"plan", "--python="}, {"review", "--auto-fix", "--resume", "loop", "--python", ".venv"},
	} {
		command := newRootCommand()
		command.SetArgs(args)
		if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "--python") {
			t.Fatalf("%v error = %v", args, err)
		}
	}
}

func TestPythonVenvPlanAndReview(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell scripts and a symlink to simulate a virtual environment")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CORA_PROVIDER_QUEUE_DIR", t.TempDir())
	t.Setenv("PYTHONPATH", "must-not-leak")
	root := t.TempDir()
	gitCLI(t, root, "init", "-b", "main")
	gitCLI(t, root, "config", "user.name", "CORA Test")
	gitCLI(t, root, "config", "user.email", "cora@example.invalid")
	codex := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(codex, []byte(`#!/bin/sh
case "$1" in
  --version) echo "codex-cli test"; exit 0 ;;
  login) echo "Logged in using ChatGPT"; exit 0 ;;
  exec) ;;
  *) exit 1 ;;
esac
while [ "$1" != "--output-last-message" ]; do shift || exit 1; done
echo '{"schema_version":"1","verdict":"approve","context_complete":true,"summary":"approved","findings":[],"reviewed_paths":["test_app.py"],"omitted_paths":[],"residual_risks":[]}' > "$2"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, filepath.Join(root, ".cora", "config.toml"), fmt.Sprintf(`
minimum_approvals = 1
python_interpreter = "test venv"
[reviewers.codex]
command = %q
[reviewers.claude]
enabled = false
[escalation]
enabled = false
`, codex))
	writeCLIFile(t, filepath.Join(root, ".gitignore"), "test venv/\n")
	writeCLIFile(t, filepath.Join(root, "pytest.ini"), "[pytest]\n")
	gitCLI(t, root, "add", ".")
	gitCLI(t, root, "commit", "-m", "chore: configure Python validation")
	gitCLI(t, root, "switch", "-c", "feature")
	writeCLIFile(t, filepath.Join(root, "test_app.py"), "def test_app(): pass\n")
	gitCLI(t, root, "add", ".")
	gitCLI(t, root, "commit", "-m", "test: cover app")

	repo, err := gitx.Discover(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	python := filepath.Join(repo.Root, "test venv", "bin", "python")
	if err := os.MkdirAll(filepath.Dir(python), 0o755); err != nil {
		t.Fatal(err)
	}
	shim := filepath.Join(t.TempDir(), "interpreter")
	if err := os.WriteFile(shim, []byte(`#!/bin/sh
touch "$0.invoked"
test "$*" = "-m pytest" && test -z "$PYTHONPATH" && test -f test_app.py && test ! -d "test venv"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shim, python); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	planCommand := newRootCommand()
	planCommand.SetOut(&output)
	planCommand.SetArgs([]string{"-C", root, "plan", "--base", "main", "--profile", "auto", "--json"})
	if err := planCommand.Execute(); err != nil {
		t.Fatal(err)
	}
	var plan reviewPlan
	if err := json.Unmarshal(output.Bytes(), &plan); err != nil {
		t.Fatal(err)
	}
	want := []string{python, "-m", "pytest"}
	if plan.Ready || !containsSubstring(plan.BlockingIssues, "--allow-unsafe-checks") || len(plan.Validation.Checks) != 1 || !slices.Equal(plan.Validation.Checks[0].Command, want) {
		t.Fatalf("plan validation = %#v, issues = %v", plan.Validation, plan.BlockingIssues)
	}
	args := []string{"-C", root, "review", "--base", "main", "--python", "test venv"}
	review := newRootCommand()
	review.SetArgs(args)
	if err := review.Execute(); err == nil || !strings.Contains(err.Error(), "--allow-unsafe-checks") {
		t.Fatalf("unauthorized review error = %v", err)
	}
	if _, err := os.Stat(python + ".invoked"); !os.IsNotExist(err) {
		t.Fatalf("unexpected interpreter invocation: %v", err)
	}
	review = newRootCommand()
	review.SetArgs(append(args, "--allow-unsafe-checks"))
	if err := review.Execute(); err != nil {
		t.Fatal(err)
	}
	run, err := record.New(repo.CommonDir).Resolve("latest")
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := record.LoadManifest(run)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Checks) != 1 || manifest.Checks[0].Status != "passed" || manifest.ReviewPolicy == nil ||
		len(manifest.ReviewPolicy.Checks) != 1 || !slices.Equal(manifest.ReviewPolicy.Checks[0].Command, want) {
		t.Fatalf("checks = %#v, policy = %#v", manifest.Checks, manifest.ReviewPolicy)
	}
	if _, err := os.Stat(python + ".invoked"); err != nil {
		t.Fatalf("did not use the venv symlink: %v", err)
	}
}

func TestPythonExecutableFollowsDirectoryBeforeParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires directory symlinks")
	}
	root := t.TempDir()
	releases := filepath.Join(root, "releases")
	if err := os.MkdirAll(filepath.Join(releases, "current"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(releases, "current"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{root, releases} {
		bin := filepath.Join(base, "env", "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(binary, filepath.Join(bin, "python")); err != nil {
			t.Fatal(err)
		}
	}
	resolved, err := filepath.EvalSymlinks(releases)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(resolved, "env", "bin", "python")
	for _, input := range []string{"link/../env", "link/../env/bin/python", root + "/link/../env"} {
		if got, err := pythonExecutable(root, input); err != nil || got != want {
			t.Errorf("pythonExecutable(%q) = %q, %v, want %q", input, got, err, want)
		}
	}
}

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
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
	want := []string{executable, "-I", "-c", snapshotPytest, repo.Root}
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
	writeApprovalFixture(t, codex, "test_app.py")
	if err := os.WriteFile(codex, []byte(`#!/bin/sh
case "$1" in
  --version) echo "codex-cli test"; exit 0 ;;
  login) echo "Logged in using ChatGPT"; exit 0 ;;
  exec) ;;
  *) exit 1 ;;
esac
while [ "$1" != "--output-last-message" ]; do shift || exit 1; done
cat "$0.report" > "$2"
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
test "$1" = "-I" && test "$2" = "-c" && test -n "$4" && test -z "$PYTHONPATH" && test -f test_app.py && test ! -d "test venv"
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
	want := []string{python, "-I", "-c", snapshotPytest, repo.Root}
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

func pythonTestEnvironment(t *testing.T, source, venv string) ([]string, string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("requires python3")
	}
	if out, err := exec.Command(python, "-m", "venv", "--without-pip", venv).CombinedOutput(); err != nil {
		t.Fatalf("create test environment: %v: %s", err, out)
	}
	cfg, _, err := applyValidationProfiles(context.Background(), gitx.Repo{Root: source}, model.Target{}, config.Defaults(), nil, venv)
	if err != nil {
		t.Fatal(err)
	}
	command := cfg.Checks[0].Command
	output, err := exec.Command(command[0], "-I", "-c", "import sysconfig; print(sysconfig.get_path('purelib'))").Output()
	if err != nil {
		t.Fatal(err)
	}
	return command, strings.TrimSpace(string(output))
}

func TestPythonCheckUsesSnapshotWithSharedEnvironment(t *testing.T) {
	main := filepath.Join(t.TempDir(), "main checkout")
	writeCLIFile(t, filepath.Join(main, "src", "sample.py"), "value = 'main'\n")
	gitCLI(t, main, "init", "-b", "main")
	gitCLI(t, main, "config", "user.name", "CORA Test")
	gitCLI(t, main, "config", "user.email", "cora@example.invalid")
	gitCLI(t, main, "add", ".")
	gitCLI(t, main, "commit", "-m", "test: add a sample Python module")
	feature := filepath.Join(t.TempDir(), "feature")
	gitCLI(t, main, "worktree", "add", "--detach", feature, "HEAD")
	writeCLIFile(t, filepath.Join(feature, "src", "sample.py"), "value = 'feature'\n")
	snapshot := t.TempDir()
	writeCLIFile(t, filepath.Join(snapshot, "src", "sample.py"), "value = 'reviewed'\n")
	venv := filepath.Join(main, ".venv")
	_, site := pythonTestEnvironment(t, main, venv)
	writeCLIFile(t, filepath.Join(site, "pytest.py"), "def main():\n    import sample, sys\n    assert sys.argv == ['-c']\n    print(sample.value)\n    return 0\n")

	ctx := context.Background()
	repo, err := gitx.Discover(ctx, feature)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, err := applyValidationProfiles(ctx, repo, model.Target{}, config.Defaults(), nil, venv)
	if err != nil {
		t.Fatal(err)
	}
	command := cfg.Checks[0].Command
	for _, root := range []string{main, feature} {
		writeCLIFile(t, filepath.Join(site, "editable.pth"), filepath.Join(root, "src")+"\n")
		cmd := exec.Command(command[0], command[1:]...)
		cmd.Dir = snapshot
		if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "reviewed" {
			t.Fatalf("shared environment pointing at %q: %v: %s", root, err, out)
		}
	}
}

func TestPythonCheckUsesSnapshotWithEditableInstall(t *testing.T) {
	source := filepath.Join(t.TempDir(), "checkout")
	snapshot := t.TempDir()
	command, site := pythonTestEnvironment(t, source, filepath.Join(source, ".venv"))
	writeCLIFile(t, filepath.Join(source, "src", "sample.py"), "value = 'original'\n")
	writeCLIFile(t, filepath.Join(snapshot, "src", "sample.py"), "value = 'reviewed'\n")
	writeCLIFile(t, filepath.Join(snapshot, "src", "logging.py"), "raise AssertionError('shadowed stdlib')\n")
	writeCLIFile(t, filepath.Join(site, "editable.pth"), filepath.Join(source, "src")+"\n")
	// Stand in for pytest so the real Python import machinery runs offline.
	writeCLIFile(t, filepath.Join(site, "pytest.py"), "def main():\n    import logging, sample\n    print(sample.value)\n    return 0\n")
	run := func() (string, error) {
		cmd := exec.Command(command[0], command[1:]...)
		cmd.Dir = snapshot
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	if got, err := run(); err != nil || got != "reviewed" {
		t.Fatalf("editable check = %q, %v", got, err)
	}
	t.Run("in-tree standard library", func(t *testing.T) {
		// Simulate a managed Python distribution under the source checkout
		// without requiring a second Python installation on the host.
		lib := filepath.Join(source, ".tools", "lib")
		writeCLIFile(t, filepath.Join(lib, "managed_runtime.py"), "value = 'toolchain'\n")
		const setup = `import sys, sysconfig
lib = sys.argv.pop()
get = sysconfig.get_path
sysconfig.get_path = lambda name: lib if name == 'stdlib' else get(name)
sys.path.insert(0, lib)
`
		cmd := exec.Command(command[0], "-I", "-c", setup+snapshotPytest, source, lib)
		cmd.Dir = snapshot
		writeCLIFile(t, filepath.Join(snapshot, "managed_runtime_test.py"), "import managed_runtime\n")
		writeCLIFile(t, filepath.Join(site, "pytest.py"), "def main():\n    import managed_runtime_test\n    return 0\n")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("managed library redirected into clone: %v: %s", err, out)
		}
		writeCLIFile(t, filepath.Join(site, "pytest.py"), "def main():\n    import logging, sample\n    print(sample.value)\n    return 0\n")
	})
	t.Run("case alias", func(t *testing.T) {
		alias := filepath.Join(filepath.Dir(source), "CHECKOUT", "src")
		if _, err := os.Stat(alias); os.IsNotExist(err) {
			t.Skip("case-sensitive filesystem")
		}
		writeCLIFile(t, filepath.Join(site, "editable.pth"), alias+"\n")
		if got, err := run(); err != nil || got != "reviewed" {
			t.Fatalf("case alias = %q, %v", got, err)
		}
	})
	t.Run("retargeted symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("requires directory symlinks")
		}
		for _, item := range []struct{ root, target string }{{source, "v1"}, {snapshot, "v2"}} {
			writeCLIFile(t, filepath.Join(item.root, item.target, "sample.py"), "value = '"+item.target+"'\n")
			if err := os.Symlink(item.target, filepath.Join(item.root, "link")); err != nil {
				t.Fatal(err)
			}
		}
		writeCLIFile(t, filepath.Join(snapshot, "v1", "sample.py"), "value = 'old'\n")
		writeCLIFile(t, filepath.Join(site, "editable.pth"), filepath.Join(source, "link")+"\n")
		if got, err := run(); err != nil || got != "v2" {
			t.Fatalf("retargeted symlink = %q, %v", got, err)
		}
	})
	writeCLIFile(t, filepath.Join(site, "editable.pth"), filepath.Join(source, "src")+"\n")
	if err := os.Remove(filepath.Join(snapshot, "src", "sample.py")); err != nil {
		t.Fatal(err)
	}
	if got, err := run(); err == nil || !strings.Contains(got, "ModuleNotFoundError") {
		t.Fatalf("deleted source fell back to original: %q, %v", got, err)
	}
	// An editable finder can bypass sys.path. Simulate that by importing
	// the original module before the bootstrap gets control.
	writeCLIFile(t, filepath.Join(site, "editable.pth"), filepath.Join(source, "src")+"\nimport sample\n")
	if got, err := run(); err == nil || !strings.Contains(got, "original checkout") {
		t.Fatalf("checkout import accepted: %q, %v", got, err)
	}
	writeCLIFile(t, filepath.Join(source, "src", "sample_ns", "data"), "original")
	writeCLIFile(t, filepath.Join(site, "editable.pth"), filepath.Join(source, "src")+"\nimport sample_ns\n")
	writeCLIFile(t, filepath.Join(site, "pytest.py"), "def main():\n    import sample_ns\n    return 0\n")
	if got, err := run(); err == nil || !strings.Contains(got, "original checkout") {
		t.Fatalf("checkout namespace accepted: %q, %v", got, err)
	}
}

func TestPythonCheckLoadedModules(t *testing.T) {
	source := t.TempDir()
	snapshot := t.TempDir()
	command, site := pythonTestEnvironment(t, source, filepath.Join(source, ".venv"))
	run := func(t *testing.T, startup, pytest string, wantBlocked bool) {
		t.Helper()
		writeCLIFile(t, filepath.Join(site, "editable.pth"), startup)
		writeCLIFile(t, filepath.Join(site, "pytest.py"), pytest)
		cmd := exec.Command(command[0], command[1:]...)
		cmd.Dir = snapshot
		out, err := cmd.CombinedOutput()
		if wantBlocked {
			if err == nil || !bytes.Contains(out, []byte("original checkout")) {
				t.Fatalf("expected source import to be rejected: %v: %s", err, out)
			}
		} else if err != nil {
			t.Fatalf("unexpected validation failure: %v: %s", err, out)
		}
	}

	t.Run("preloaded source symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("requires file symlinks")
		}
		external := filepath.Join(t.TempDir(), "external.py")
		writeCLIFile(t, external, "value = 'original'\n")
		if err := os.Symlink(external, filepath.Join(source, "linked.py")); err != nil {
			t.Fatal(err)
		}
		writeCLIFile(t, filepath.Join(snapshot, "linked.py"), "value = 'reviewed'\n")
		run(t, source+"\nimport linked\n", "def main():\n    import linked\n    assert linked.value == 'original'\n    return 0\n", true)
	})
	t.Run("source origin without file attribute", func(t *testing.T) {
		origin := filepath.Join(source, "src", "sample.py")
		writeCLIFile(t, origin, "value = 'original'\n")
		writeCLIFile(t, filepath.Join(snapshot, "sample.py"), "value = 'reviewed'\n")
		writeCLIFile(t, filepath.Join(site, "finder.py"), fmt.Sprintf(`import sys
from importlib.machinery import ModuleSpec, SourceFileLoader

class Finder:
    def find_spec(self, fullname, path, target=None):
        if fullname == "sample":
            origin = %q
            return ModuleSpec(fullname, SourceFileLoader(fullname, origin), origin=origin)

sys.meta_path.insert(0, Finder())
`, origin))
		run(t, "import finder\n", "def main():\n    import sample\n    assert '__file__' not in vars(sample)\n    return 0\n", true)
	})
	t.Run("unused lazy import", func(t *testing.T) {
		writeCLIFile(t, filepath.Join(snapshot, "optional.py"), "raise AssertionError('lazy module executed')\n")
		run(t, "", `def main():
    import sys
    from importlib.util import LazyLoader, find_spec, module_from_spec
    spec = find_spec("optional")
    spec.loader = LazyLoader(spec.loader)
    module = module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return 0
`, false)
	})
}

func TestPythonCheckAllowsNestedSnapshotAndEnvironmentAtRoot(t *testing.T) {
	source := t.TempDir()
	snapshot := filepath.Join(source, "tmp", "clone")
	_, site := pythonTestEnvironment(t, source, source)
	cfg, _, err := applyValidationProfiles(context.Background(), gitx.Repo{Root: source}, model.Target{}, config.Defaults(), nil, ".")
	if err != nil {
		t.Fatal(err)
	}
	command := cfg.Checks[0].Command
	writeCLIFile(t, filepath.Join(site, "pytest.py"), "def main():\n    import example\n    return 0\n")
	writeCLIFile(t, filepath.Join(snapshot, "example.py"), "value = 'reviewed'\n")
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = snapshot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("nested snapshot or environment library rejected: %v: %s", err, out)
	}
	if runtime.GOOS == "windows" {
		return
	}
	// The check must still reject a link inside that clone to a source file.
	writeCLIFile(t, filepath.Join(source, "original.py"), "value = 'original'\n")
	if err := os.Symlink(filepath.Join(source, "original.py"), filepath.Join(snapshot, "escaped.py")); err != nil {
		t.Fatal(err)
	}
	writeCLIFile(t, filepath.Join(site, "pytest.py"), "def main():\n    import escaped\n    print(escaped.value)\n    return 0\n")
	cmd = exec.Command(command[0], command[1:]...)
	cmd.Dir = snapshot
	if out, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(out, []byte("original checkout")) {
		t.Fatalf("link back to the source accepted: %v: %s", err, out)
	}
}

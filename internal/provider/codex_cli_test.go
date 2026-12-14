package provider

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/herikwebb/cora/internal/config"
	"github.com/herikwebb/cora/internal/model"
)

func TestCodexAppBundleLocations(t *testing.T) {
	if runtime.GOOS != "darwin" {
		if len(codexFallbackPaths()) != 0 {
			t.Fatal("app bundle discovery must be limited to macOS")
		}
		return
	}
	t.Setenv("HOME", t.TempDir())
	paths := codexFallbackPaths()
	for _, root := range []string{"/Applications", filepath.Join(os.Getenv("HOME"), "Applications")} {
		for _, name := range []string{"ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex", "ChatGPT.app/Contents/Resources/codex", "Codex.app/Contents/Resources/codex"} {
			if !slices.Contains(paths, filepath.Join(root, name)) {
				t.Errorf("missing %s in %v", name, paths)
			}
		}
	}
}

func fakeCodexCatalog(t *testing.T, version, catalog string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	path := filepath.Join(t.TempDir(), "codex")
	script := `#!/bin/sh
case "$*" in
  --version) echo 'codex-cli ` + version + `' ;;
  'debug models --bundled') echo '` + catalog + `' ;;
  *) echo unexpected > "$0.unexpected"; exit 1 ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSelectCodexPrefersModelAndEffortThenVersion(t *testing.T) {
	const catalog = `{"models":[{"slug":"gpt-6.3-astra","supported_reasoning_levels":[{"effort":"ultra"}]}]}`
	old := fakeCodexCatalog(t, "0.99.2", catalog)
	newer := fakeCodexCatalog(t, "0.177.4", catalog)
	unlisted := fakeCodexCatalog(t, "0.180.0", `{"models":[{"slug":"gpt-6-astra"}]}`)
	limited := fakeCodexCatalog(t, "0.181.0", strings.ReplaceAll(catalog, "ultra", "high"))
	unknown := fakeCodexCatalog(t, "0.200.0", "invalid")
	t.Setenv("PATH", filepath.Dir(old))
	paths, err := codexCandidates(nil, "codex", []string{newer, unlisted, limited, unknown, old})
	if err != nil || !slices.Equal(paths, []string{old, newer, unlisted, limited, unknown}) {
		t.Fatalf("paths = %v, %v", paths, err)
	}
	got, err := selectCodex(context.Background(), paths, t.TempDir(), nil, "gpt-6.3-astra", "ultra", false)
	if err != nil || got.Tool != newer || got.ToolVersion != "codex-cli 0.177.4" || got.ModelSupport != "supported" {
		t.Fatalf("selected = %+v, %v", got, err)
	}
	for _, path := range paths {
		if _, err := os.Stat(path + ".unexpected"); !os.IsNotExist(err) {
			t.Errorf("unexpected command for %s", path)
		}
	}
	got, err = selectCodex(context.Background(), paths[:2], t.TempDir(), nil, "private-model", "high", false)
	if err != nil || got.ModelSupport != "unlisted" || got.Tool != newer {
		t.Fatalf("unlisted model = %+v, %v", got, err)
	}
	for _, paths := range [][]string{{limited, unknown}, {unknown, limited, unlisted}} {
		got, err = selectCodex(t.Context(), paths, t.TempDir(), nil, "gpt-6.3-astra", "ultra", false)
		if err != nil || got.Tool != unknown || got.ModelSupport != "unknown" {
			t.Fatalf("older catalog blocked a newer CLI: %+v, %v", got, err)
		}
	}
	for _, paths := range [][]string{
		{unlisted, limited},
		{limited, fakeCodexCatalog(t, "0.200.0", `{"models":[{"slug":"another-model"}]}`)},
		{limited, fakeCodexCatalog(t, "0.181.0", "invalid")},
		{fakeCodexCatalog(t, "0.177.4", "invalid"), limited},
	} {
		got, err = selectCodex(t.Context(), paths, t.TempDir(), nil, "gpt-6.3-astra", "ultra", false)
		if err == nil || got.Tool != limited || got.ModelSupport != "unsupported" {
			t.Fatalf("missing model masked a known effort mismatch: %+v, %v", got, err)
		}
	}
	if _, err := codexCandidates(nil, "missing-wrapper", paths); err == nil {
		t.Fatal("missing custom command fell back to bundled Codex")
	}
	pinned, err := codexCandidates(nil, old, paths)
	if err != nil || !slices.Equal(pinned, []string{old}) {
		t.Fatalf("explicit path must pin the executable, got %v, %v", pinned, err)
	}
}

func TestSelectCodexDoesNotInferAbsenceFromUnreadableSlugs(t *testing.T) {
	limited := fakeCodexCatalog(t, "0.181.0", `{"models":[{"slug":"model","supported_reasoning_levels":[{"effort":"low"}]}]}`)
	for _, models := range []string{`[null]`, `[{"id":"model"}]`, `[{"slug":"other"},{"slug":" "}]`} {
		newer := fakeCodexCatalog(t, "0.200.0", `{"models":`+models+`}`)
		got, err := selectCodex(t.Context(), []string{newer, limited}, t.TempDir(), nil, "model", "high", false)
		if err != nil || got.Tool != newer || got.ModelSupport != "unknown" {
			t.Errorf("models %s: got %+v, %v", models, got, err)
		}
	}
}

func TestCodexRejectsKnownEffortMismatchBeforeReviewOrFix(t *testing.T) {
	path := fakeCodexCatalog(t, "0.177.4", `{"models":[{"slug":"model","supported_reasoning_levels":[{"effort":"high"}]}]}`)
	cfg := config.Reviewer{Command: path, Model: "model", Effort: "ultra"}
	result := (Codex{Config: cfg}).Review(context.Background(), Request{WorkDir: t.TempDir()})
	fix := RunCodexFix(context.Background(), config.AutoFix{Command: path, Model: cfg.Model, Effort: cfg.Effort}, FixRequest{RepoRoot: t.TempDir()})
	if result.Tool != path || fix.Tool != path || result.ToolVersion != "codex-cli 0.177.4" || fix.ToolVersion != result.ToolVersion {
		t.Fatalf("wrong CLI recorded: %+v, %+v", result, fix)
	}
	if result.Status != "incomplete" || fix.Status != "incomplete" || !strings.Contains(result.Error, "ultra") || result.Error != fix.Error {
		t.Fatalf("incorrect mismatch handling: %+v, %+v", result, fix)
	}
	if result.Usage != codexSetupUsage() || fix.Usage != codexSetupUsage() {
		t.Fatalf("local mismatch usage = %+v, %+v", result.Usage, fix.Usage)
	}
	if _, err := os.Stat(path + ".unexpected"); !os.IsNotExist(err) {
		t.Fatal("mismatch must stop before authentication or model calls")
	}
}

func TestSelectCodexRespectsPrereleasesAndPATHTies(t *testing.T) {
	for _, tt := range []struct {
		first, second string
		wantSecond    bool
	}{
		{"0.177.4-alpha.1", "0.177.4", true},
		{"0.177.4-alpha.2", "0.177.4-alpha.10", true},
		{"0.177.4", "0.177.4-alpha.10", false},
		{"0.177.4", "0.177.4+build", false},
		{"wrapper", "0.177.4", false},
	} {
		paths := []string{fakeCodexCatalog(t, tt.first, "invalid"), fakeCodexCatalog(t, tt.second, "invalid")}
		got, err := selectCodex(t.Context(), paths, t.TempDir(), nil, "model", "high", false)
		want := paths[0]
		if tt.wantSecond {
			want = paths[1]
		}
		if err != nil || got.Tool != want {
			t.Errorf("%s vs %s: selected %+v, %v", tt.first, tt.second, got, err)
		}
	}
}

func TestCodexModelSupportRequiresReadableLevelsForMismatch(t *testing.T) {
	for _, tt := range []struct{ levels, want string }{
		{`[]`, "unknown"}, {`[{}]`, "unknown"}, {`[null]`, "unknown"},
		{`[{"effort":" "},{"effort":"low"}]`, "unknown"},
		{`[null,{"effort":"low"}]`, "unknown"},
		{`[null,{"effort":"high"}]`, "supported"},
		{`[{"effort":42},{"effort":"high"}]`, "supported"},
		{`[{"effort":"low"}]`, "unsupported"},
	} {
		path := fakeCodexCatalog(t, "0.177.4", `{"models":[{"slug":"model","supported_reasoning_levels":`+tt.levels+`}]}`)
		if got := codexModelSupport(t.Context(), path, t.TempDir(), nil, "model", "high"); got != tt.want {
			t.Errorf("levels %s: got %q, want %q", tt.levels, got, tt.want)
		}
	}
}

func codexFixtureReport(t *testing.T) string {
	t.Helper()
	data, err := json.Marshal(model.ReviewReport{
		SchemaVersion: model.SchemaVersion, Verdict: "approve", ContextComplete: true,
		Summary: "ok", Findings: []model.Finding{}, ReviewedPaths: []string{"file"},
		OmittedPaths: []string{}, ResidualRisks: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestCodexVersionlessWrapperStillAuthenticatesBeforeReviewAndFix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	path := filepath.Join(t.TempDir(), "wrapper")
	write := func(login string) {
		t.Helper()
		script := `#!/bin/sh
case "$1" in
  --version) exit 2 ;;
  login) ` + login + ` ;;
  exec)
    while [ "$1" != "--output-last-message" ]; do shift || exit 1; done
    echo '` + codexFixtureReport(t) + `' > "$2" ;;
  *) exit 3 ;;
esac
`
		if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write("echo 'Logged in using ChatGPT'")
	if _, err := selectCodex(t.Context(), []string{path}, t.TempDir(), nil, "model", "high", false); err == nil || !strings.Contains(err.Error(), "--version") || !strings.Contains(err.Error(), "exit status 2") {
		t.Fatalf("default command hid version failure: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := checkCodex(ctx, nil, path, t.TempDir(), nil, "model", "high", false); !errors.Is(err, context.Canceled) {
		t.Fatalf("ignored caller cancellation: %v", err)
	}
	for _, tt := range []struct{ login, want string }{
		{"echo 'Logged in using ChatGPT'", ""},
		{"echo 'Not logged in: private-account' >&2; exit 1", "Not logged in"},
		{"echo 'private-account' >&2; exit 2", "exit status 2"},
	} {
		write(tt.login)
		cfg := config.Defaults()
		cfg.Reviewers.Codex.Command, cfg.AutoFix.Command = path, path
		result := (Codex{Config: cfg.Reviewers.Codex}).Review(t.Context(), Request{WorkDir: t.TempDir(), RunDir: t.TempDir(), Timeout: 5 * time.Second})
		fix := RunCodexFix(t.Context(), cfg.AutoFix, FixRequest{RepoRoot: t.TempDir(), RecordDir: t.TempDir(), Timeout: 5 * time.Second})
		if tt.want == "" {
			if result.Status != "completed" || fix.Status != "completed" || result.Auth != "chatgpt" || fix.Auth != "chatgpt" || result.ToolVersion != "" || fix.ToolVersion != "" {
				t.Fatalf("versionless wrapper: %+v %+v", result, fix)
			}
		} else if result.Status != "incomplete" || fix.Status != "incomplete" || !strings.Contains(result.Error, tt.want) || strings.Contains(result.Error, "private-account") || result.Error != fix.Error {
			t.Fatalf("unsafe or missing authentication error: %+v %+v", result, fix)
		} else if !result.Usage.APIEquivalentCostKnown || !fix.Usage.APIEquivalentCostKnown {
			t.Fatalf("login failure lost known zero cost: %+v %+v", result.Usage, fix.Usage)
		}
	}
}

func TestSelectCodexReportsLastFailedExecutableAndCause(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	var paths []string
	for _, code := range []string{"1", "3"} {
		path := filepath.Join(t.TempDir(), "codex")
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit "+code+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	got, err := selectCodex(t.Context(), paths, t.TempDir(), nil, "model", "high", false)
	if err == nil || got.Tool != paths[1] || !strings.Contains(err.Error(), got.Tool) || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("inconsistent version error for %+v: %v", got, err)
	}
}

func TestCodexAutomaticLoginTriesOnlyCompatibleAlternatives(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	dir := t.TempDir()
	cli := func(version, effort, login string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "codex")
		script := `#!/bin/sh
case "$*" in
  --version) echo 'codex-cli ` + version + `' ;;
  'debug models --bundled') echo '{"models":[{"slug":"m","supported_reasoning_levels":[{"effort":"` + effort + `"}]}]}' ;;
  'login status') echo logged >> "$0.called"; ` + login + ` ;;
  *) exit 3 ;;
esac
`
		if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	ok := "echo 'Logged in using ChatGPT'"
	old := cli("0.177.4", "ultra", ok)
	bundle := cli("0.179.0", "ultra", "echo 'Not logged in' >&2; exit 1")
	ambiguous := cli("0.178.2", "ultra", "echo 'Logged in using an API key'; echo 'Using CLI from ChatGPT.app' >&2")
	loggedOut := cli("0.178.1", "ultra", "echo 'Login failed' >&2")
	billed := cli("0.178.0", "ultra", "echo 'Logged in using an API key - sk-masked...user' >&2")
	incompatible := cli("0.180.0", "high", ok)
	selection, err := selectCodex(t.Context(), []string{old, bundle, ambiguous, loggedOut, billed, incompatible}, dir, nil, "m", "ultra", false)
	if err != nil || selection.Tool != bundle {
		t.Fatalf("selection = %+v, %v", selection, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := selection.authenticate(ctx, dir, nil, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("authentication ignored cancellation: %v", err)
	}
	if got, err := checkCodex(t.Context(), nil, bundle, dir, nil, "m", "ultra", false); err == nil || got.Tool != bundle || !strings.Contains(err.Error(), "Not logged in") {
		t.Fatalf("pinned CLI did not keep its own failure: %+v, %v", got, err)
	}
	for _, path := range []string{old, ambiguous, loggedOut, billed} {
		if _, err := os.Stat(path + ".called"); !os.IsNotExist(err) {
			t.Fatalf("unexpected fallback to %s", path)
		}
	}
	if got, err := selection.authenticate(t.Context(), dir, nil, true); err != nil || got.Tool != billed || got.Auth != "api-or-other" {
		t.Fatalf("billing-enabled fallback = %+v, %v", got, err)
	}
	if got, err := selection.authenticate(t.Context(), dir, nil, false); err != nil || got.Tool != old || got.Auth != "chatgpt" || got.ToolVersion != "codex-cli 0.177.4" {
		t.Fatalf("subscription fallback = %+v, %v", got, err)
	}
	selection, err = selectCodex(t.Context(), []string{incompatible, bundle, billed}, dir, nil, "m", "ultra", false)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := selection.authenticate(t.Context(), dir, nil, false); err == nil || got.Tool != bundle || !strings.Contains(err.Error(), "Not logged in") {
		t.Fatalf("exhausted alternatives should keep the preferred CLI diagnostic: %+v, %v", got, err)
	}
	if _, err := os.Stat(incompatible + ".called"); !os.IsNotExist(err) {
		t.Fatal("tried incompatible CLI")
	}
}

func TestCodexCandidatesExcludeCheckoutAndWorkspaceBundles(t *testing.T) {
	trusted := fakeCodexCatalog(t, "0.177.4", `{"models":[{"slug":"m"}]}`)
	t.Setenv("PATH", filepath.Dir(trusted))
	source, workspace, external := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", source)
	t.Chdir(external)
	marker := filepath.Join(external, "ran")
	makeBundle := func(home string) string {
		t.Helper()
		path := filepath.Join(home, "Applications", "Codex.app", "Contents", "Resources", "codex")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\necho ran > '"+marker+"'\nexit 2\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	homeBundle := makeBundle(source)
	if runtime.GOOS == "darwin" && !slices.Contains(codexFallbackPaths(), homeBundle) {
		t.Fatal("fixture does not match home bundle discovery")
	}
	workspaceBundle := makeBundle(workspace)
	alias := filepath.Join(external, "alias")
	if err := os.Symlink(workspaceBundle, alias); err != nil {
		t.Fatal(err)
	}
	// A branch-controlled intermediate link can point at a trusted binary.
	inside, outside := filepath.Join(source, "link"), filepath.Join(external, "link")
	if err := os.Symlink(trusted, inside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(inside, outside); err != nil {
		t.Fatal(err)
	}
	roots := reviewerRoots{source, workspace}
	paths, err := codexCandidates(roots, "codex", []string{homeBundle, workspaceBundle, alias, outside, makeBundle(".")})
	if err != nil || !slices.Equal(paths, []string{trusted}) {
		t.Fatalf("untrusted candidates: %v, %v", paths, err)
	}
	if got, err := selectCodex(t.Context(), paths, workspace, nil, "m", "", false); err != nil || got.Tool != trusted {
		t.Fatalf("trusted PATH candidate failed: %+v, %v", got, err)
	}
	for _, path := range []string{homeBundle, workspaceBundle, alias, outside} {
		cfg := config.Reviewer{Command: path, Model: "m"}
		result := (Codex{Config: cfg}).Review(t.Context(), Request{RepoRoot: source, WorkDir: workspace})
		if !strings.Contains(result.Error, "outside the reviewed checkout") {
			t.Errorf("unsafe pin %q: %+v", path, result)
		}
	}
	t.Setenv("PATH", strings.Join([]string{source, workspace, ".", filepath.Dir(trusted)}, string(os.PathListSeparator)))
	if !slices.Contains(reviewerEnvironment(roots, false, ""), "PATH="+filepath.Dir(trusted)) {
		t.Fatal("provider PATH includes checkout or workspace directories")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("probed a checkout-provided bundle")
	}
}

func TestCodexLoginRequiresAffirmativeSubscription(t *testing.T) {
	for _, login := range []string{"Using API key (not ChatGPT)", "Not logged in using ChatGPT", "ChatGPT", "Logged in using ChatGPT\nUsing API key"} {
		if codexUsesChatGPT([]byte(login), nil) {
			t.Errorf("accepted ambiguous login %q", login)
		}
	}
	if codexUsesChatGPT([]byte("Logged in using ChatGPT"), []byte("Using API key")) {
		t.Fatal("accepted conflicting channels")
	}
}

func TestSelectCodexReturnsCallerDeadlineDuringLastCatalogProbe(t *testing.T) {
	limited := fakeCodexCatalog(t, "0.181.0", `{"models":[{"slug":"m","supported_reasoning_levels":[{"effort":"low"}]}]}`)
	slow := filepath.Join(t.TempDir(), "codex")
	script := `#!/bin/sh
case "$*" in
  --version) echo 'codex-cli 0.177.4' ;;
  'debug models --bundled') echo started > "$0.called"; exec /bin/sleep 30 ;;
  *) exit 3 ;;
esac
`
	if err := os.WriteFile(slow, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	got, err := selectCodex(ctx, []string{limited, slow}, t.TempDir(), nil, "m", "high", false)
	if !errors.Is(err, context.DeadlineExceeded) || got.Tool != slow {
		t.Fatalf("catalog deadline hidden by an earlier mismatch: %+v, %v", got, err)
	}
	if _, err := os.Stat(slow + ".called"); err != nil {
		t.Fatal("last catalog probe was never reached")
	}
}

func TestCodexAPILoginRequiresPositiveStatus(t *testing.T) {
	for _, test := range []struct {
		stdout, stderr string
		want           bool
	}{
		{"API key", "", true},
		{"", "Logged in using an API key", true},
		{"Using API key", "", true},
		{"", "Login failed", false},
		{"Unauthenticated", "", false},
		{"", "", false},
		{"Logged in: false", "", false},
		{"Logged in using ChatGPT", "API key", false},
		{"API key", "Login failed", false},
	} {
		if got := codexUsesAPIKey([]byte(test.stdout), []byte(test.stderr)); got != test.want {
			t.Errorf("API login (%q, %q) = %t", test.stdout, test.stderr, got)
		}
	}
}

func TestCodexValidatesTheInterpreterSelectedByEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture and symlinks")
	}
	source, workspace, external := t.TempDir(), t.TempDir(), t.TempDir()
	marker := filepath.Join(external, "executed")
	wrapper := filepath.Join(external, "wrapper")
	script := `#!/usr/bin/env node
case "$1" in
  --version) echo wrapper ;;
  login) echo "Logged in using ChatGPT" ;;
  *) exit 7 ;;
esac
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{source, workspace} {
		bin := t.TempDir()
		node := filepath.Join(root, "node")
		if err := os.WriteFile(node, []byte("#!/bin/sh\necho ran > '"+marker+"'\nexit 2\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(node, filepath.Join(bin, "node")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
		cfg := config.Reviewer{Command: wrapper}
		result := (Codex{Config: cfg}).Review(t.Context(), Request{RepoRoot: source, WorkDir: workspace})
		fix := RunCodexFix(t.Context(), config.AutoFix{Command: wrapper}, FixRequest{RepoRoot: root})
		if !strings.Contains(result.Error, "outside the reviewed checkout") || !strings.Contains(fix.Error, "outside the reviewed checkout") {
			t.Errorf("interpreter at %s: review=%+v fix=%+v", node, result, fix)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("executed a checkout interpreter")
	}
	// Directory entries excluded from the child PATH must also be ignored
	// during validation, leaving the external interpreter available.
	if err := os.WriteFile(filepath.Join(external, "node"), []byte("#!/bin/sh\nexec /bin/sh \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", strings.Join([]string{source, workspace, external}, string(os.PathListSeparator)))
	env := reviewerEnvironment(reviewerRoots{source, workspace}, false, "")
	if got, err := checkCodex(t.Context(), reviewerRoots{source, workspace}, wrapper, workspace, env, "", "", false); err != nil || got.Auth != "chatgpt" {
		t.Fatalf("trusted interpreter rejected: %+v, %v", got, err)
	}
}

func TestCodexDeadlineIdentifiesInterruptedExecutable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	for _, phase := range []string{"first version", "next version", "fallback login"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			earlier := fakeCodexCatalog(t, "0.177.4", "invalid")
			slow := filepath.Join(t.TempDir(), "codex")
			if err := os.WriteFile(slow, []byte("#!/bin/sh\necho \"$*\" > \"$0.called\"\nexec /bin/sleep 10\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			want := "--version"
			var got CLIStatus
			var err error
			if phase == "fallback login" {
				want = "login status"
				selection := codexSelection{CLIStatus: CLIStatus{Tool: earlier}, alternatives: []CLIStatus{{Tool: slow}}}
				got, err = selection.authenticate(ctx, dir, nil, false)
			} else {
				paths := []string{slow}
				if phase == "next version" {
					paths = []string{earlier, slow}
				}
				selection, lookupErr := selectCodex(ctx, paths, dir, nil, "m", "high", false)
				got, err = selection.CLIStatus, lookupErr
			}
			if !errors.Is(err, context.DeadlineExceeded) || got.Tool != slow {
				t.Fatalf("deadline associated with wrong executable: %+v, %v", got, err)
			}
			if called, err := os.ReadFile(slow + ".called"); err != nil || strings.TrimSpace(string(called)) != want {
				t.Fatalf("expected interrupted %q, got %q, %v", want, called, err)
			}
		})
	}
}

func TestCodexDiscoveryExcludesWrappersWithUnsafeInterpreterFallbacks(t *testing.T) {
	bundle := fakeCodexCatalog(t, "0.177.4", "invalid")
	root, first, second := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "node"), []byte("#!/bin/sh\nexit 2\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "node"), filepath.Join(second, "node")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin/env", filepath.Join(first, "env")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", strings.Join([]string{first, second}, string(os.PathListSeparator)))
	blocked := filepath.Join(first, "blocked")
	if err := os.WriteFile(blocked, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ command, interpreter string }{
		{"node", blocked}, {"node", "/bin/sh"}, {"-S env node", "/bin/sh"},
	} {
		if err := os.WriteFile(filepath.Join(first, "node"), []byte("#!"+tc.interpreter+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(first, "codex"), []byte("#!/usr/bin/env "+tc.command+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		paths, err := codexCandidates(reviewerRoots{root}, "codex", []string{bundle})
		if err != nil || !slices.Equal(paths, []string{bundle}) {
			t.Fatalf("unsafe wrapper %v reached the probe list: %v, %v", tc, paths, err)
		}
	}
}

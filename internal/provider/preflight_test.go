package provider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/herikwebb/cora/internal/config"
)

func TestPreflightPinnedRelativeWrapperStillChecksAuthWithoutVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	t.Chdir(t.TempDir())
	writeWrapper := func(auth string) {
		t.Helper()
		if err := os.WriteFile("wrapper", []byte(`#!/bin/sh
case "$*" in
  --version) exit 1 ;;
  'login status') echo '`+auth+`' ;;
  exec) echo unexpected > "$0.executed"; exit 4 ;;
  *) exit 3 ;;
esac
`), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Reviewer{Command: "./wrapper", Model: "custom"}
	writeWrapper("Logged in using ChatGPT")
	status, err := Preflight(context.Background(), nil, "codex", cfg, false)
	if err != nil || !filepath.IsAbs(status.Tool) || status.ModelSupport != "unknown" || status.Auth != "chatgpt" {
		t.Fatalf("wrapper status = %+v, %v", status, err)
	}
	for _, login := range []string{"Using API key", "Using API key (not ChatGPT)", "Not logged in using ChatGPT", "ChatGPT", "Logged in using ChatGPT\nUsing API key"} {
		writeWrapper(login)
		if _, err := Preflight(t.Context(), nil, "codex", cfg, false); err == nil {
			t.Fatalf("preflight accepted ambiguous login %q", login)
		}
		result := (Codex{Config: cfg}).Review(t.Context(), Request{WorkDir: t.TempDir(), RunDir: t.TempDir(), Timeout: time.Second})
		fix := RunCodexFix(t.Context(), config.AutoFix{Command: cfg.Command}, FixRequest{RepoRoot: t.TempDir(), RecordDir: t.TempDir(), Timeout: time.Second})
		if !strings.Contains(result.Error, "refusing possible API billing") || fix.Error != result.Error {
			t.Fatalf("login %q: review=%+v fix=%+v", login, result, fix)
		}
		if _, err := os.Stat("wrapper.executed"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("executed despite ambiguous status %q", login)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Preflight(ctx, nil, "codex", cfg, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled preflight = %v", err)
	}
}

func TestPreflightChecksIsolatedGeminiSessionAndVersion(t *testing.T) {
	geminiTestAuth(t)
	cfg := config.Defaults().Reviewers.Gemini
	cfg.Command = geminiTestCLI(t, "0.45.0", "exit 99")
	if _, err := Preflight(context.Background(), nil, "gemini", cfg, false); err == nil || !strings.Contains(err.Error(), "0.46.0") {
		t.Fatalf("unsupported Gemini version = %v", err)
	}
	script := `#!/bin/sh
[ "$*" = "--version" ] && [ -f "$HOME/.gemini/oauth_creds.json" ] || exit 91
[ -z "$OPENAI_API_KEY" ] && [ ! -e source/.git ] || exit 92
echo "$HOME" > "$0.home"
echo '0.46.0'
`
	if err := os.WriteFile(cfg.Command, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENAI_API_KEY", "unrelated")
	status, err := Preflight(context.Background(), nil, "gemini", cfg, false)
	if err != nil || status.Auth != "google-oauth" || status.ModelSupport != "unknown" {
		t.Fatalf("Gemini preflight = %+v, %v", status, err)
	}
	home, err := os.ReadFile(cfg.Command + ".home")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(strings.TrimSpace(string(home))); !os.IsNotExist(err) {
		t.Fatal("Gemini preflight left temporary credentials behind")
	}
}

func TestPinnedWrapperPreservesParentAfterDirectorySymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell fixtures and symlinks")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll("releases/v1", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("releases/v1", "current"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("reviewer", []byte("#!/bin/sh\necho wrong > wrong-marker\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("releases/reviewer", []byte(`#!/bin/sh
case "$*" in
  --version) echo 'wrapper' ;;
  'login status') echo 'Logged in using ChatGPT' ;;
  *) exit 9 ;;
esac
`), 0o700); err != nil {
		t.Fatal(err)
	}
	const relative = "current/../reviewer"
	for _, path := range []string{relative, dir + "/" + relative} {
		status, err := Preflight(t.Context(), []string{t.TempDir()}, "codex", config.Reviewer{Command: path}, false)
		if err != nil || status.Auth != "chatgpt" || !filepath.IsAbs(status.Tool) {
			t.Fatalf("pinned %q resolved to %+v, %v", path, status, err)
		}
		if filepath.IsAbs(path) && status.Tool != path {
			t.Fatalf("changed absolute pin %q to %q", path, status.Tool)
		}
	}
}

func TestProviderExecutablesMustBeOutsideCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell fixtures and symlinks")
	}
	root, external := t.TempDir(), t.TempDir()
	wrapper := filepath.Join(root, "reviewer")
	marker := filepath.Join(external, "ran")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\necho ran > '"+marker+"'\nexit 2\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(external, "link")
	if err := os.Symlink(wrapper, link); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(external, "external")
	if err := os.WriteFile(outside, []byte("#!/bin/sh\nexit 2\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	insideLink := filepath.Join(root, "link")
	if err := os.Symlink(outside, insideLink); err != nil {
		t.Fatal(err)
	}
	// The entry point and final target are both trusted. The branch
	// still controls an intermediate file or directory link.
	chain := filepath.Join(external, "chain")
	if err := os.Symlink(insideLink, chain); err != nil {
		t.Fatal(err)
	}
	insideDir := filepath.Join(root, "bin")
	if err := os.Symlink(external, insideDir); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(external, "alias")
	relative, err := filepath.Rel(external, insideDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(relative, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root)
	for _, command := range []string{wrapper, link, insideLink, "reviewer", chain, filepath.Join(alias, "external")} {
		cfg := config.Reviewer{Command: command, Model: "model", MaxTurns: 5}
		request := Request{RepoRoot: root, WorkDir: t.TempDir(), RunDir: t.TempDir(), Timeout: time.Second}
		for _, adapter := range []Adapter{Codex{Config: cfg}, Claude{Config: cfg}, Gemini{Config: cfg}} {
			if _, err := Preflight(t.Context(), []string{root}, adapter.Name(), cfg, false); err == nil || !strings.Contains(err.Error(), "outside the reviewed checkout") {
				t.Errorf("%s accepted checkout command %q at preflight: %v", adapter.Name(), command, err)
			}
			if result := adapter.Review(t.Context(), request); !strings.Contains(result.Error, "outside the reviewed checkout") {
				t.Errorf("%s accepted checkout command %q at review: %+v", adapter.Name(), command, result)
			}
		}
		fix := RunCodexFix(t.Context(), config.AutoFix{Command: command}, FixRequest{RepoRoot: root, RecordDir: t.TempDir(), Timeout: time.Second})
		if !strings.Contains(fix.Error, "outside the reviewed checkout") {
			t.Errorf("auto-fix accepted checkout command %q: %+v", command, fix)
		}
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("ran the checkout's executable")
	}
}

func TestTrustedWrapperOutsideCheckoutViaParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	parent := t.TempDir()
	root := filepath.Join(parent, "checkout")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	if err := os.WriteFile("../wrapper", []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := absoluteCommand(reviewerRoots{root}, "../wrapper"); err != nil {
		t.Fatal(err)
	}
}

func TestProvidersExcludeCheckoutInterpretersFromPATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture and symlinks")
	}
	geminiTestAuth(t)
	root, external := t.TempDir(), t.TempDir()
	marker := filepath.Join(root, "node.ran")
	if err := os.WriteFile(filepath.Join(root, "node"), []byte("#!/bin/sh\necho ran > '"+marker+"'\nexit 2\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(external, "node"), []byte("#!/bin/sh\nexec /bin/sh \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(external, "project")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", strings.Join([]string{".", "", root, alias, external}, string(os.PathListSeparator)))
	wrapper := filepath.Join(external, "wrapper")
	script := `#!/usr/bin/env node
case "$1" in
  --version) echo '0.46.0' ;;
  login) echo 'Logged in using ChatGPT' ;;
  auth) echo '{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","subscriptionType":"max"}' ;;
  exec)
    while [ "$1" != "--output-last-message" ]; do shift || exit 1; done
    echo '` + codexFixtureReport(t) + `' > "$2" ;;
  *) exit 3 ;;
esac
`
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.Reviewers.Codex.Command, cfg.AutoFix.Command = wrapper, wrapper
	for _, name := range []string{"codex", "claude", "gemini"} {
		if status, err := Preflight(t.Context(), []string{root}, name, config.Reviewer{Command: wrapper}, false); err != nil || status.ToolVersion != "0.46.0" {
			t.Errorf("%s preflight used the wrong interpreter: %+v, %v", name, status, err)
		}
	}
	result := (Codex{Config: cfg.Reviewers.Codex}).Review(t.Context(), Request{RepoRoot: root, WorkDir: t.TempDir(), RunDir: t.TempDir(), Timeout: 5 * time.Second})
	fix := RunCodexFix(t.Context(), cfg.AutoFix, FixRequest{RepoRoot: root, RecordDir: t.TempDir(), Timeout: 5 * time.Second})
	if result.Status != "completed" || fix.Status != "completed" {
		t.Errorf("trusted interpreter failed: review=%+v, fix=%+v", result, fix)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("executed a checkout-provided interpreter")
	}
	t.Setenv("PATH", root)
	if env := reviewerEnvironment(reviewerRoots{root}, false, ""); !slices.Contains(env, "PATH="+os.DevNull) {
		t.Fatal("empty PATH could search the checkout")
	}
}

func TestProviderRejectsExternalWrappersUsingCheckoutInterpreters(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture and symlinks")
	}
	root, external := t.TempDir(), t.TempDir()
	node := filepath.Join(root, "node")
	marker := filepath.Join(external, "executed")
	if err := os.WriteFile(node, []byte("#!/bin/sh\necho ran > '"+marker+"'\nexit 7\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(external, "node")
	if err := os.Symlink(node, alias); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(external, "script")
	if err := os.WriteFile(nested, []byte("#!/usr/bin/env node\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", external)
	for _, interpreter := range []string{node, alias, "/usr/bin/env node", "/usr/bin/env -S node --flag", nested} {
		wrapper := filepath.Join(external, "wrapper")
		if err := os.WriteFile(wrapper, []byte("#!"+interpreter+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		cfg := config.Reviewer{Command: wrapper, Model: "model", MaxTurns: 5}
		for _, name := range []string{"codex", "claude", "gemini"} {
			if _, err := Preflight(t.Context(), []string{root}, name, cfg, false); err == nil || !strings.Contains(err.Error(), "outside the reviewed checkout") {
				t.Errorf("%s accepted interpreter %q: %v", name, interpreter, err)
			}
		}
		result := (Codex{Config: cfg}).Review(t.Context(), Request{RepoRoot: t.TempDir(), WorkDir: root})
		fix := RunCodexFix(t.Context(), config.AutoFix{Command: wrapper}, FixRequest{RepoRoot: root})
		if !strings.Contains(result.Error, "outside the reviewed checkout") || !strings.Contains(fix.Error, "outside the reviewed checkout") {
			t.Errorf("interpreter %q review=%+v fix=%+v", interpreter, result, fix)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("executed the checkout interpreter")
	}
}

func TestProviderRejectsNestedEnvAndUnsafeFallbacks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture and symlinks")
	}
	root, bin, fallback := t.TempDir(), t.TempDir(), t.TempDir()
	marker := filepath.Join(bin, "ran")
	write := func(path, script string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(script), mode); err != nil {
			t.Fatal(err)
		}
	}
	node := filepath.Join(root, "node")
	write(node, "#!/bin/sh\necho ran > '"+marker+"'\nexit 7\n", 0o700)
	if err := os.Symlink(node, filepath.Join(fallback, "node")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/usr/bin/env", filepath.Join(bin, "env")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", strings.Join([]string{bin, fallback}, string(os.PathListSeparator)))
	cfg := config.Reviewer{Command: filepath.Join(bin, "wrapper")}
	write(cfg.Command, "#!/usr/bin/env -S env node\n", 0o700)
	if _, err := Preflight(t.Context(), []string{root}, "codex", cfg, false); err == nil || !strings.Contains(err.Error(), "nested env") {
		t.Fatalf("accepted nested env: %v", err)
	}
	write(cfg.Command, "#!/usr/bin/env node\n", 0o700)
	blocked := filepath.Join(bin, "blocked")
	write(blocked, "#!/bin/sh\n", 0o600)
	for _, interpreter := range []string{blocked, "/bin/sh"} {
		write(filepath.Join(bin, "node"), "#!"+interpreter+"\necho ran > '"+marker+"'\n", 0o700)
		if _, err := Preflight(t.Context(), []string{root}, "codex", cfg, false); err == nil {
			t.Fatalf("accepted unverified fallback after %s", interpreter)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("executed an interpreter before checking all fallback paths")
	}
}

func TestGeminiPreflightRequiresAbsoluteExternalScratchSpace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture and symlinks")
	}
	geminiTestAuth(t)
	root, parent := t.TempDir(), t.TempDir()
	t.Chdir(parent)
	if err := os.Mkdir("scratch", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, "alias"); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults().Reviewers.Gemini
	cfg.Command = filepath.Join(parent, "gemini")
	script := `#!/bin/sh
echo "$HOME" >> "$0.called"
case "$HOME" in /*) ;; *) exit 2 ;; esac
[ "$*" = "--version" ] && [ -f "$HOME/.gemini/oauth_creds.json" ] || exit 3
echo '0.46.0'
`
	if err := os.WriteFile(cfg.Command, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{root, "alias"} {
		t.Setenv("TMPDIR", dir)
		if _, err := Preflight(t.Context(), []string{root}, "gemini", cfg, false); err == nil || !strings.Contains(err.Error(), "temporary directory") {
			t.Fatalf("accepted checkout-local TMPDIR %q: %v", dir, err)
		}
	}
	if _, err := os.Stat(cfg.Command + ".called"); !os.IsNotExist(err) {
		t.Fatal("Gemini ran with a checkout-local temporary directory")
	}
	t.Setenv("TMPDIR", "scratch")
	if status, err := Preflight(t.Context(), []string{root}, "gemini", cfg, false); err != nil || status.Auth != "google-oauth" {
		t.Fatalf("relative external TMPDIR: %+v, %v", status, err)
	}
	if entries, err := os.ReadDir("scratch"); err != nil || len(entries) != 0 {
		t.Fatalf("preflight left a session behind: %v, %v", entries, err)
	}
}

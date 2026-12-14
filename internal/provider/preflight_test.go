package provider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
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
	status, err := Preflight(context.Background(), "", "codex", cfg, false)
	if err != nil || !filepath.IsAbs(status.Tool) || status.ModelSupport != "unknown" || status.Auth != "chatgpt" {
		t.Fatalf("wrapper status = %+v, %v", status, err)
	}
	for _, login := range []string{"Using API key", "Using API key (not ChatGPT)", "Not logged in using ChatGPT", "ChatGPT", "Logged in using ChatGPT\nUsing API key"} {
		writeWrapper(login)
		if _, err := Preflight(t.Context(), "", "codex", cfg, false); err == nil {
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
	if codexUsesChatGPT([]byte("Logged in using ChatGPT"), []byte("Using API key")) {
		t.Fatal("accepted conflicting channels")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Preflight(ctx, "", "codex", cfg, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled preflight = %v", err)
	}
}

func TestPreflightChecksIsolatedGeminiSessionAndVersion(t *testing.T) {
	geminiTestAuth(t)
	cfg := config.Defaults().Reviewers.Gemini
	cfg.Command = geminiTestCLI(t, "0.45.0", "exit 99")
	if _, err := Preflight(context.Background(), "", "gemini", cfg, false); err == nil || !strings.Contains(err.Error(), "0.46.0") {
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
	status, err := Preflight(context.Background(), "", "gemini", cfg, false)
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
		status, err := Preflight(t.Context(), t.TempDir(), "codex", config.Reviewer{Command: path}, false)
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
	t.Setenv("PATH", root)
	for _, command := range []string{wrapper, link, insideLink, "reviewer"} {
		cfg := config.Reviewer{Command: command, Model: "model", MaxTurns: 5}
		request := Request{RepoRoot: root, WorkDir: t.TempDir(), RunDir: t.TempDir(), Timeout: time.Second}
		for _, adapter := range []Adapter{Codex{Config: cfg}, Claude{Config: cfg}, Gemini{Config: cfg}} {
			if _, err := Preflight(t.Context(), root, adapter.Name(), cfg, false); err == nil || !strings.Contains(err.Error(), "outside the reviewed checkout") {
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

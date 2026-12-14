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
	status, err := Preflight(context.Background(), "codex", cfg, false)
	if err != nil || !filepath.IsAbs(status.Tool) || status.ModelSupport != "unknown" || status.Auth != "chatgpt" {
		t.Fatalf("wrapper status = %+v, %v", status, err)
	}
	for _, login := range []string{"Using API key", "Using API key (not ChatGPT)", "Not logged in using ChatGPT", "ChatGPT", "Logged in using ChatGPT\nUsing API key"} {
		writeWrapper(login)
		if _, err := Preflight(t.Context(), "codex", cfg, false); err == nil {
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
	if _, err := Preflight(ctx, "codex", cfg, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled preflight = %v", err)
	}
}

func TestPreflightChecksIsolatedGeminiSessionAndVersion(t *testing.T) {
	geminiTestAuth(t)
	cfg := config.Defaults().Reviewers.Gemini
	cfg.Command = geminiTestCLI(t, "0.45.0", "exit 99")
	if _, err := Preflight(context.Background(), "gemini", cfg, false); err == nil || !strings.Contains(err.Error(), "0.46.0") {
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
	status, err := Preflight(context.Background(), "gemini", cfg, false)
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

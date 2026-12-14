package provider

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/herikwebb/cora/internal/config"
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
	paths, err := codexCandidates("codex", []string{newer, unlisted, limited, unknown, old})
	if err != nil || !slices.Equal(paths, []string{old, newer, unlisted, limited, unknown}) {
		t.Fatalf("paths = %v, %v", paths, err)
	}
	got, err := selectCodex(context.Background(), paths, t.TempDir(), nil, "gpt-6.3-astra", "ultra")
	if err != nil || got.Tool != newer || got.ToolVersion != "codex-cli 0.177.4" || got.ModelSupport != "supported" {
		t.Fatalf("selected = %+v, %v", got, err)
	}
	for _, path := range paths {
		if _, err := os.Stat(path + ".unexpected"); !os.IsNotExist(err) {
			t.Errorf("unexpected command for %s", path)
		}
	}
	got, err = selectCodex(context.Background(), paths[:2], t.TempDir(), nil, "private-model", "high")
	if err != nil || got.ModelSupport != "unlisted" || got.Tool != newer {
		t.Fatalf("unlisted model = %+v, %v", got, err)
	}
	got, err = selectCodex(context.Background(), []string{unlisted, limited, unknown}, t.TempDir(), nil, "gpt-6.3-astra", "ultra")
	if err == nil || got.Tool != limited || got.ModelSupport != "unsupported" {
		t.Fatalf("missing model masked a known effort mismatch: %+v, %v", got, err)
	}
	if _, err := codexCandidates("missing-wrapper", paths); err == nil {
		t.Fatal("missing custom command fell back to bundled Codex")
	}
	pinned, err := codexCandidates(old, paths)
	if err != nil || !slices.Equal(pinned, []string{old}) {
		t.Fatalf("explicit path must pin the executable, got %v, %v", pinned, err)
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
	if _, err := os.Stat(path + ".unexpected"); !os.IsNotExist(err) {
		t.Fatal("mismatch must stop before authentication or model calls")
	}
}

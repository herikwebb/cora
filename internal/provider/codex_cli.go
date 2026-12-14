package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	processx "github.com/herikwebb/cora/internal/process"
	"golang.org/x/mod/semver"
)

func codexFallbackPaths() []string {
	if runtime.GOOS != "darwin" {
		return nil
	}
	dirs := []string{"/Applications"}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, "Applications"))
	}
	var paths []string
	for _, dir := range dirs {
		for _, app := range []string{"ChatGPT.app", "Codex.app"} {
			resources := filepath.Join(dir, app, "Contents", "Resources")
			paths = append(paths,
				filepath.Join(resources, "codex-cli", "CodexCLI.app", "Contents", "MacOS", "codex"),
				filepath.Join(resources, "codex"))
		}
	}
	return paths
}

// A custom command or an explicit path pins the executable. Only the default
// command opts in to discovery, and only the first PATH entry is trusted.
func codexCandidates(repoRoot, command string, bundles []string) ([]string, error) {
	path, err := absoluteCommand(repoRoot, command)
	var paths []string
	if err == nil {
		paths = append(paths, path)
	}
	if command == "codex" {
		for _, bundle := range bundles {
			if candidate, lookupErr := absoluteCommand(repoRoot, bundle); lookupErr == nil && !slices.Contains(paths, candidate) {
				paths = append(paths, candidate)
			}
		}
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("find Codex CLI: %w", err)
	}
	return paths, nil
}

func codexVersion(version string) string {
	fields := strings.Fields(version)
	if len(fields) < 2 || fields[0] != "codex-cli" || strings.Count(fields[1], ".") < 2 {
		return ""
	}
	v := "v" + fields[1]
	if !semver.IsValid(v) {
		return ""
	}
	return v
}

func codexModelSupport(ctx context.Context, path, dir string, env []string, model, effort string) string {
	if model == "" {
		return "unknown"
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// --bundled reads this executable's own catalog without refreshing it
	// or trusting a model cache populated by a different installation.
	data, _, result := processx.Capture(ctx, path, dir, env, "debug", "models", "--bundled")
	var catalog struct {
		Models []struct {
			Slug   string            `json:"slug"`
			Levels []json.RawMessage `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	if result.Err != nil || json.Unmarshal(data, &catalog) != nil || len(catalog.Models) == 0 {
		return "unknown"
	}
	for _, entry := range catalog.Models {
		if entry.Slug != model {
			continue
		}
		if effort == "" {
			return "supported"
		}
		complete := len(entry.Levels) > 0
		for _, raw := range entry.Levels {
			var level struct {
				Effort string `json:"effort"`
			}
			if json.Unmarshal(raw, &level) != nil || strings.TrimSpace(level.Effort) == "" {
				complete = false
				continue
			}
			if level.Effort == effort {
				return "supported"
			}
		}
		if !complete {
			return "unknown"
		}
		return "unsupported"
	}
	// Remote and API models may be available before they ship in the CLI.
	return "unlisted"
}

func selectCodex(ctx context.Context, paths []string, dir string, env []string, model, effort string, pinned bool) (CLIStatus, error) {
	var selected, newestUnknown CLIStatus
	var newest string
	var versionErr error
	// An older CLI missing the model entirely must never mask an explicit
	// incompatibility in a CLI that knows the model.
	rank := map[string]int{"supported": 3, "unsupported": 2, "unknown": 1, "unlisted": 1}
	for _, path := range paths {
		versionCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		out, _, result := processx.Capture(versionCtx, path, dir, env, "--version")
		cancel()
		if err := ctx.Err(); err != nil {
			return selected, err
		}
		if result.Err != nil {
			// An explicitly selected wrapper may only support login and
			// exec. Never skip its login check or ignore caller cancellation.
			if pinned && (result.ExitCode > 0 || errors.Is(result.Err, context.DeadlineExceeded)) {
				return CLIStatus{Tool: path, ModelSupport: "unknown"}, nil
			}
			versionErr = fmt.Errorf("could not run Codex --version with %s: %w", path, result.Err)
			continue
		}
		candidate := CLIStatus{Tool: path, ToolVersion: strings.TrimSpace(string(out)), ModelSupport: "unknown"}
		version := codexVersion(candidate.ToolVersion)
		// Avoid invoking additional subcommands on unrecognized wrappers.
		if version != "" {
			candidate.ModelSupport = codexModelSupport(ctx, path, dir, env, model, effort)
		}
		if candidate.ModelSupport == "unknown" && semver.Compare(version, codexVersion(newestUnknown.ToolVersion)) > 0 {
			newestUnknown = candidate
		}
		if rank[candidate.ModelSupport] > rank[selected.ModelSupport] ||
			(rank[candidate.ModelSupport] == rank[selected.ModelSupport] && newest != "" && semver.Compare(version, newest) > 0) {
			selected, newest = candidate, version
		}
	}
	if selected.Tool == "" {
		return CLIStatus{Tool: paths[0], ModelSupport: "unknown"}, versionErr
	}
	if selected.ModelSupport == "unsupported" {
		// A newer release may use an unfamiliar catalog format. In that
		// case the older CLI's effort list cannot rule out support.
		if semver.Compare(codexVersion(newestUnknown.ToolVersion), newest) > 0 {
			return newestUnknown, ctx.Err()
		}
		return selected, fmt.Errorf("%s (%s) does not list effort %q for model %q; update Codex or select a supported effort", selected.Tool, selected.ToolVersion, effort, model)
	}
	return selected, ctx.Err()
}

// Login output can contain credentials or account identifiers. Retain only
// known actionable phrases in diagnostics, never arbitrary stderr.
var codexLoginDiagnostic = regexp.MustCompile(`(?i)\b(not logged in|not authenticated|login required|authentication required|session expired|token expired|invalid credentials|failed to (read|load) credentials|permission denied|keychain (is )?locked)\b`)

func checkCodex(ctx context.Context, repoRoot, command, dir string, env []string, model, effort string, allowAPIBilling bool) (CLIStatus, error) {
	paths, err := codexCandidates(repoRoot, command, codexFallbackPaths())
	if err != nil {
		return CLIStatus{Tool: command, ModelSupport: "unknown"}, err
	}
	status, err := selectCodex(ctx, paths, dir, env, model, effort, command != "codex")
	if err != nil {
		return status, err
	}
	authCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	stdout, stderr, result := processx.Capture(authCtx, status.Tool, dir, env, "login", "status")
	switch {
	case result.Err != nil:
		if message := codexLoginDiagnostic.Find(stderr); len(message) != 0 {
			return status, fmt.Errorf("Codex authentication check failed: %s (%w)", message, result.Err)
		}
		return status, fmt.Errorf("Codex authentication check failed: %w. Check your login with codex login status", result.Err)
	case codexUsesChatGPT(stdout, stderr):
		status.Auth = "chatgpt"
	case allowAPIBilling:
		status.Auth = "api-or-other"
	default:
		return status, errors.New("Codex is not authenticated with ChatGPT; refusing possible API billing")
	}
	return status, nil
}

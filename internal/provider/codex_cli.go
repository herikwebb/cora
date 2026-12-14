package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	processx "github.com/herikwebb/cora/internal/process"
)

type cliStatus struct {
	Tool         string `json:"tool"`
	ToolVersion  string `json:"tool_version,omitempty"`
	Auth         string `json:"auth,omitempty"`
	ModelSupport string `json:"model_support"`
}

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
func codexCandidates(command string, bundles []string) ([]string, error) {
	path, err := exec.LookPath(command)
	var paths []string
	if err == nil {
		paths = append(paths, path)
	}
	if command == "codex" {
		for _, bundle := range bundles {
			if candidate, lookupErr := exec.LookPath(bundle); lookupErr == nil && !slices.Contains(paths, candidate) {
				paths = append(paths, candidate)
			}
		}
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("find Codex CLI: %w", err)
	}
	return paths, nil
}

var codexVersionPattern = regexp.MustCompile(`^codex-cli (\d+)\.(\d+)\.(\d+)\b`)

func codexVersion(version string) []int {
	match := codexVersionPattern.FindStringSubmatch(version)
	if match == nil {
		return nil
	}
	var numbers []int
	for _, part := range match[1:] {
		n, err := strconv.Atoi(part)
		if err != nil {
			return nil
		}
		numbers = append(numbers, n)
	}
	return numbers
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
			Slug   string `json:"slug"`
			Levels []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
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
		if len(entry.Levels) == 0 {
			return "unknown"
		}
		for _, level := range entry.Levels {
			if level.Effort == effort {
				return "supported"
			}
		}
		return "unsupported"
	}
	// Remote and API models may be available before they ship in the CLI.
	return "unlisted"
}

func selectCodex(ctx context.Context, paths []string, dir string, env []string, model, effort string) (cliStatus, error) {
	var selected cliStatus
	var newest []int
	rank := map[string]int{"supported": 3, "unknown": 2, "unlisted": 2, "unsupported": 1}
	for _, path := range paths {
		versionCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		out, _, result := processx.Capture(versionCtx, path, dir, env, "--version")
		cancel()
		if err := ctx.Err(); err != nil {
			return selected, err
		}
		if result.Err != nil {
			continue
		}
		candidate := cliStatus{Tool: path, ToolVersion: strings.TrimSpace(string(out)), ModelSupport: "unknown"}
		version := codexVersion(candidate.ToolVersion)
		// Avoid invoking additional subcommands on unrecognized wrappers.
		if version != nil {
			candidate.ModelSupport = codexModelSupport(ctx, path, dir, env, model, effort)
		}
		if rank[candidate.ModelSupport] > rank[selected.ModelSupport] ||
			(rank[candidate.ModelSupport] == rank[selected.ModelSupport] && slices.Compare(version, newest) > 0) {
			selected, newest = candidate, version
		}
	}
	if selected.Tool == "" {
		return cliStatus{Tool: paths[0], ModelSupport: "unknown"}, fmt.Errorf("could not run Codex --version with %s", strings.Join(paths, ", "))
	}
	if selected.ModelSupport == "unsupported" {
		return selected, fmt.Errorf("%s (%s) does not list effort %q for model %q; update Codex or select a supported effort", selected.Tool, selected.ToolVersion, effort, model)
	}
	return selected, ctx.Err()
}

func checkCodex(ctx context.Context, command, dir string, env []string, model, effort string, allowAPIBilling bool) (cliStatus, error) {
	paths, err := codexCandidates(command, codexFallbackPaths())
	if err != nil {
		return cliStatus{Tool: command, ModelSupport: "unknown"}, err
	}
	status, err := selectCodex(ctx, paths, dir, env, model, effort)
	if err != nil {
		return status, err
	}
	authCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	stdout, stderr, result := processx.Capture(authCtx, status.Tool, dir, env, "login", "status")
	switch {
	case result.Err != nil:
		return status, fmt.Errorf("Codex authentication check failed: %w", result.Err)
	case codexUsesChatGPT(stdout, stderr):
		status.Auth = "chatgpt"
	case allowAPIBilling:
		status.Auth = "api-or-other"
	default:
		return status, errors.New("Codex is not authenticated with ChatGPT; refusing possible API billing")
	}
	return status, nil
}

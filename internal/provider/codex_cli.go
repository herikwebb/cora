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
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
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
func codexCandidates(roots reviewerRoots, command string, bundles []string) ([]string, error) {
	path, err := absoluteCommand(roots, command)
	var paths []string
	if err == nil {
		paths = append(paths, path)
	}
	if command == "codex" {
		for _, bundle := range bundles {
			if !filepath.IsAbs(bundle) {
				continue
			}
			if candidate, lookupErr := absoluteCommand(roots, bundle); lookupErr == nil && !slices.Contains(paths, candidate) {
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
	completeSlugs := true
	for _, entry := range catalog.Models {
		if strings.TrimSpace(entry.Slug) == "" {
			completeSlugs = false
			continue
		}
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
	if !completeSlugs {
		return "unknown"
	}
	// Remote and API models may be available before they ship in the CLI.
	return "unlisted"
}

type codexSelection struct {
	cliStatus
	alternatives []cliStatus
}

func selectCodex(ctx context.Context, paths []string, dir string, env []string, model, effort string, pinned bool) (codexSelection, error) {
	var selected, failed, newestUnknown codexSelection
	var compatible []cliStatus
	var newest string
	var versionErr error
	// A missing model must never mask an explicit incompatibility in
	// a CLI that knows the model.
	rank := map[string]int{"unsupported": 2, "unknown": 1, "unlisted": 1}
	for _, path := range paths {
		versionCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		out, _, result := processx.Capture(versionCtx, path, dir, env, "--version")
		cancel()
		candidate := cliStatus{Tool: path, ModelSupport: "unknown"}
		if err := ctx.Err(); err != nil {
			return codexSelection{cliStatus: candidate}, err
		}
		if result.Err != nil {
			// An explicitly selected wrapper may only support login and
			// exec. Never skip its login check or ignore caller cancellation.
			if pinned && (result.ExitCode > 0 || errors.Is(result.Err, context.DeadlineExceeded)) {
				return codexSelection{cliStatus: candidate}, nil
			}
			failed.cliStatus = candidate
			versionErr = fmt.Errorf("could not run Codex --version with %s: %w", path, result.Err)
			continue
		}
		candidate.ToolVersion = strings.TrimSpace(string(out))
		version := codexVersion(candidate.ToolVersion)
		// Avoid invoking additional subcommands on unrecognized wrappers.
		if version != "" {
			candidate.ModelSupport = codexModelSupport(ctx, path, dir, env, model, effort)
			if err := ctx.Err(); err != nil {
				return codexSelection{cliStatus: candidate}, err
			}
		}
		if candidate.ModelSupport == "supported" {
			compatible = append(compatible, candidate)
			continue
		}
		if candidate.ModelSupport == "unknown" && semver.Compare(version, codexVersion(newestUnknown.ToolVersion)) > 0 {
			newestUnknown.cliStatus = candidate
		}
		if rank[candidate.ModelSupport] > rank[selected.ModelSupport] ||
			(rank[candidate.ModelSupport] == rank[selected.ModelSupport] && newest != "" && semver.Compare(version, newest) > 0) {
			selected.cliStatus, newest = candidate, version
		}
	}
	if len(compatible) > 0 {
		// Keep PATH first for equal versions. Only confirmed matches are
		// eligible as alternatives if the preferred CLI cannot authenticate.
		slices.SortStableFunc(compatible, func(a, b cliStatus) int {
			return semver.Compare(codexVersion(b.ToolVersion), codexVersion(a.ToolVersion))
		})
		return codexSelection{cliStatus: compatible[0], alternatives: compatible[1:]}, ctx.Err()
	}
	if selected.Tool == "" {
		return failed, versionErr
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
var codexLoginDiagnostic = regexp.MustCompile(`(?i)\b(not logged in|not signed in|not authenticated|logged out|signed out|login required|authentication required|session expired|token expired|invalid credentials|failed to (read|load) credentials|permission denied|keychain (is )?locked)\b`)

func checkCodex(ctx context.Context, repoRoot, command, dir string, env []string, model, effort string, allowAPIBilling bool) (cliStatus, error) {
	paths, err := codexCandidates(reviewerRoots{repoRoot, dir}, command, codexFallbackPaths())
	if err != nil {
		return cliStatus{Tool: command, ModelSupport: "unknown"}, err
	}
	selection, err := selectCodex(ctx, paths, dir, env, model, effort, command != "codex")
	if err != nil {
		return selection.cliStatus, err
	}
	return selection.authenticate(ctx, dir, env, allowAPIBilling)
}

func (s codexSelection) authenticate(ctx context.Context, dir string, env []string, allowAPIBilling bool) (cliStatus, error) {
	primary, err := codexLogin(ctx, s.cliStatus, dir, env, allowAPIBilling)
	if err == nil {
		return primary, nil
	}
	for _, candidate := range s.alternatives {
		if ctx.Err() != nil {
			return primary, ctx.Err()
		}
		status, loginErr := codexLogin(ctx, candidate, dir, env, allowAPIBilling)
		if ctx.Err() != nil {
			return status, ctx.Err()
		}
		if loginErr == nil {
			return status, nil
		}
	}
	if ctx.Err() != nil {
		return primary, ctx.Err()
	}
	// Report the preferred CLI and its own diagnostic together.
	return primary, err
}

// Require the complete status on every nonempty line. A diagnostic that
// merely mentions an API key or conflicts with the other stream is ambiguous.
var codexAPILogin = regexp.MustCompile(`(?i)^((logged in )?using (an? )?)?api[ -]key( - sk-\S+)?$`)

func codexUsesAPIKey(stdout, stderr []byte) bool {
	confirmed := false
	for _, line := range strings.Split(string(stdout)+"\n"+string(stderr), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !codexAPILogin.MatchString(line) {
			return false
		}
		confirmed = true
	}
	return confirmed
}

func codexLogin(ctx context.Context, status cliStatus, dir string, env []string, allowAPIBilling bool) (cliStatus, error) {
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
		// Some wrappers return success even when their status reports a
		// failed login. Opting in to API billing still requires credentials.
		if !codexUsesAPIKey(stdout, stderr) {
			return status, errors.New("Codex authentication check failed. Check your login with codex login status")
		}
		status.Auth = "api-or-other"
	default:
		return status, errors.New("Codex is not authenticated with ChatGPT; refusing possible API billing")
	}
	return status, nil
}

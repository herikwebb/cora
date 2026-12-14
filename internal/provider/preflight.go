package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/herikwebb/cora/internal/config"
	processx "github.com/herikwebb/cora/internal/process"
)

// CLIStatus describes local CLI capabilities. It does not attest to account
// entitlements or available quota, which require a live provider request.
type CLIStatus struct {
	Tool         string `json:"tool"`
	ToolVersion  string `json:"tool_version,omitempty"`
	Auth         string `json:"auth,omitempty"`
	ModelSupport string `json:"model_support"`
}

// Preflight uses the same executable, login and compatibility checks as a
// review. Keep provider processes away from the source checkout and pass no
// prompt, changed paths, local validation commands or review artifacts.
func Preflight(ctx context.Context, repoRoot, name string, cfg config.Reviewer, allowAPIBilling bool) (status CLIStatus, err error) {
	dir, err := os.MkdirTemp("", "cora-preflight-")
	if err != nil {
		return status, err
	}
	defer func() {
		err = errors.Join(err, processx.RemoveAllWritable(dir))
	}()
	env := processx.ReviewerWorkspaceEnvironment(allowAPIBilling, dir)
	switch name {
	case "codex":
		return checkCodex(ctx, repoRoot, cfg.Command, dir, env, cfg.Model, cfg.Effort, allowAPIBilling)
	case "claude":
		return checkClaude(ctx, repoRoot, cfg, dir, env, allowAPIBilling)
	case "gemini":
		status = CLIStatus{Tool: cfg.Command, ModelSupport: "unknown"}
		path, err := locateGemini(repoRoot, cfg.Command)
		if err != nil {
			return status, err
		}
		status.Tool = path
		// Exercise the private credential and settings setup on an empty
		// directory so Gemini cannot discover project or parent settings.
		empty := filepath.Join(dir, "empty")
		if err := os.Mkdir(empty, 0o700); err != nil {
			return status, err
		}
		workspace, env, _, auth, err := prepareGeminiSession(dir, cfg, Request{WorkDir: empty, AllowAPIBilling: allowAPIBilling})
		if err != nil {
			return status, err
		}
		status.Auth = auth
		status.ToolVersion, err = checkGeminiVersion(ctx, path, workspace, env)
		return status, err
	default:
		return status, fmt.Errorf("unknown provider %q", name)
	}
}

// Resolve relative commands before switching to a private working directory.
// Keep the original path components: cleaning link/../tool can select a
// different executable from the one checked by LookPath.
func absoluteCommand(repoRoot, command string) (string, error) {
	path, err := exec.LookPath(command)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		if filepath.VolumeName(path) != "" || os.IsPathSeparator(path[0]) {
			return "", fmt.Errorf("use an absolute path for reviewer command %q", command)
		}
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = cwd + string(filepath.Separator) + path
	}
	if repoRoot != "" {
		if err := checkReviewerLocation(repoRoot, path); err != nil {
			return "", err
		}
	}
	return path, nil
}

// A trusted command name must not allow the reviewed checkout to supply a
// binary or redirect a symlink. Check the configured location, its parent
// after directory links are followed, and the final executable. Compare file
// identities to also handle case-insensitive and aliased checkout paths.
func checkReviewerLocation(repoRoot, path string) error {
	root, err := os.Stat(repoRoot)
	if err != nil {
		return fmt.Errorf("check repository root: %w", err)
	}
	parent, _ := filepath.Split(path)
	realParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return fmt.Errorf("resolve reviewer directory: %w", err)
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("resolve reviewer executable: %w", err)
	}
	for _, dir := range []string{filepath.Dir(path), realParent, filepath.Dir(target)} {
		for {
			if info, err := os.Stat(dir); err == nil && os.SameFile(info, root) {
				return fmt.Errorf("reviewer executable %q must be outside the reviewed checkout", path)
			}
			next := filepath.Dir(dir)
			if next == dir {
				break
			}
			dir = next
		}
	}
	return nil
}

func checkClaude(ctx context.Context, repoRoot string, cfg config.Reviewer, dir string, env []string, allowAPIBilling bool) (CLIStatus, error) {
	status := CLIStatus{Tool: cfg.Command, ModelSupport: "unknown"}
	path, err := absoluteCommand(repoRoot, cfg.Command)
	if err != nil {
		return status, fmt.Errorf("find Claude CLI: %w", err)
	}
	status.Tool = path
	versionCtx, cancelVersion := context.WithTimeout(ctx, 10*time.Second)
	version, _, versionResult := processx.Capture(versionCtx, path, dir, env, "--version")
	cancelVersion()
	status.ToolVersion = strings.TrimSpace(string(version))
	if versionResult.Err != nil {
		status.ToolVersion = ""
	}
	if cfg.Effort == "ultracode" && !supportsClaudeUltracode(status.ToolVersion) {
		status.ModelSupport = "unsupported"
		return status, errors.New("Claude ultracode requires Claude Code >= 2.1.205; run claude update")
	}

	authCtx, cancelAuth := context.WithTimeout(ctx, 15*time.Second)
	defer cancelAuth()
	authOut, _, authResult := processx.Capture(authCtx, path, dir, env, "auth", "status")
	if authResult.Err != nil {
		return status, fmt.Errorf("Claude authentication check failed: %w. Check your login with claude auth status", authResult.Err)
	}
	var auth struct {
		LoggedIn         bool   `json:"loggedIn"`
		AuthMethod       string `json:"authMethod"`
		APIProvider      string `json:"apiProvider"`
		SubscriptionType string `json:"subscriptionType"`
	}
	if err := json.Unmarshal(authOut, &auth); err != nil {
		return status, fmt.Errorf("parse Claude authentication status: %w", err)
	}
	if auth.LoggedIn && auth.AuthMethod == "claude.ai" && strings.EqualFold(auth.APIProvider, "firstParty") && auth.SubscriptionType != "" {
		status.Auth = "claude.ai:" + auth.SubscriptionType
	} else if allowAPIBilling && auth.LoggedIn {
		status.Auth = "api-or-other"
	} else {
		return status, errors.New("Claude is not authenticated with a Claude.ai subscription; refusing possible API billing")
	}
	return status, nil
}

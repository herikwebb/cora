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
func Preflight(ctx context.Context, name string, cfg config.Reviewer, allowAPIBilling bool) (status CLIStatus, err error) {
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
		return checkCodex(ctx, cfg.Command, dir, env, cfg.Model, cfg.Effort, allowAPIBilling)
	case "claude":
		return checkClaude(ctx, cfg, dir, env, allowAPIBilling)
	case "gemini":
		status = CLIStatus{Tool: cfg.Command, ModelSupport: "unknown"}
		path, err := locateGemini(cfg.Command)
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
func absoluteCommand(command string) (string, error) {
	path, err := exec.LookPath(command)
	if err != nil {
		return "", err
	}
	return filepath.Abs(path)
}

func checkClaude(ctx context.Context, cfg config.Reviewer, dir string, env []string, allowAPIBilling bool) (CLIStatus, error) {
	status := CLIStatus{Tool: cfg.Command, ModelSupport: "unknown"}
	path, err := absoluteCommand(cfg.Command)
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

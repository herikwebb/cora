package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/herikwebb/cora/internal/config"
	"github.com/herikwebb/cora/internal/gitx"
	"github.com/herikwebb/cora/internal/model"
	"github.com/herikwebb/cora/internal/provider"
	"github.com/spf13/cobra"
)

type providerCheck struct {
	Provider  string   `json:"provider"`
	Reviewers []string `json:"reviewers"`
	Model     string   `json:"model,omitempty"`
	Effort    string   `json:"effort,omitempty"`
	provider.CLIStatus
	Error string `json:"error,omitempty"`
}

type doctorReport struct {
	SchemaVersion   string          `json:"schema_version"`
	ConfigSources   []string        `json:"config_sources"`
	AllowAPIBilling bool            `json:"allow_api_billing"`
	Checks          []providerCheck `json:"checks"`
	Ready           bool            `json:"ready"`
	BlockingIssues  []string        `json:"blocking_issues,omitempty"`
	Warnings        []string        `json:"warnings,omitempty"`
}

func newDoctorCommand(opts *options) *cobra.Command {
	var input planOptions
	command := &cobra.Command{
		Use:   "doctor",
		Short: "Check local reviewer CLIs and logins without requesting a review",
		Long:  "Check the enabled reviewers in your personal configuration and defaults. Use --base to include repository settings from a trusted revision. No diff is required.",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			ctx := command.Context()
			cfg, err := config.LoadPersonal()
			if err != nil {
				return err
			}
			roots, cfg, err := doctorConfig(ctx, opts.repo, input.Base, cfg)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return err
			}
			if err := applyPlanOverrides(&cfg, input); err != nil {
				return err
			}
			// Include every enabled role, even security reviews that would
			// normally be triggered by the changed paths.
			report, err := runProviderChecks(ctx, roots, cfg, plannedReviewers(cfg, true))
			if err != nil {
				return err
			}
			out := command.OutOrStdout()
			if opts.json {
				encoder := json.NewEncoder(out)
				encoder.SetIndent("", "  ")
				if err := encoder.Encode(report); err != nil {
					return err
				}
			} else {
				fmt.Fprintf(out, "CORA DOCTOR\nConfig: %s\nAPI billing allowed: %t\n", defaultString(strings.Join(report.ConfigSources, ", "), "built-in defaults"), report.AllowAPIBilling)
				printProviderChecks(out, report.Checks)
				printPlanIssues(out, report.BlockingIssues, report.Warnings)
				fmt.Fprintf(out, "Ready: %t\n", report.Ready)
			}
			if !report.Ready {
				return errors.New("provider checks failed")
			}
			return nil
		},
	}
	input.ReviewerOptions.addFlags(command)
	command.Flags().StringVar(&input.Base, "base", "", "also load .cora/config.toml from this trusted Git revision")
	command.Flags().BoolVar(&input.AllowAPIBilling, "allow-api-billing", false, "allow API-key authentication for the checks")
	return command
}

// Locate checkout markers before executing Git. A failed Git lookup cannot
// be treated as evidence that the target is outside a checkout.
func possibleCheckoutRoots(start string) ([]string, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return nil, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	var roots []string
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			roots = append(roots, dir)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return roots, nil
		}
		dir = parent
	}
}

func doctorConfig(ctx context.Context, start, base string, personal config.Config) ([]string, config.Config, error) {
	roots, err := possibleCheckoutRoots(start)
	if err != nil {
		return nil, personal, err
	}
	// Git runs in the selected directory. GIT_DIR alone can make it an
	// implicit work tree even without a .git marker.
	if workTree := os.Getenv("GIT_WORK_TREE"); workTree != "" || os.Getenv("GIT_DIR") != "" {
		if !filepath.IsAbs(workTree) {
			dir, err := filepath.Abs(start)
			if err != nil {
				return nil, personal, err
			}
			workTree = dir + string(filepath.Separator) + workTree
		}
		roots = append(roots, workTree)
	}
	needsGit := len(roots) != 0 || base != ""
	// A relative command still resolves in the launch checkout when -C
	// selects another repository or follows a symlink outside Git.
	if start != "." {
		cwdRoots, err := possibleCheckoutRoots(".")
		if err != nil {
			return nil, personal, err
		}
		roots = append(roots, cwdRoots...)
	}
	if !needsGit {
		cfg, err := config.ApplyRepository(personal, "", nil)
		return roots, cfg, err
	}
	git, err := provider.CheckedHostCommand("git", roots...)
	if err != nil {
		return nil, personal, fmt.Errorf("cannot verify the checkout for provider checks: %w", err)
	}
	ctx = gitx.WithExecutable(ctx, git)
	repo, err := gitx.Discover(ctx, start)
	if err != nil {
		return nil, personal, fmt.Errorf("cannot verify the checkout for provider checks: %w", err)
	}
	if !slices.Contains(roots, repo.Root) {
		roots = append(roots, repo.Root)
	}
	if base == "" {
		cfg, err := config.ApplyRepository(personal, "", nil)
		return roots, cfg, err
	}
	sha, err := repo.ResolveRevision(ctx, base)
	if err != nil {
		return nil, personal, err
	}
	cfg, err := loadTrustedConfig(ctx, repo, personal, model.Target{BaseSHA: sha})
	return roots, cfg, err
}

func runProviderChecks(ctx context.Context, roots []string, cfg config.Config, reviewers []planReviewer) (doctorReport, error) {
	report := doctorReport{SchemaVersion: model.SchemaVersion, ConfigSources: cfg.LoadedFiles, AllowAPIBilling: cfg.AllowAPIBilling}
	// Claude's conditional roles often share one model and effort. Probe
	// each distinct configuration once, keeping the role names visible.
	type key struct{ provider, command, model, effort string }
	index := make(map[key]int)
	for _, role := range reviewers {
		if !role.Enabled || (!role.Scheduled && !role.Conditional) {
			continue
		}
		k := key{role.Provider, role.Command, role.Model, role.Effort}
		if i, found := index[k]; found {
			report.Checks[i].Reviewers = append(report.Checks[i].Reviewers, role.Name)
			continue
		}
		index[k] = len(report.Checks)
		reviewer := config.Reviewer{Command: role.Command, Model: role.Model, Effort: role.Effort, MaxTurns: role.MaxTurns}
		status, err := provider.Preflight(ctx, roots, role.Provider, reviewer, cfg.AllowAPIBilling)
		if ctx.Err() != nil {
			return doctorReport{}, ctx.Err()
		}
		check := providerCheck{Provider: role.Provider, Reviewers: []string{role.Name}, Model: role.Model, Effort: role.Effort, CLIStatus: status}
		if err != nil {
			check.Error = err.Error()
		}
		report.Checks = append(report.Checks, check)
	}
	for _, check := range report.Checks {
		names := strings.Join(check.Reviewers, ", ")
		switch {
		case check.Error != "":
			report.BlockingIssues = append(report.BlockingIssues, fmt.Sprintf("%s: %s", names, strings.Join(strings.Fields(check.Error), " ")))
		case check.ModelSupport == "unlisted":
			report.Warnings = append(report.Warnings, fmt.Sprintf("%s: model %q is absent from the bundled catalog. Check the model name or update Codex.", names, check.Model))
		case check.ModelSupport == "unknown":
			report.Warnings = append(report.Warnings, fmt.Sprintf("%s: model and effort compatibility could not be verified locally", names))
		}
	}
	report.Ready = len(report.BlockingIssues) == 0
	return report, nil
}

func printProviderChecks(out io.Writer, checks []providerCheck) {
	if len(checks) == 0 {
		return
	}
	fmt.Fprintln(out, "Local provider checks (account model access and quota unverified):")
	for _, check := range checks {
		fmt.Fprintf(out, "  %s cli=%q version=%q auth=%q model=%q effort=%q model_support=%s\n",
			strings.Join(check.Reviewers, ","), check.Tool, check.ToolVersion, check.Auth,
			defaultString(check.Model, "provider default"), defaultString(check.Effort, "provider default"), check.ModelSupport)
	}
}

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/herikwebb/cora/internal/config"
	"github.com/herikwebb/cora/internal/gitx"
	"github.com/herikwebb/cora/internal/model"
	"github.com/spf13/cobra"
)

func addPythonFlag(command *cobra.Command, path *string) {
	command.Flags().Func("python", "add pytest using a virtual environment or interpreter `path` relative to the repository root or absolute", func(value string) error {
		if strings.TrimSpace(value) == "" {
			return errors.New("expected a virtual environment or Python interpreter path")
		}
		*path = value
		return nil
	})
}

// Plan and review must select the same checks and persist the same absolute
// interpreter path, even though validation runs from a disposable clone.
func applyValidationProfiles(ctx context.Context, repo gitx.Repo, target model.Target, cfg config.Config, profiles []string, python string) (config.Config, []string, error) {
	if python != "" {
		profiles = append(slices.Clone(profiles), "python")
		cfg.PythonInterpreter = python
	} else if len(profiles) == 0 && len(cfg.Checks) == 0 && cfg.AllowUnsafeChecks {
		profiles = []string{"auto"}
	}
	profiles, err := expandAutoProfiles(ctx, repo, target, profiles)
	if err != nil {
		return config.Config{}, nil, err
	}
	if cfg.PythonInterpreter != "" && slices.Contains(profiles, "python") {
		cfg.PythonInterpreter, err = pythonExecutable(repo.Root, cfg.PythonInterpreter)
		if err != nil {
			return config.Config{}, nil, err
		}
	}
	cfg, err = config.ApplyProfiles(cfg, profiles)
	return cfg, profiles, err
}

func pythonExecutable(root, path string) (string, error) {
	if !filepath.IsAbs(path) {
		// Joining with filepath.Join would collapse symlink/.. before the
		// filesystem can resolve the directory symlink.
		path = root + string(filepath.Separator) + path
	}
	if slices.Contains(strings.Split(filepath.ToSlash(path), "/"), "..") {
		// Resolve only the directory, even on direct interpreter paths. Python
		// uses the location of the final symlink to locate pyvenv.cfg.
		dir, file := filepath.Split(path)
		if file == ".." {
			dir, file = path, ""
		}
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return "", fmt.Errorf("resolve Python interpreter directory: %w", err)
		}
		path = filepath.Join(resolved, file)
	}
	path = filepath.Clean(path)
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		if runtime.GOOS == "windows" {
			path = filepath.Join(path, "Scripts", "python.exe")
		} else {
			path = filepath.Join(path, "bin", "python")
		}
	}
	// Resolving symlinks would bypass the virtual environment's pyvenv.cfg.
	executable, err := exec.LookPath(path)
	if err != nil {
		return "", fmt.Errorf("resolve Python interpreter for pytest: %w", err)
	}
	return executable, nil
}

package provider

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	processx "github.com/herikwebb/cora/internal/process"
)

// Both the original checkout and the disposable workspace contain branch
// files. Neither may supply or redirect a provider executable.
type reviewerRoots []string

func (roots reviewerRoots) check(path string) error {
	for _, root := range roots {
		if root != "" {
			if err := checkReviewerLocation(root, path); err != nil {
				return err
			}
		}
	}
	return nil
}

// A trusted external wrapper can still invoke a checkout-provided interpreter
// via /usr/bin/env. Filter only provider processes, including their probes.
func reviewerEnvironment(roots reviewerRoots, allowAPIBilling bool, runtimeDir string) []string {
	env := processx.ReviewerWorkspaceEnvironment(allowAPIBilling, runtimeDir)
	for i, entry := range env {
		path, ok := strings.CutPrefix(entry, "PATH=")
		if !ok {
			continue
		}
		var safe []string
		for _, dir := range filepath.SplitList(path) {
			if !filepath.IsAbs(dir) || roots.check(dir) != nil {
				continue
			}
			safe = append(safe, dir)
		}
		// An empty PATH can mean the current working directory.
		if len(safe) == 0 {
			safe = []string{os.DevNull}
		}
		env[i] = "PATH=" + strings.Join(safe, string(os.PathListSeparator))
	}
	return env
}

// Resolve relative commands before switching to a private working directory.
// Keep the original path components: cleaning link/../tool can select a
// different executable from the one checked by LookPath.
func absoluteCommand(roots reviewerRoots, command string) (string, error) {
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
	if err := roots.check(path); err != nil {
		return "", err
	}
	return path, nil
}

// Inspect every symlink, including links whose final target is external.
// Compare directory identities to handle case-insensitive checkout aliases.
// Resolve ".." only after earlier links, matching executable lookup.
func checkReviewerLocation(repoRoot, path string) error {
	root, err := os.Stat(repoRoot)
	if err != nil {
		return fmt.Errorf("check repository root: %w", err)
	}
	inCheckout := fmt.Errorf("reviewer executable %q must be outside the reviewed checkout", path)
	components := func(name string) []string {
		return strings.FieldsFunc(name[len(filepath.VolumeName(name)):], func(r rune) bool {
			return r == '/' || r == filepath.Separator
		})
	}
	dir := filepath.VolumeName(path) + string(filepath.Separator)
	pending := components(path)
	var checkout string
	if info, err := os.Stat(dir); err != nil {
		return err
	} else if os.SameFile(info, root) {
		return inCheckout
	}
	links := 0
	for len(pending) > 0 {
		part := pending[0]
		pending = pending[1:]
		next := filepath.Join(dir, part)
		info, err := os.Lstat(next)
		if err != nil {
			return fmt.Errorf("resolve reviewer path: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if checkout != "" {
				return inCheckout
			}
			links++
			if links > 255 {
				return fmt.Errorf("too many symlinks in reviewer path %q", path)
			}
			target, err := os.Readlink(next)
			if err != nil {
				return fmt.Errorf("resolve reviewer link: %w", err)
			}
			if filepath.IsAbs(target) {
				dir = filepath.VolumeName(target) + string(filepath.Separator)
			} else if filepath.VolumeName(target) != "" || os.IsPathSeparator(target[0]) {
				return fmt.Errorf("ambiguous reviewer link target %q", target)
			}
			pending = append(components(target), pending...)
			continue
		}
		if os.SameFile(info, root) {
			checkout = next
		} else if part == ".." && dir == checkout {
			// A user inside the checkout can pin ../trusted-wrapper.
			checkout = ""
		}
		dir = next
	}
	if checkout != "" {
		return inCheckout
	}
	return nil
}

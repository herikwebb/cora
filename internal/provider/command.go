package provider

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
		env[i] = "PATH=" + roots.searchPath(path)
	}
	return env
}

func (roots reviewerRoots) searchPath(path string) string {
	var safe []string
	for _, dir := range filepath.SplitList(path) {
		if filepath.IsAbs(dir) && roots.check(dir) == nil {
			safe = append(safe, dir)
		}
	}
	// An empty PATH can mean the current working directory.
	if len(safe) == 0 {
		return os.DevNull
	}
	return strings.Join(safe, string(os.PathListSeparator))
}

// CheckedHostCommand verifies a diagnostic tool against the caller's PATH,
// before a provider-specific environment exists.
func CheckedHostCommand(command string, roots ...string) (string, error) {
	return resolveCommand(roots, command, os.Getenv("PATH"))
}

func absoluteCommand(roots reviewerRoots, command string) (string, error) {
	return resolveCommand(roots, command, roots.searchPath(os.Getenv("PATH")))
}

// Resolve relative commands before switching to a private working directory.
// Keep the original path components: cleaning link/../tool can select a
// different executable from the one checked by LookPath.
func resolveCommand(roots reviewerRoots, command, searchPath string) (string, error) {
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
	if err := roots.checkExecutable(path, searchPath); err != nil {
		return "", err
	}
	return path, nil
}

// Check the actual script interpreter, including env's PATH lookup. A retained
// directory may contain a single interpreter symlink into the checkout.
func (roots reviewerRoots) checkExecutable(path, searchPath string) error {
	return roots.checkInterpreter(path, searchPath, 0, make(map[string]bool))
}

func (roots reviewerRoots) checkInterpreter(path, searchPath string, depth int, seen map[string]bool) error {
	if depth >= 8 {
		return fmt.Errorf("too many nested script interpreters")
	}
	if seen[path] {
		return nil
	}
	seen[path] = true
	if err := roots.check(path); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	if _, err := exec.LookPath(path); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("expected a regular executable at %q", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	header, err := io.ReadAll(io.LimitReader(file, 4096))
	_ = file.Close()
	if err != nil || !bytes.HasPrefix(header, []byte("#!")) {
		return err
	}
	line, _, complete := bytes.Cut(header[2:], []byte("\n"))
	args := strings.Fields(string(line))
	if len(args) == 0 || !filepath.IsAbs(args[0]) || (!complete && len(header) == 4096) {
		return fmt.Errorf("cannot verify interpreter of %q", path)
	}
	path = args[0]
	if err := roots.check(path); err != nil {
		return err
	}
	if !isEnvCommand(path) {
		return roots.checkInterpreter(path, searchPath, depth+1, seen)
	}
	args = args[1:]
	if len(args) > 0 && (args[0] == "-S" || args[0] == "--split-string") {
		args = args[1:]
	} else if len(args) != 1 {
		return fmt.Errorf("cannot verify interpreter arguments to %q", path)
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") || strings.ContainsAny(args[0], "=$\\'\"") {
		return fmt.Errorf("cannot verify interpreter selected by %q", path)
	}
	// env can continue searching PATH if a candidate fails to start.
	// Every potential fallback must satisfy the same checkout rule.
	paths := interpreterPaths(args[0], searchPath)
	if len(paths) == 0 {
		return fmt.Errorf("cannot locate interpreter %q", args[0])
	}
	for _, candidate := range paths {
		if isEnvCommand(candidate) {
			return fmt.Errorf("cannot verify nested env commands")
		}
		if err := roots.checkInterpreter(candidate, searchPath, depth+1, seen); err != nil {
			return err
		}
	}
	return nil
}

func isEnvCommand(path string) bool {
	if path == "/usr/bin/env" || path == "/bin/env" {
		return true
	}
	env, err := os.Stat("/usr/bin/env")
	if err != nil {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && os.SameFile(info, env)
}

func interpreterPaths(name, searchPath string) []string {
	if filepath.IsAbs(name) {
		return []string{name}
	}
	var paths []string
	if !strings.ContainsRune(name, filepath.Separator) {
		for _, dir := range filepath.SplitList(searchPath) {
			if !filepath.IsAbs(dir) {
				return nil
			}
			if candidate, err := exec.LookPath(dir + string(filepath.Separator) + name); err == nil {
				paths = append(paths, candidate)
			}
		}
	}
	return paths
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

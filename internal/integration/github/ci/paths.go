package ci

import (
	"os"
	"path/filepath"
	"strings"
)

func validateTrustedRoots(trustedRoot, policyRoot, workspaceDir, stateDir string) error {
	for name, dir := range map[string]string{
		"trusted-root": trustedRoot,
		"policy-root":  policyRoot,
		"workspace":    workspaceDir,
	} {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return invalid("ci.paths", "%s must be an existing directory: %s", name, dir)
		}
	}
	for name, dir := range map[string]string{
		"trusted-root": trustedRoot,
		"policy-root":  policyRoot,
		"state-dir":    stateDir,
	} {
		if pathWithin(dir, workspaceDir) || samePath(dir, workspaceDir) {
			return invalid("ci.paths", "%s must be outside the review workspace", name)
		}
	}
	return nil
}

func validateTrustedComposite(trustedRoot string) error {
	rootResolved, err := filepath.EvalSymlinks(trustedRoot)
	if err != nil {
		return invalid("ci.paths", "trusted root cannot be resolved: %v", err)
	}
	actionPath := filepath.Join(trustedRoot, "actions", "claude", "action.yml")
	info, err := os.Lstat(actionPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return invalid("ci.paths", "trusted Claude composite action is missing from trusted root")
	}
	resolved, err := filepath.EvalSymlinks(actionPath)
	if err != nil || !pathWithin(resolved, rootResolved) {
		return invalid("ci.paths", "trusted Claude composite action escapes the trusted root")
	}
	return nil
}

func validateRunPaths(stateDir string, state *PhaseState, trustedRoot, policyRoot, workspaceDir string) error {
	for label, pair := range map[string]struct {
		given  string
		stored string
	}{
		"trusted-root": {trustedRoot, state.TrustedRoot},
		"policy-root":  {policyRoot, state.PolicyRoot},
		"workspace":    {workspaceDir, state.Workspace},
	} {
		if strings.TrimSpace(pair.given) == "" {
			continue
		}
		clean, err := cleanAbsPath(pair.given, label)
		if err != nil {
			return err
		}
		if clean != pair.stored {
			return invalid("ci.paths", "%s does not match prepared phase state", label)
		}
	}
	if state.Workspace != "" && (pathWithin(stateDir, state.Workspace) || samePath(stateDir, state.Workspace)) {
		return invalid("ci.paths", "state-dir must be outside the review workspace")
	}
	return nil
}

func cleanAbsPath(value, name string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", invalid("ci.paths", "%s is required", name)
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", invalid("ci.paths", "%s contains NUL", name)
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", invalid("ci.paths", "%s: %v", name, err)
	}
	return filepath.Clean(abs), nil
}

func pathWithin(child, parent string) bool {
	if child == "" || parent == "" {
		return false
	}
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ia, erra := os.Stat(a)
	ib, errb := os.Stat(b)
	return erra == nil && errb == nil && os.SameFile(ia, ib)
}

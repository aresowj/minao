package autofix

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/aresowj/minao/internal/policy"
)

// Check is one runner-owned trusted check command. Argv is executed directly
// without a shell, in the isolated snapshot environment. Checks are limited to
// static validation tools that never execute repository code or scripts.
type Check struct {
	Name string
	Argv []string
	// RejectOutput fails the check when the command writes to stdout even if
	// it exits zero (for example `gofmt -l` listing unformatted files).
	RejectOutput bool
}

// ChecksForPatch returns the built-in static checks relevant to a committed
// candidate patch. These checks never execute repository test or package
// scripts: `git diff --check` validates whitespace on the patch, and `gofmt -l`
// only parses the changed Go source files that exist as regular files.
func ChecksForPatch(workspaceDir, baseSHA, headSHA string, changedFiles []string) ([]Check, error) {
	checks := make([]Check, 0, 2)
	if baseSHA != "" || headSHA != "" {
		if !policy.ValidCommitOID(baseSHA) || !policy.ValidCommitOID(headSHA) {
			return nil, errors.New("static diff check requires full base and head commit IDs")
		}
		checks = append(checks, Check{
			Name:         "git-diff-check",
			Argv:         []string{"git", "diff", "--check", baseSHA + ".." + headSHA},
			RejectOutput: true,
		})
	}
	goFiles := existingGoFiles(workspaceDir, changedFiles)
	if len(goFiles) > 0 {
		argv := make([]string, 0, len(goFiles)+2)
		argv = append(argv, "gofmt", "-l")
		argv = append(argv, goFiles...)
		checks = append(checks, Check{
			Name:         "gofmt",
			Argv:         argv,
			RejectOutput: true,
		})
	}
	return checks, nil
}

// SelectChecks returns only the file-based static checks relevant to changed
// files. It never selects commands supplied by repository files or material.
func SelectChecks(workspaceDir string, changedFiles []string) ([]Check, error) {
	checks := make([]Check, 0, 1)
	goFiles := existingGoFiles(workspaceDir, changedFiles)
	if len(goFiles) > 0 {
		argv := make([]string, 0, len(goFiles)+2)
		argv = append(argv, "gofmt", "-l")
		argv = append(argv, goFiles...)
		checks = append(checks, Check{
			Name:         "gofmt",
			Argv:         argv,
			RejectOutput: true,
		})
	}
	return checks, nil
}

func existingGoFiles(workspaceDir string, changedFiles []string) []string {
	root, err := filepath.Abs(workspaceDir)
	if err != nil {
		return nil
	}
	files := make([]string, 0, len(changedFiles))
	seen := make(map[string]bool)
	for _, changed := range changedFiles {
		normalized := strings.ReplaceAll(changed, `\`, "/")
		normalized = strings.TrimPrefix(normalized, "./")
		if normalized == "" || strings.HasPrefix(normalized, "/") || filepath.IsAbs(filepath.FromSlash(normalized)) {
			continue
		}
		clean := filepath.Clean(filepath.FromSlash(normalized))
		if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			continue
		}
		if strings.ToLower(filepath.Ext(clean)) != ".go" {
			continue
		}
		full := filepath.Join(root, clean)
		info, err := os.Lstat(full)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if seen[full] {
			continue
		}
		seen[full] = true
		files = append(files, full)
	}
	return files
}

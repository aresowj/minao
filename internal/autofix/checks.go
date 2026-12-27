package autofix

import (
	"os"
	"path/filepath"
	"strings"
)

// SelectChecks returns the fixed runner-owned checks relevant to changed
// files. Check commands are never read from repository files or review
// material; only the presence of a trusted ecosystem manifest and the changed
// file extensions select from the built-in command table.
func SelectChecks(workspaceDir string, changedFiles []string) ([]Check, error) {
	if len(changedFiles) == 0 {
		return nil, nil
	}
	checks := make([]Check, 0, 2)
	if hasRelevantGoChange(changedFiles) && (regularFileExists(workspaceDir, "go.mod") || regularFileExists(workspaceDir, "go.work")) {
		checks = append(checks, Check{
			Name: "go-test",
			Argv: []string{"go", "test", "-count=1", "./..."},
		})
	}
	if hasRelevantNodeChange(changedFiles) && regularFileExists(workspaceDir, "package.json") {
		checks = append(checks, Check{
			Name: "npm-test",
			Argv: []string{"npm", "test", "--if-present"},
		})
	}
	return checks, nil
}

func regularFileExists(root, name string) bool {
	info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(name)))
	if err != nil {
		return false
	}
	return info.Mode().IsRegular()
}

func hasRelevantGoChange(files []string) bool {
	for _, file := range files {
		base := pathBase(file)
		if strings.HasSuffix(base, ".go") || base == "go.mod" || base == "go.sum" || base == "go.work" {
			return true
		}
	}
	return false
}

func hasRelevantNodeChange(files []string) bool {
	for _, file := range files {
		base := pathBase(file)
		if base == "package.json" || base == "package-lock.json" || base == "npm-shrinkwrap.json" {
			return true
		}
		switch strings.ToLower(filepath.Ext(base)) {
		case ".js", ".jsx", ".mjs", ".cjs", ".ts", ".tsx":
			return true
		}
	}
	return false
}

func pathBase(path string) string {
	normalized := strings.ReplaceAll(path, `\`, "/")
	if idx := strings.LastIndexByte(normalized, '/'); idx >= 0 {
		return normalized[idx+1:]
	}
	return normalized
}

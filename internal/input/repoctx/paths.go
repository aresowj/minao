package repoctx

import (
	"path"
	"strings"

	"github.com/aresowj/minao/internal/input/privacy"
)

var excludedDirectoryNames = map[string]bool{
	".git":          true,
	".expo":         true,
	".next":         true,
	".venv":         true,
	"__pycache__":   true,
	"__snapshots__": true,
	"build":         true,
	"coverage":      true,
	"dist":          true,
	"node_modules":  true,
	"target":        true,
	"vendor":        true,
}

var sensitiveDirectoryNames = map[string]bool{
	".aws":    true,
	".azure":  true,
	".docker": true,
	".gcloud": true,
	".gnupg":  true,
	".kube":   true,
	".ssh":    true,
	".vault":  true,
}

var sensitiveConfigDirectories = map[string]bool{
	"containers": true,
	"gcloud":     true,
	"gh":         true,
}

var sensitiveFileNames = map[string]bool{
	".dockercfg":                           true,
	".git-credentials":                     true,
	".htpasswd":                            true,
	".kubeconfig":                          true,
	".my.cnf":                              true,
	".netrc":                               true,
	".npmrc":                               true,
	".pgpass":                              true,
	".pgpass.conf":                         true,
	".pypirc":                              true,
	".vault-token":                         true,
	"access-token":                         true,
	"access_token":                         true,
	"application_default_credentials.json": true,
	"api-key":                              true,
	"api_key":                              true,
	"apikey":                               true,
	"auth.json":                            true,
	"credential":                           true,
	"credentials":                          true,
	"credentials.json":                     true,
	"id_dsa":                               true,
	"id_ecdsa":                             true,
	"id_ed25519":                           true,
	"id_rsa":                               true,
	"kubeconfig":                           true,
	"passwd":                               true,
	"password":                             true,
	"password.txt":                         true,
	"passwords":                            true,
	"private-key":                          true,
	"private_key":                          true,
	"secret":                               true,
	"service-account.json":                 true,
	"service_account.json":                 true,
	"secrets":                              true,
	"token":                                true,
	"tokens":                               true,
}

var sensitiveFileSuffixes = []string{
	".jks",
	".key",
	".keystore",
	".p12",
	".pem",
	".pfx",
	".secret",
}

var allowedEnvTemplates = map[string]bool{
	".env.example":  true,
	".env.sample":   true,
	".env.template": true,
}

var excludedBaseNames = map[string]bool{
	"package-lock.json": true,
	"yarn.lock":         true,
	"pnpm-lock.yaml":    true,
	"go.sum":            true,
}

var excludedBaseSuffixes = []string{
	".snap",
	".png",
	".jpg",
	".jpeg",
	".gif",
	".webp",
	".ico",
	".pdf",
}

// SensitivePath returns a non-empty reason when a repository-relative path
// must not be shared as expanded context: invalid traversal, VCS metadata,
// secret files/directories, excluded build/vendor directories, or lockfiles.
func SensitivePath(raw string) string {
	cleaned, ok := CleanPath(raw)
	if !ok {
		return "invalid path"
	}
	if reason := SecretPathReason(cleaned); reason != "" {
		return reason
	}
	base := strings.ToLower(path.Base(cleaned))
	if excludedBaseNames[base] || strings.Contains(base, ".generated.") {
		return "excluded generated file"
	}
	for _, suffix := range excludedBaseSuffixes {
		if strings.HasSuffix(base, suffix) {
			return "excluded generated file"
		}
	}
	parts := strings.Split(cleaned, "/")
	for i, part := range parts {
		if excludedDirectoryNames[strings.ToLower(part)] && i < len(parts)-1 {
			return "excluded directory"
		}
	}
	return ""
}

// SecretPathReason returns a non-empty reason when a path is malformed,
// reparses VCS metadata, or references secret files/directories. Unlike
// SensitivePath it does not reject generated-output directories such as
// build/, dist/, target/, coverage/, or vendor/.
func SecretPathReason(raw string) string {
	cleaned, ok := CleanPath(raw)
	if !ok {
		return "invalid path"
	}
	if decision := privacy.ClassifySensitivePath(cleaned, false); decision.Excluded {
		return decision.Reason
	}
	parts := strings.Split(cleaned, "/")
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "invalid path"
		}
		lower := strings.ToLower(part)
		if lower == ".git" {
			return "Git metadata"
		}
		if sensitiveDirectoryNames[lower] || (lower == ".config" && i+1 < len(parts) && sensitiveConfigDirectories[strings.ToLower(parts[i+1])]) ||
			(i < len(parts)-1 && isSensitiveFileName(part)) {
			return "secret directory"
		}
		if i == len(parts)-1 && isSensitiveFileName(part) {
			return "secret file"
		}
	}
	return ""
}

// CleanPath normalizes a repository-relative slash path and rejects absolute
// paths, traversal segments, and control characters.
func CleanPath(raw string) (string, bool) {
	value := strings.TrimSpace(raw)
	if value == "" || strings.ContainsAny(value, "\x00\r\n") || strings.HasPrefix(value, "/") || strings.HasPrefix(value, "\\") {
		return "", false
	}
	value = strings.ReplaceAll(value, "\\", "/")
	for _, part := range strings.Split(value, "/") {
		if part == ".." {
			return "", false
		}
	}
	cleaned := path.Clean(strings.TrimPrefix(value, "./"))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
}

func isSensitiveFileName(name string) bool {
	lower := strings.ToLower(name)
	if allowedEnvTemplates[lower] {
		return false
	}
	if sensitiveFileNames[lower] {
		return true
	}
	if strings.HasPrefix(lower, ".env") {
		return true
	}
	for _, prefix := range []string{
		"credential.", "credentials.",
		"secret.", "secrets.",
		"token.", "tokens.",
		"password.", "passwords.", "passwd.",
		"apikey.", "api-key.", "api_key.",
		"access-token.", "access_token.",
		"private-key.", "private_key.",
		"service-account.", "service_account.",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	for _, suffix := range sensitiveFileSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func isTestPath(p string) bool {
	lower := strings.ToLower(p)
	base := path.Base(lower)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if strings.HasSuffix(stem, "_test") || strings.HasSuffix(stem, ".test") || strings.HasSuffix(stem, ".spec") {
		return true
	}
	if strings.HasPrefix(stem, "test_") {
		return true
	}
	if strings.HasSuffix(stem, "test") && ext != "" && (ext == ".java" || ext == ".kt" || ext == ".cs") {
		return true
	}
	if strings.Contains(lower, "/__tests__/") || strings.Contains(lower, "/tests/") || strings.Contains(lower, "/test/") {
		return isSourceLikePath(p)
	}
	return false
}

func isConfigSchemaPath(p string) bool {
	lower := strings.ToLower(p)
	base := path.Base(lower)
	ext := path.Ext(base)
	if isSourceLikePath(p) {
		return false
	}
	if strings.Contains(base, "schema") || strings.Contains(base, "config") {
		return true
	}
	switch ext {
	case ".json", ".yaml", ".yml", ".toml", ".ini", ".xml", ".jsonc":
		return true
	}
	return strings.HasPrefix(lower, "schemas/") || strings.Contains(lower, "/schemas/")
}

var sourceExtensions = map[string]bool{
	".go": true, ".js": true, ".jsx": true, ".ts": true, ".tsx": true,
	".mjs": true, ".cjs": true, ".py": true, ".rb": true, ".rs": true,
	".java": true, ".kt": true, ".kts": true, ".c": true, ".h": true,
	".cc": true, ".cpp": true, ".hpp": true, ".cs": true, ".php": true,
	".swift": true, ".scala": true, ".sh": true, ".bash": true, ".zsh": true,
	".ps1": true, ".sql": true, ".proto": true, ".graphql": true, ".gql": true,
	".vue": true, ".svelte": true, ".lua": true, ".dart": true, ".ex": true,
	".exs": true, ".erl": true, ".hs": true, ".ml": true, ".clj": true,
}

func isSourceLikePath(p string) bool {
	ext := strings.ToLower(path.Ext(p))
	if sourceExtensions[ext] {
		return true
	}
	base := path.Base(p)
	switch base {
	case "Makefile", "Dockerfile", "Justfile", "BUILD", "WORKSPACE":
		return true
	}
	return false
}

func relatedTestPaths(changed string) []string {
	dir := path.Dir(changed)
	if dir == "." {
		dir = ""
	}
	base := path.Base(changed)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" || strings.HasSuffix(stem, "_test") || strings.HasSuffix(stem, ".test") || strings.HasSuffix(stem, ".spec") {
		return nil
	}
	join := func(name string) string {
		if dir == "" {
			return name
		}
		return dir + "/" + name
	}
	lowerExt := strings.ToLower(ext)
	var out []string
	switch lowerExt {
	case ".go":
		out = append(out, join(stem+"_test"+ext))
	case ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs", ".vue", ".svelte":
		out = append(out,
			join(stem+".test"+ext),
			join(stem+".spec"+ext),
			join(stem+".test"+ext+".ts"),
			join(stem+".spec"+ext+".ts"),
		)
	case ".py":
		out = append(out, join("test_"+stem+ext), join(stem+"_test"+ext))
	case ".java", ".kt", ".cs":
		upper := strings.ToUpper(stem[:1]) + stem[1:]
		out = append(out, join(upper+"Test"+ext), join(stem+"Test"+ext))
	case ".rb":
		out = append(out, join(stem+"_spec"+ext), join("test_"+stem+"_test"+ext))
	case ".rs":
		out = append(out, join(stem+"_test"+ext))
	}
	if lowerExt != ".rs" {
		// Go and other languages sometimes name package tests by directory.
		out = append(out, join(stem+"_tests"+ext))
	}
	return out
}

func isRelatedConfigPath(changed, candidate string) bool {
	if !isConfigSchemaPath(candidate) {
		return false
	}
	changedBase := strings.ToLower(path.Base(changed))
	changedExt := path.Ext(changedBase)
	stem := strings.TrimSuffix(changedBase, changedExt)
	if len(stem) < 3 {
		return false
	}
	candidateBase := strings.ToLower(path.Base(candidate))
	if strings.Contains(candidateBase, stem) {
		return true
	}
	return false
}

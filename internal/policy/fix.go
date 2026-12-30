// Package policy holds the trusted decision rules for guarded auto-fix and
// backend tool permissions. Target-provided files are never consulted here.
package policy

import (
	"fmt"
	"sort"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

// DowngradeReason is the stable machine-readable reason auto-fix is disabled.
type DowngradeReason string

const (
	DowngradeNone                     DowngradeReason = ""
	DowngradeNotRequested             DowngradeReason = "not_requested"
	DowngradeExplicitAuthorization    DowngradeReason = "explicit_authorization_required"
	DowngradeBackendNotFixCapable     DowngradeReason = "backend_not_fix_capable"
	DowngradeFixDenied                DowngradeReason = "fix_denied"
	DowngradeMetadataUnavailable      DowngradeReason = "metadata_unavailable"
	DowngradeCrossRepository          DowngradeReason = "cross_repository"
	DowngradeHeadUnresolved           DowngradeReason = "head_unresolved"
	DowngradeBaseUnresolved           DowngradeReason = "base_unresolved"
	DowngradeHeadIsBase               DowngradeReason = "head_is_base"
	DowngradeBranchInvalid            DowngradeReason = "branch_invalid"
	DowngradeProtectedPath            DowngradeReason = "protected_path"
	DowngradeRefFetchFailed           DowngradeReason = "ref_fetch_failed"
	DowngradeProtectedPathsUnverified DowngradeReason = "protected_paths_unverified"
	DowngradeHeadChanged              DowngradeReason = "head_changed"
	DowngradeWorkspaceCleanFailed     DowngradeReason = "workspace_clean_failed"
	DowngradeHeadCheckoutFailed       DowngradeReason = "head_checkout_failed"
	DowngradePushConfigFailed         DowngradeReason = "push_config_failed"
	DowngradeHookIsolationFailed      DowngradeReason = "hook_isolation_failed"
	DowngradeDependencySetupFailed    DowngradeReason = "dependency_setup_failed"
	DowngradePatchVerificationFailed  DowngradeReason = "patch_verification_failed"
	DowngradeUnsafePushTarget         DowngradeReason = "unsafe_push_target"
	DowngradeInvalidConfiguration     DowngradeReason = "invalid_configuration"
)

// Denial message constants mirror the legacy resolve-autofix wording so status
// comments and parity tests remain stable.
const (
	ReasonMetadataUnavailable  = "the PR metadata could not be fetched"
	ReasonCrossRepository      = "cross-repository (fork) PRs are not writable from this workflow"
	ReasonHeadUnresolved       = "the PR head branch could not be resolved"
	ReasonBaseUnresolved       = "the PR base branch could not be resolved"
	ReasonHeadIsBase           = "the PR head branch is the same as its base branch"
	ReasonHeadCommitUnresolved = "the PR head commit could not be resolved"
	ReasonRefFetchFailed       = "the PR base or head branch could not be fetched"
	ReasonProtectedUnverified  = "the PR's protected paths could not be verified"
	ReasonHeadMoved            = "the PR head moved after the auto-fix decision"
	ReasonDependencyInstall    = "the PR dependency install (npm ci) failed, so fixes cannot be verified in this run"
	ReasonPatchPackage         = "patch-package failed on the PR dependencies, so typecheck results would be unreliable"
	ReasonWorkspaceClean       = "the workspace could not be cleaned; refusing to run auto-fix"
	ReasonHeadCheckout         = "the vetted PR commit could not be checked out"
)

// ChangeMetadata is the immutable, platform-neutral change target metadata
// resolved from a verified forge lookup.
type ChangeMetadata struct {
	HeadRefName       string `json:"headRefName"`
	BaseRefName       string `json:"baseRefName"`
	HeadRefOID        string `json:"headRefOid"`
	IsCrossRepository bool   `json:"isCrossRepository"`
}

// PullRequestMetadata is a deprecated source-compatible alias for
// ChangeMetadata. Legacy JSON field names remain unchanged for state
// compatibility.
// Deprecated: use ChangeMetadata.
type PullRequestMetadata = ChangeMetadata

// FixGrant is the result of resolving or revalidating auto-fix permission.
// JSON field names match the legacy resolve-autofix contract. A denied grant
// never exposes a head ref or head OID.
type FixGrant struct {
	AllowFix          bool            `json:"allowFix"`
	HeadRef           string          `json:"headRef"`
	BaseRef           string          `json:"baseRef"`
	HeadOID           string          `json:"headOid"`
	IsCrossRepository bool            `json:"isCrossRepository"`
	DenyReason        string          `json:"denyReason"`
	Reason            DowngradeReason `json:"reason,omitempty"`
}

// Allowed reports whether the grant permits a guarded fix checkout.
func (g FixGrant) Allowed() bool {
	return g.AllowFix && g.HeadRef != "" && g.HeadOID != "" && g.HeadRef != g.BaseRef
}

// Downgrade returns a denied copy of the grant that never exposes a head ref
// or head commit for checkout.
func (g FixGrant) Downgrade(reason DowngradeReason, message string) FixGrant {
	return downgraded(g, reason, message)
}

// DefaultProtectedPaths returns the trusted reviewer configuration, agent
// settings, and patch paths that may never be changed by an auto-fix PR.
func DefaultProtectedPaths() []string {
	return []string{
		".claude",
		".mcp.json",
		".claude.json",
		".husky",
		".ripgreprc",
		".github/actions/**",
		".github/workflows/**",
		".github/path-filters.json",
		".github/pr-reviewer-*.json",
		".github/prompts/**",
		"scripts/pr-review*",
		"patches/**",
		"opencode.json",
		"opencode.jsonc",
		".opencode",
	}
}

// NormalizeProtectedPaths validates a protected path list. Patterns are
// repository-relative and must not be empty, absolute, or traverse upwards.
func NormalizeProtectedPaths(patterns []string) ([]string, error) {
	if len(patterns) == 0 {
		return nil, fmt.Errorf("policy: protected path list must not be empty")
	}
	out := make([]string, 0, len(patterns))
	seen := make(map[string]struct{}, len(patterns))
	for _, raw := range patterns {
		pattern := strings.TrimSpace(raw)
		if pattern == "" {
			return nil, fmt.Errorf("policy: protected path pattern must not be empty")
		}
		if strings.HasPrefix(pattern, "/") || strings.HasPrefix(pattern, `\`) || (len(pattern) >= 2 && pattern[1] == ':') {
			return nil, fmt.Errorf("policy: protected path pattern %q must be relative", raw)
		}
		pattern = strings.ReplaceAll(pattern, `\`, "/")
		pattern = strings.TrimPrefix(pattern, "./")
		if pattern == "" || pattern == "." || pattern == ".." || strings.HasPrefix(pattern, "../") ||
			strings.HasPrefix(pattern, "/") || strings.Contains(pattern, "\x00") {
			return nil, fmt.Errorf("policy: invalid protected path pattern %q", raw)
		}
		if strings.Contains(pattern, "/../") || strings.HasSuffix(pattern, "/..") {
			return nil, fmt.Errorf("policy: protected path pattern %q escapes the repository", raw)
		}
		if _, ok := seen[pattern]; ok {
			continue
		}
		seen[pattern] = struct{}{}
		out = append(out, pattern)
	}
	return out, nil
}

// EvaluateFixRequest applies the fail-closed metadata and protected-path gates.
func EvaluateFixRequest(meta ChangeMetadata, protectedChanges []string) FixGrant {
	grant := FixGrant{
		HeadRef:           meta.HeadRefName,
		BaseRef:           meta.BaseRefName,
		HeadOID:           meta.HeadRefOID,
		IsCrossRepository: meta.IsCrossRepository,
	}
	deny := func(reason DowngradeReason, message string) FixGrant {
		grant.AllowFix = false
		grant.HeadRef = ""
		grant.HeadOID = ""
		grant.Reason = reason
		grant.DenyReason = message
		return grant
	}
	if meta.IsCrossRepository {
		return deny(DowngradeCrossRepository, ReasonCrossRepository)
	}
	if strings.TrimSpace(meta.HeadRefName) == "" || ValidateBranchName(meta.HeadRefName) != nil {
		return deny(DowngradeHeadUnresolved, ReasonHeadUnresolved)
	}
	if strings.TrimSpace(meta.BaseRefName) == "" || ValidateBranchName(meta.BaseRefName) != nil {
		return deny(DowngradeBaseUnresolved, ReasonBaseUnresolved)
	}
	if meta.HeadRefName == meta.BaseRefName {
		return deny(DowngradeHeadIsBase, ReasonHeadIsBase)
	}
	if !ValidCommitOID(meta.HeadRefOID) {
		return deny(DowngradeHeadUnresolved, ReasonHeadCommitUnresolved)
	}
	if len(protectedChanges) > 0 {
		return deny(DowngradeProtectedPath, FormatProtectedPathDenial(protectedChanges))
	}
	grant.AllowFix = true
	return grant
}

// IsProtectedPath reports whether path matches any protected pattern. Matching
// is conservative: directory patterns cover descendants, and anchored patterns
// also protect nested copies in the repository.
func IsProtectedPath(path string, patterns []string) bool {
	normalized := normalizeRepoPath(path)
	if normalized == "" {
		return false
	}
	// .git is never legitimate PR content and always contains executable config.
	if normalized == ".git" || strings.HasPrefix(normalized, ".git/") ||
		strings.Contains(normalized, "/.git/") || strings.HasSuffix(normalized, "/.git") {
		return true
	}
	normalizedPatterns, err := NormalizeProtectedPaths(patterns)
	if err != nil {
		// Fail closed on an invalid trusted pattern list.
		return true
	}
	for _, pattern := range normalizedPatterns {
		if matchProtectedPattern(pattern, normalized) {
			return true
		}
	}
	return false
}

// ProtectedChanges filters paths to those matching the protected patterns,
// preserving input order and removing duplicates.
func ProtectedChanges(paths []string, patterns []string) []string {
	out := make([]string, 0)
	seen := make(map[string]struct{})
	for _, path := range paths {
		normalized := normalizeRepoPath(path)
		if normalized == "" {
			continue
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		if IsProtectedPath(normalized, patterns) {
			seen[normalized] = struct{}{}
			out = append(out, path)
		}
	}
	return out
}

// SanitizePathForComment keeps only a conservative character set so hostile
// file names cannot break Markdown code spans or inject markup.
func SanitizePathForComment(path string) string {
	cleaned := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r
		case r >= 'A' && r <= 'Z':
			return r
		case r >= '0' && r <= '9':
			return r
		case r == '.' || r == '_' || r == '-' || r == '/':
			return r
		default:
			return '_'
		}
	}, path)
	if len(cleaned) > 120 {
		cleaned = cleaned[:117] + "..."
	}
	if cleaned == "" {
		return "_"
	}
	return cleaned
}

// FormatProtectedPathDenial renders a bounded, sanitized denial reason listing
// at most ten changed protected paths.
func FormatProtectedPathDenial(paths []string) string {
	const maxListed = 10
	unique := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		if path == "" {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		unique = append(unique, path)
	}
	sort.Strings(unique)
	limit := len(unique)
	if limit > maxListed {
		limit = maxListed
	}
	names := make([]string, 0, limit)
	for _, path := range unique[:limit] {
		names = append(names, SanitizePathForComment(path))
	}
	list := strings.Join(names, ", ")
	if len(unique) > maxListed {
		list = fmt.Sprintf("%s (and %d more)", list, len(unique)-maxListed)
	}
	reason := fmt.Sprintf("the PR changes `%s`, which auto-fix cannot safely run against", list)
	if len(reason) > 800 {
		reason = reason[:797] + "..."
	}
	return reason
}

// ValidateBranchName rejects branch names that are unsafe as git refspecs or
// that git itself would reject. It implements the core check-ref-format rules
// without spawning a process.
func ValidateBranchName(name string) error {
	if name == "" {
		return fmt.Errorf("policy: branch name is empty")
	}
	if len(name) > 255 {
		return fmt.Errorf("policy: branch name is too long")
	}
	if name == "@" || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") ||
		strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") || strings.Contains(name, "//") {
		return fmt.Errorf("policy: invalid branch name %q", name)
	}
	if strings.HasPrefix(name, "refs/") {
		return fmt.Errorf("policy: branch name must not include a refs/ prefix")
	}
	if strings.Contains(name, "..") || strings.Contains(name, "@{") {
		return fmt.Errorf("policy: invalid branch name %q", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." || strings.HasSuffix(part, ".lock") {
			return fmt.Errorf("policy: invalid branch name %q", name)
		}
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == ' ' || r == '~' || r == '^' || r == ':' ||
			r == '?' || r == '*' || r == '[' || r == '\\' {
			return fmt.Errorf("policy: invalid branch name %q", name)
		}
	}
	return nil
}

// ValidCommitOID reports whether oid is a full 40- or 64-character hex commit
// object ID. Abbreviated or symbolic revisions are not accepted.
func ValidCommitOID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	for _, c := range oid {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// BackendFixCapable reports whether an existing v0.1 backend can be granted
// writable auto-fix. New backends are opt-in and never enabled implicitly.
func BackendFixCapable(backendID string) bool {
	switch strings.ToLower(strings.TrimSpace(backendID)) {
	case "claude", "opencode":
		return true
	default:
		return false
	}
}

// ValidateFixForBackend applies the explicit-authorization and backend
// capability gates before any workspace mutation.
func ValidateFixForBackend(grant FixGrant, requested, authorized bool, backendID string) FixGrant {
	if !requested {
		return downgraded(grant, DowngradeNotRequested, "")
	}
	if !authorized {
		return downgraded(grant, DowngradeExplicitAuthorization, "auto-fix requires explicit authorization")
	}
	if !BackendFixCapable(backendID) {
		return downgraded(grant, DowngradeBackendNotFixCapable, fmt.Sprintf("backend %q is not fix-capable for auto-fix", SanitizePathForComment(backendID)))
	}
	if !grant.AllowFix {
		reason := grant.Reason
		if reason == "" {
			reason = DowngradeFixDenied
		}
		message := grant.DenyReason
		if message == "" {
			message = "auto-fix was denied"
		}
		return downgraded(grant, reason, message)
	}
	if ValidateBranchName(grant.HeadRef) != nil {
		return downgraded(grant, DowngradeHeadUnresolved, ReasonHeadUnresolved)
	}
	if ValidateBranchName(grant.BaseRef) != nil {
		return downgraded(grant, DowngradeBaseUnresolved, ReasonBaseUnresolved)
	}
	if grant.HeadRef == grant.BaseRef {
		return downgraded(grant, DowngradeHeadIsBase, ReasonHeadIsBase)
	}
	if !ValidCommitOID(grant.HeadOID) {
		return downgraded(grant, DowngradeHeadUnresolved, ReasonHeadCommitUnresolved)
	}
	if grant.IsCrossRepository {
		return downgraded(grant, DowngradeCrossRepository, ReasonCrossRepository)
	}
	return grant
}

// BackendCapabilitiesFixCompatible reports whether declared capabilities allow
// the caller to request fix at all. Existing v0.1 harnesses declare bounded
// read-only defaults, so the explicit backend ID allowlist is authoritative.
func BackendCapabilitiesFixCompatible(_ review.Capabilities, backendID string) bool {
	return BackendFixCapable(backendID)
}

func downgraded(grant FixGrant, reason DowngradeReason, message string) FixGrant {
	grant.AllowFix = false
	grant.HeadRef = ""
	grant.HeadOID = ""
	grant.Reason = reason
	grant.DenyReason = message
	return grant
}

func normalizeRepoPath(path string) string {
	path = strings.ReplaceAll(path, `\`, "/")
	path = strings.TrimPrefix(path, "./")
	for strings.HasPrefix(path, "/") {
		path = strings.TrimPrefix(path, "/")
	}
	if path == "" || path == "." || path == ".." || strings.HasPrefix(path, "../") ||
		strings.Contains(path, "/../") || strings.HasSuffix(path, "/..") || strings.Contains(path, "\x00") {
		return ""
	}
	return path
}

func matchProtectedPattern(pattern, path string) bool {
	if strings.HasPrefix(pattern, "**/") {
		return matchGlob(pattern, path)
	}
	if matchGlob(pattern, path) {
		return true
	}
	// Protect nested copies of reviewer-controlled configuration as well as the
	// repository-root form.
	return matchGlob("**/"+pattern, path)
}

func matchGlob(pattern, path string) bool {
	return globMatch(pattern, path)
}

// globMatch matches a slash-separated path against a pattern supporting '*',
// '?', '[...]', and '**' (including across slashes). A bare directory pattern
// also matches descendants.
func globMatch(pattern, path string) bool {
	if !strings.ContainsAny(pattern, "*?[") {
		if path == pattern {
			return true
		}
		if !strings.Contains(pattern, "/") {
			// A bare name protects that name and any nested copy's directory tree.
			for _, part := range strings.Split(path, "/") {
				if part == pattern {
					return true
				}
			}
			return false
		}
		return strings.HasPrefix(path, pattern+"/")
	}
	return globMatchAt(pattern, path)
}

func globMatchAt(pattern, path string) bool {
	memo := make(map[[2]int]bool)
	visited := make(map[[2]int]bool)
	var match func(pi, si int) bool
	match = func(pi, si int) bool {
		key := [2]int{pi, si}
		if visited[key] {
			return memo[key]
		}
		visited[key] = true
		result := false
		for {
			if pi == len(pattern) {
				result = si == len(path)
				break
			}
			if pattern[pi] == '*' {
				if pi+1 < len(pattern) && pattern[pi+1] == '*' {
					pi += 2
					if pi < len(pattern) && pattern[pi] == '/' {
						pi++
						if match(pi, si) {
							result = true
							break
						}
					}
					for next := si; next <= len(path); next++ {
						if match(pi, next) {
							result = true
							break
						}
					}
					break
				}
				pi++
				for next := si; next <= len(path); next++ {
					if match(pi, next) {
						result = true
						break
					}
					if next == len(path) || path[next] == '/' {
						break
					}
				}
				break
			}
			if si == len(path) {
				result = false
				break
			}
			if pattern[pi] == '?' {
				if path[si] == '/' {
					result = false
					break
				}
				pi++
				si++
				continue
			}
			if pattern[pi] == '[' {
				end := strings.IndexByte(pattern[pi+1:], ']')
				if end < 0 {
					if pattern[pi] != path[si] {
						result = false
						break
					}
					pi++
					si++
					continue
				}
				class := pattern[pi+1 : pi+1+end]
				neg := strings.HasPrefix(class, "!") || strings.HasPrefix(class, "^")
				if neg {
					class = class[1:]
				}
				matched := false
				ch := path[si]
				for j := 0; j < len(class); j++ {
					if j+2 < len(class) && class[j+1] == '-' {
						if ch >= class[j] && ch <= class[j+2] {
							matched = true
						}
						j += 2
						continue
					}
					if class[j] == ch {
						matched = true
					}
				}
				if neg {
					matched = !matched
				}
				if !matched || ch == '/' {
					result = false
					break
				}
				pi += end + 2
				si++
				continue
			}
			if pattern[pi] != path[si] {
				result = false
				break
			}
			pi++
			si++
		}
		memo[key] = result
		return result
	}
	return match(0, 0)
}

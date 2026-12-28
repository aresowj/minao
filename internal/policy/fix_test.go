package policy

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestChangeMetadataAliasAndLegacyJSON(t *testing.T) {
	// PullRequestMetadata remains a source-compatible alias during migration.
	legacy := PullRequestMetadata{
		HeadRefName:       "feat/same-repo",
		BaseRefName:       "main",
		HeadRefOID:        "0123456789abcdef0123456789abcdef01234567",
		IsCrossRepository: true,
	}
	var neutral ChangeMetadata = legacy
	if neutral != legacy {
		t.Fatalf("alias mismatch: %+v != %+v", neutral, legacy)
	}
	data, err := json.Marshal(neutral)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"headRefName"`, `"baseRefName"`, `"headRefOid"`, `"isCrossRepository"`} {
		if !strings.Contains(string(data), key) {
			t.Fatalf("legacy JSON field %s missing from %s", key, data)
		}
	}
	var decoded ChangeMetadata
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded != neutral {
		t.Fatalf("roundtrip = %+v, want %+v", decoded, neutral)
	}
}

func TestEvaluateFixRequestDenialReasons(t *testing.T) {
	oid := "0123456789abcdef0123456789abcdef01234567"
	base := ChangeMetadata{
		HeadRefName:       "feat/same-repo",
		BaseRefName:       "main",
		HeadRefOID:        oid,
		IsCrossRepository: false,
	}

	allowed := EvaluateFixRequest(base, nil)
	if !allowed.AllowFix || !allowed.Allowed() {
		t.Fatalf("same-repo clean grant = %+v, want allowed", allowed)
	}
	if allowed.HeadRef != "feat/same-repo" || allowed.BaseRef != "main" || allowed.HeadOID != oid {
		t.Fatalf("grant fields = %+v", allowed)
	}
	if allowed.Reason != "" || allowed.DenyReason != "" {
		t.Fatalf("allowed grant carries denial: %+v", allowed)
	}

	forkMeta := base
	forkMeta.IsCrossRepository = true
	fork := EvaluateFixRequest(forkMeta, nil)
	if fork.AllowFix || fork.HeadRef != "" || fork.HeadOID != "" || fork.Reason != DowngradeCrossRepository {
		t.Fatalf("fork grant = %+v", fork)
	}
	if !fork.IsCrossRepository || !strings.Contains(fork.DenyReason, "fork") {
		t.Fatalf("fork reason = %q", fork.DenyReason)
	}

	noHead := base
	noHead.HeadRefName = ""
	checkDeny(t, "missing head", EvaluateFixRequest(noHead, nil), DowngradeHeadUnresolved, "could not be resolved")

	badHead := base
	badHead.HeadRefName = "-bad"
	checkDeny(t, "invalid head", EvaluateFixRequest(badHead, nil), DowngradeHeadUnresolved, "could not be resolved")

	noBase := base
	noBase.BaseRefName = ""
	checkDeny(t, "missing base", EvaluateFixRequest(noBase, nil), DowngradeBaseUnresolved, "base branch")

	headIsBase := base
	headIsBase.HeadRefName = "main"
	headIsBase.BaseRefName = "main"
	headIsBaseDenied := EvaluateFixRequest(headIsBase, nil)
	checkDeny(t, "head is base", headIsBaseDenied, DowngradeHeadIsBase, "base branch")

	noOID := base
	noOID.HeadRefOID = ""
	checkDeny(t, "missing head oid", EvaluateFixRequest(noOID, nil), DowngradeHeadUnresolved, "head commit")

	shortOID := base
	shortOID.HeadRefOID = "0123456789abcdef"
	checkDeny(t, "short head oid", EvaluateFixRequest(shortOID, nil), DowngradeHeadUnresolved, "head commit")

	protected := EvaluateFixRequest(base, []string{".husky/pre-commit"})
	checkDeny(t, "protected path", protected, DowngradeProtectedPath, ".husky/pre-commit")
	if !strings.Contains(protected.DenyReason, "auto-fix cannot safely run against") {
		t.Fatalf("protected reason = %q", protected.DenyReason)
	}
}

func checkDeny(t *testing.T, name string, grant FixGrant, reason DowngradeReason, messagePart string) {
	t.Helper()
	if grant.AllowFix || grant.Allowed() {
		t.Fatalf("%s: grant still allowed: %+v", name, grant)
	}
	if grant.HeadRef != "" || grant.HeadOID != "" {
		t.Fatalf("%s: denied grant exposes checkout ref/oid: %+v", name, grant)
	}
	if grant.Reason != reason {
		t.Fatalf("%s: reason = %q, want %q", name, grant.Reason, reason)
	}
	if !strings.Contains(grant.DenyReason, messagePart) {
		t.Fatalf("%s: deny reason %q does not contain %q", name, grant.DenyReason, messagePart)
	}
}

func TestProtectedPaths(t *testing.T) {
	patterns := DefaultProtectedPaths()
	protected := []string{
		".claude",
		".claude/settings.json",
		"nested/.claude/hooks/run.sh",
		".mcp.json",
		"nested/.mcp.json",
		".claude.json",
		".husky/pre-commit",
		".ripgreprc",
		".github/actions/pr-review-fix-checkout/action.yml",
		".github/workflows/ci.yml",
		"nested/.github/workflows/release.yml",
		"opencode.json",
		"nested/opencode.jsonc",
		".opencode/plugin/evil.js",
		"nested/.opencode/tool/evil.js",
		".github/path-filters.json",
		".github/pr-reviewer-providers.json",
		"nested/.github/pr-reviewer-skills.json",
		".github/prompts/review-base.md",
		"nested/.github/prompts/review.md",
		"scripts/pr-review.sh",
		"scripts/pr-review.test.mjs",
		"nested/scripts/pr-review-claude.mjs",
		"patches/expo.patch",
		"nested/patches/lock.patch",
		".git/hooks/pre-commit",
		".git",
	}
	for _, path := range protected {
		if !IsProtectedPath(path, patterns) {
			t.Errorf("IsProtectedPath(%q) = false, want true", path)
		}
	}
	allowed := []string{
		"src/main.go",
		"package.json",
		"docs/review.md",
		"src/husky.go",
		"src/claude/config.go",
	}
	for _, path := range allowed {
		if IsProtectedPath(path, patterns) {
			t.Errorf("IsProtectedPath(%q) = true, want false", path)
		}
	}
	filtered := ProtectedChanges([]string{"src/main.go", ".husky/pre-commit", "docs/a.md", ".claude/a", ".claude/a"}, patterns)
	if len(filtered) != 2 || filtered[0] != ".husky/pre-commit" || filtered[1] != ".claude/a" {
		t.Fatalf("ProtectedChanges = %v", filtered)
	}
	if _, err := NormalizeProtectedPaths(nil); err == nil {
		t.Fatal("NormalizeProtectedPaths(nil) must fail")
	}
	for _, bad := range []string{"", " ", "/abs", "../escape", "a/../../b", "bad\x00name"} {
		if _, err := NormalizeProtectedPaths([]string{bad}); err == nil {
			t.Errorf("NormalizeProtectedPaths(%q) succeeded", bad)
		}
	}
	if IsProtectedPath("src/main.go", []string{"../escape"}) != true {
		t.Fatal("invalid patterns must fail closed")
	}
}

func TestFormatProtectedPathDenialSanitizesAndBounds(t *testing.T) {
	hostile := FormatProtectedPathDenial([]string{".claude/`x`<b>@team"})
	if strings.ContainsAny(hostile, "<>@") {
		t.Fatalf("denial carries markup: %q", hostile)
	}
	if strings.Count(hostile, "`") != 2 {
		t.Fatalf("hostile denial has unexpected backticks: %q", hostile)
	}
	if !strings.Contains(hostile, ".claude/_x__b__team") {
		t.Fatalf("hostile path not sanitized conservatively: %q", hostile)
	}

	many := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		many = append(many, ".claude/file"+string(rune('a'+i)))
	}
	bounded := FormatProtectedPathDenial(many)
	if !strings.Contains(bounded, "(and 2 more)") {
		t.Fatalf("bounded denial missing count: %q", bounded)
	}
	if len(bounded) > 800 {
		t.Fatalf("bounded denial length = %d", len(bounded))
	}
	long := FormatProtectedPathDenial([]string{".claude/" + strings.Repeat("a", 500)})
	if len(long) > 800 {
		t.Fatalf("long denial length = %d", len(long))
	}
}

func TestValidateBranchNameAndOID(t *testing.T) {
	for _, valid := range []string{"feat/same-repo", "release/v1.2", "a_b-c.d/e", "main"} {
		if err := ValidateBranchName(valid); err != nil {
			t.Errorf("ValidateBranchName(%q) = %v", valid, err)
		}
	}
	for _, invalid := range []string{
		"", "-bad", "main..x", "a b", "a~1", "a^", "a:b", "a?", "a*", "a[b", `a\b`,
		"/main", "main/", "main//x", "a.lock", "@{x}", "refs/heads/main", "@",
		strings.Repeat("a", 256), "main.",
	} {
		if err := ValidateBranchName(invalid); err == nil {
			t.Errorf("ValidateBranchName(%q) succeeded", invalid)
		}
	}
	for _, oid := range []string{
		"0123456789abcdef0123456789abcdef01234567",
		strings.Repeat("A", 64),
	} {
		if !ValidCommitOID(oid) {
			t.Errorf("ValidCommitOID(%q) = false", oid)
		}
	}
	for _, oid := range []string{"", "abc1234", "0123456789abcdef0123456789abcdef0123456", strings.Repeat("g", 40)} {
		if ValidCommitOID(oid) {
			t.Errorf("ValidCommitOID(%q) = true", oid)
		}
	}
}

func TestBackendFixCapabilityAndValidation(t *testing.T) {
	for _, id := range []string{"claude", "opencode", " Claude "} {
		if !BackendFixCapable(id) {
			t.Errorf("BackendFixCapable(%q) = false", id)
		}
	}
	for _, id := range []string{"codex", "http", "deepseek", ""} {
		if BackendFixCapable(id) {
			t.Errorf("BackendFixCapable(%q) = true", id)
		}
	}

	oid := "0123456789abcdef0123456789abcdef01234567"
	grant := FixGrant{AllowFix: true, HeadRef: "feat/x", BaseRef: "main", HeadOID: oid}

	notRequested := ValidateFixForBackend(grant, false, true, "claude")
	checkDeny(t, "not requested", notRequested, DowngradeNotRequested, "")

	unauthorized := ValidateFixForBackend(grant, true, false, "claude")
	checkDeny(t, "unauthorized", unauthorized, DowngradeExplicitAuthorization, "explicit authorization")

	for _, id := range []string{"codex", "http", "unknown"} {
		denied := ValidateFixForBackend(grant, true, true, id)
		if denied.AllowFix || denied.Reason != DowngradeBackendNotFixCapable {
			t.Errorf("backend %q grant = %+v", id, denied)
		}
	}

	denied := ValidateFixForBackend(FixGrant{AllowFix: false, Reason: DowngradeProtectedPath, DenyReason: "protected"}, true, true, "claude")
	if denied.AllowFix || denied.Reason != DowngradeProtectedPath || denied.DenyReason != "protected" {
		t.Fatalf("denied grant lost reason: %+v", denied)
	}

	sameBase := grant
	sameBase.HeadRef = "main"
	checkDeny(t, "head is base", ValidateFixForBackend(sameBase, true, true, "claude"), DowngradeHeadIsBase, "base branch")

	cross := grant
	cross.IsCrossRepository = true
	checkDeny(t, "cross repo", ValidateFixForBackend(cross, true, true, "claude"), DowngradeCrossRepository, "fork")

	ok := ValidateFixForBackend(grant, true, true, "opencode")
	if !ok.AllowFix || !ok.Allowed() {
		t.Fatalf("valid grant rejected: %+v", ok)
	}
}

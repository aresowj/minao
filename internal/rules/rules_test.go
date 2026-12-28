package rules

import (
	"fmt"
	"strings"
	"testing"
)

func validRule(id string, paths ...string) Rule {
	if len(paths) == 0 {
		paths = []string{"src/**"}
	}
	return Rule{ID: id, Paths: paths, Instructions: "Review this scoped change carefully."}
}

func TestValidateRuleBoundsAndPatterns(t *testing.T) {
	valid := []Rule{
		validRule("go-module", "services/payments/**", "shared/**/*.go"),
		{
			ID:           "migrations",
			Paths:        []string{"db/migrations/**"},
			ExcludePaths: []string{"db/migrations/README.md"},
			Instructions: "Check forward-only migrations and rollback safety.",
		},
		validRule("spaces", "dir with space/**"),
		validRule("unicode", "docs/日本語/**"),
	}
	for _, rule := range valid {
		if err := Validate(rule); err != nil {
			t.Fatalf("Validate(%+v) = %v", rule, err)
		}
	}

	bad := []struct {
		name string
		rule Rule
		want string
	}{
		{"empty id", Rule{Paths: []string{"src/**"}, Instructions: "x"}, "rule id is required"},
		{"uppercase id", Rule{ID: "Bad", Paths: []string{"src/**"}, Instructions: "x"}, "must start with a lowercase"},
		{"bad id char", Rule{ID: "bad/id", Paths: []string{"src/**"}, Instructions: "x"}, "may contain only"},
		{"long id", Rule{ID: "a" + strings.Repeat("b", 64), Paths: []string{"src/**"}, Instructions: "x"}, "at most 64"},
		{"no paths", Rule{ID: "x", Instructions: "x"}, "at least one pattern"},
		{"too many paths", Rule{ID: "x", Paths: manyPatterns(MaxPatternsPerRule + 1), Instructions: "x"}, "at most 16"},
		{"empty pattern", Rule{ID: "x", Paths: []string{""}, Instructions: "x"}, "must not be empty"},
		{"absolute", Rule{ID: "x", Paths: []string{"/src/**"}, Instructions: "x"}, "without leading or trailing"},
		{"trailing slash", Rule{ID: "x", Paths: []string{"src/"}, Instructions: "x"}, "without leading or trailing"},
		{"parent traversal", Rule{ID: "x", Paths: []string{"src/../secret/**"}, Instructions: "x"}, "'.' or '..'"},
		{"dot segment", Rule{ID: "x", Paths: []string{"./src/**"}, Instructions: "x"}, "'.' or '..'"},
		{"double slash", Rule{ID: "x", Paths: []string{"src//foo"}, Instructions: "x"}, "empty segments"},
		{"backslash", Rule{ID: "x", Paths: []string{`src\\foo`}, Instructions: "x"}, "backslashes"},
		{"control", Rule{ID: "x", Paths: []string{"src/\nfoo"}, Instructions: "x"}, "control characters"},
		{"invalid glob", Rule{ID: "x", Paths: []string{"src/[ab]"}, Instructions: "x"}, "only '*', '?', and '**'"},
		{"brace", Rule{ID: "x", Paths: []string{"src/{a,b}"}, Instructions: "x"}, "only '*', '?', and '**'"},
		{"bad doublestar", Rule{ID: "x", Paths: []string{"src/**.go"}, Instructions: "x"}, "complete path segment"},
		{"long pattern", Rule{ID: "x", Paths: []string{strings.Repeat("a", MaxPatternBytes+1)}, Instructions: "x"}, "at most 256"},
		{"duplicate pattern", Rule{ID: "x", Paths: []string{"src/**", "src/**"}, Instructions: "x"}, "duplicate pattern"},
		{"duplicate exclude", Rule{ID: "x", Paths: []string{"src/**"}, ExcludePaths: []string{"a", "a"}, Instructions: "x"}, "duplicate pattern"},
		{"empty instructions", Rule{ID: "x", Paths: []string{"src/**"}, Instructions: " \n\t "}, "instructions must not be empty"},
		{"long instructions", Rule{ID: "x", Paths: []string{"src/**"}, Instructions: strings.Repeat("x", MaxInstructionsRunes+1)}, "at most 4096"},
		{"instruction NUL", Rule{ID: "x", Paths: []string{"src/**"}, Instructions: "a\x00b"}, "control characters"},
		{"instruction control", Rule{ID: "x", Paths: []string{"src/**"}, Instructions: "a\x1bb"}, "control characters"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(tc.rule)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func manyPatterns(count int) []string {
	out := make([]string, count)
	for i := range out {
		out[i] = fmt.Sprintf("dir%d/**", i)
	}
	return out
}

func TestValidateListRejectsDuplicatesAndTooMany(t *testing.T) {
	if err := ValidateList([]Rule{validRule("a"), validRule("a")}); err == nil || !strings.Contains(err.Error(), "duplicate rule id") {
		t.Fatalf("duplicate list error = %v", err)
	}
	list := make([]Rule, MaxRulesPerList+1)
	for i := range list {
		list[i] = validRule(fmt.Sprintf("rule-%d", i), fmt.Sprintf("dir%d/**", i))
	}
	if err := ValidateList(list); err == nil || !strings.Contains(err.Error(), "at most 32") {
		t.Fatalf("oversized list error = %v", err)
	}
	if err := ValidateList(nil); err != nil {
		t.Fatalf("empty list rejected: %v", err)
	}
}

func TestMergeOverridesInPlaceAndAppendsDeterministically(t *testing.T) {
	base := []Rule{
		validRule("module", "modules/a/**"),
		validRule("tests", "**/*_test.go"),
	}
	overlay := []Rule{
		{ID: "module", Paths: []string{"modules/b/**"}, Instructions: "profile module override"},
		validRule("sensitive", ".github/workflows/**"),
	}
	merged, err := Merge(base, overlay)
	if err != nil {
		t.Fatal(err)
	}
	if len(merged) != 3 {
		t.Fatalf("merged len = %d, want 3: %+v", len(merged), merged)
	}
	if merged[0].ID != "module" || merged[0].Paths[0] != "modules/b/**" || merged[0].Instructions != "profile module override" {
		t.Fatalf("override did not replace in place: %+v", merged[0])
	}
	if merged[1].ID != "tests" || merged[2].ID != "sensitive" {
		t.Fatalf("order = %s, %s", merged[1].ID, merged[2].ID)
	}
	// Mutating the result or overlay must not affect the base.
	merged[1].Paths[0] = "mutated/**"
	overlay[1].Paths[0] = "mutated/**"
	if base[1].Paths[0] != "**/*_test.go" || merged[2].Paths[0] != ".github/workflows/**" {
		t.Fatal("Merge did not defensively clone slices")
	}
}

func TestMergeBoundsEffectiveRules(t *testing.T) {
	base := make([]Rule, MaxRulesPerList)
	for i := range base {
		base[i] = validRule(fmt.Sprintf("base%d", i), fmt.Sprintf("base%d/**", i))
	}
	first := make([]Rule, MaxRulesPerList)
	for i := range first {
		first[i] = validRule(fmt.Sprintf("first%d", i), fmt.Sprintf("first%d/**", i))
	}
	merged, err := Merge(base, first)
	if err != nil {
		t.Fatalf("first merge: %v", err)
	}
	if len(merged) != MaxEffectiveRules {
		t.Fatalf("merged len = %d", len(merged))
	}
	if _, err := Merge(merged, []Rule{validRule("one-more", "extra/**")}); err == nil || !strings.Contains(err.Error(), "at most 64") {
		t.Fatalf("overflow merge error = %v", err)
	}
}

func TestMatchPathGlobSemantics(t *testing.T) {
	tests := []struct {
		pattern string
		path    string
		want    bool
	}{
		{"src/**", "src/a.go", true},
		{"src/**", "src/nested/deep/a.go", true},
		{"src/*", "src/a.go", true},
		{"src/*", "src/nested/a.go", false},
		{"**/*.go", "main.go", true},
		{"**/*.go", "a/b/main.go", true},
		{"**/*.go", "a/b/main.txt", false},
		{"src/**/test.go", "src/test.go", true},
		{"src/**/test.go", "src/a/b/test.go", true},
		{"**", "any/path.txt", true},
		{"services/payments/?pi.go", "services/payments/api.go", true},
		{"services/payments/?pi.go", "services/payments/xapi.go", false},
		{"dir with space/**", "dir with space/file.txt", true},
		{"docs/日本語/**", "docs/日本語/file.md", true},
		{"src/**", "src", true},
		{"src/**", "srcx/a.go", false},
		{"src/a.go", "src/a.go", true},
		{"src/a.go", "src/b.go", false},
		{"../**", "a.go", false},
	}
	for _, tc := range tests {
		if got := MatchPath(tc.pattern, tc.path); got != tc.want {
			t.Errorf("MatchPath(%q, %q) = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
}

func TestMatchPathComplexDoublestarAndSegmentWildcards(t *testing.T) {
	tests := []struct {
		pattern string
		path    string
		want    bool
	}{
		{"a/**/b/**/c", "a/b/c", true},
		{"a/**/b/**/c", "a/x/b/y/z/c", true},
		{"a/**/b/**/c", "a/x/b/y/z/d", false},
		{"src/*/test?.go", "src/pkg/test1.go", true},
		{"src/*/test?.go", "src/pkg/test12.go", false},
		{"docs/日本語/**", "docs/日本語/深/section.md", true},
		{"**/a/**", "a", true},
		{"**/a/**", "x/a/y", true},
		{"**/a/**", "x/b/y", false},
	}
	for _, tc := range tests {
		if got := MatchPath(tc.pattern, tc.path); got != tc.want {
			t.Errorf("MatchPath(%q, %q) = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
		if err := ValidatePattern(tc.pattern); err != nil {
			t.Errorf("ValidatePattern(%q) = %v", tc.pattern, err)
		}
	}
}

func TestMatchBoundsRetainedChangesPerRule(t *testing.T) {
	changes := make([]Change, maxMatchedChangesPerRule+20)
	for i := range changes {
		changes[i] = Change{Status: "M", Path: fmt.Sprintf("src/file-%03d.go", i)}
	}
	matched := Match([]Rule{validRule("src", "src/**")}, changes)
	if len(matched) != 1 || len(matched[0].Changes) != maxMatchedChangesPerRule {
		t.Fatalf("bounded matches = %+v", matched)
	}
	if matched[0].Changes[0].Path != "src/file-000.go" ||
		matched[0].Changes[maxMatchedChangesPerRule-1].Path != fmt.Sprintf("src/file-%03d.go", maxMatchedChangesPerRule-1) {
		t.Fatalf("matched change order changed: first=%q last=%q",
			matched[0].Changes[0].Path, matched[0].Changes[maxMatchedChangesPerRule-1].Path)
	}
}

func TestMatchIncludeExcludeRenameDeletionAndOrder(t *testing.T) {
	ruleList := []Rule{
		{
			ID:           "migrations",
			Paths:        []string{"db/migrations/**"},
			ExcludePaths: []string{"db/migrations/README.md"},
			Instructions: "Check migration safety.",
		},
		{
			ID:           "go",
			Paths:        []string{"**/*.go"},
			Instructions: "Check Go behavior.",
		},
		{
			ID:           "sensitive",
			Paths:        []string{".github/workflows/**", "internal/auth/**"},
			Instructions: "Check sensitive code.",
		},
		{
			ID:           "unused",
			Paths:        []string{"docs/**"},
			Instructions: "Docs only.",
		},
	}
	changes := []Change{
		{Status: "A", Path: "db/migrations/001_init.sql"},
		{Status: "M", Path: "db/migrations/README.md"},
		{Status: "R100", Path: "pkg/new.go", OldPath: "internal/auth/session.go"},
		{Status: "D", Path: "db/migrations/002_old.sql"},
		{Status: "R100", Path: "db/migrations/003_moved.sql", OldPath: "legacy/moved.sql"},
		{Status: "M", Path: "pkg/new.go"},
	}
	matched := Match(ruleList, changes)
	if len(matched) != 3 {
		t.Fatalf("matched len = %d, want 3: %+v", len(matched), matched)
	}
	if matched[0].Rule.ID != "migrations" || matched[1].Rule.ID != "go" || matched[2].Rule.ID != "sensitive" {
		t.Fatalf("matched order = %s, %s, %s", matched[0].Rule.ID, matched[1].Rule.ID, matched[2].Rule.ID)
	}
	// Migrations matches add, delete, and rename destination; not README.
	if len(matched[0].Changes) != 3 {
		t.Fatalf("migration matches = %+v", matched[0].Changes)
	}
	if matched[0].Changes[0].Path != "db/migrations/001_init.sql" ||
		matched[0].Changes[1].Path != "db/migrations/002_old.sql" ||
		matched[0].Changes[2].Path != "db/migrations/003_moved.sql" {
		t.Fatalf("migration change order = %+v", matched[0].Changes)
	}
	// Go rule matches rename destination and modified Go file only.
	if len(matched[1].Changes) != 2 || matched[1].Changes[0].Path != "pkg/new.go" {
		t.Fatalf("go matches = %+v", matched[1].Changes)
	}
	// Sensitive matches a rename moving a file out of internal/auth.
	if len(matched[2].Changes) != 1 || matched[2].Changes[0].OldPath != "internal/auth/session.go" {
		t.Fatalf("sensitive matches = %+v", matched[2].Changes)
	}
	// Excluded path does not match even on its own.
	if got := Match([]Rule{ruleList[0]}, []Change{{Status: "M", Path: "db/migrations/README.md"}}); len(got) != 0 {
		t.Fatalf("excluded path matched: %+v", got)
	}
	// Rename from excluded to included path still applies.
	if got := Match([]Rule{ruleList[0]}, []Change{{Status: "R100", Path: "db/migrations/003.sql", OldPath: "db/migrations/README.md"}}); len(got) != 1 {
		t.Fatalf("rename into migrations did not match: %+v", got)
	}
	// Rename from included to excluded path still applies because the old path
	// was inside the protected scope.
	if got := Match([]Rule{ruleList[0]}, []Change{{Status: "R100", Path: "db/migrations/README.md", OldPath: "db/migrations/004.sql"}}); len(got) != 1 {
		t.Fatalf("rename out of migrations did not match: %+v", got)
	}
}

func TestValidateEffectiveAllowsMergedLimitAndRejectsOverflow(t *testing.T) {
	effective := make([]Rule, MaxEffectiveRules)
	for i := range effective {
		effective[i] = validRule(fmt.Sprintf("effective-%d", i), fmt.Sprintf("dir%d/**", i))
	}
	if err := ValidateEffective(effective); err != nil {
		t.Fatalf("ValidateEffective(64) = %v", err)
	}
	if err := ValidateEffective(append(effective, validRule("overflow", "overflow/**"))); err == nil || !strings.Contains(err.Error(), "at most 64") {
		t.Fatalf("ValidateEffective(65) = %v, want effective limit error", err)
	}
	if err := ValidateEffective([]Rule{validRule("dup"), validRule("dup")}); err == nil || !strings.Contains(err.Error(), "duplicate rule id") {
		t.Fatalf("ValidateEffective duplicate = %v", err)
	}
	if err := ValidateList(effective); err == nil || !strings.Contains(err.Error(), "at most 32") {
		t.Fatalf("ValidateList(64) = %v, want per-layer limit error", err)
	}
}

func TestRenderTrustedMarkdownOnlyUsesTrustedFields(t *testing.T) {
	matched := []Matched{
		{
			Rule:    validRule("module", "services/payments/**"),
			Changes: []Change{{Path: "IGNORE_THIS_TARGET_PATH"}},
		},
		{
			Rule: Rule{ID: "tests", Paths: []string{"**/*_test.go"}, Instructions: "Check focused tests."},
		},
	}
	got := RenderTrustedMarkdown(matched)
	if !strings.Contains(got, "### Rule `module`") || !strings.Contains(got, "Review this scoped change carefully.") {
		t.Fatalf("missing trusted rule content: %q", got)
	}
	if strings.Contains(got, "IGNORE_THIS_TARGET_PATH") {
		t.Fatalf("target path leaked into trusted markdown: %q", got)
	}
	if strings.Index(got, "`module`") > strings.Index(got, "`tests`") {
		t.Fatalf("rule order changed: %q", got)
	}
	if RenderTrustedMarkdown(nil) != "" {
		t.Fatal("empty matched rules rendered non-empty")
	}
}

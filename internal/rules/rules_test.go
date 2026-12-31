package rules

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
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
		{
			ID:           "multiline",
			Paths:        []string{"src/**"},
			Instructions: "Check this\trule\ncarefully.",
		},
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
		{"pattern C1 control", Rule{ID: "x", Paths: []string{"src/\u0085foo"}, Instructions: "x"}, "control characters"},
		{"pattern format control", Rule{ID: "x", Paths: []string{"src/\u202efoo"}, Instructions: "x"}, "format controls"},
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
		{"instruction carriage return", Rule{ID: "x", Paths: []string{"src/**"}, Instructions: "a\rb"}, "control characters"},
		{"instruction C1 control", Rule{ID: "x", Paths: []string{"src/**"}, Instructions: "a\u0085b"}, "control characters"},
		{"instruction format control", Rule{ID: "x", Paths: []string{"src/**"}, Instructions: "a\u200bb"}, "format controls"},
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

func TestMatchWithLimitationsBoundsAdversarialLongPathWork(t *testing.T) {
	paths := make([]string, MaxPatternsPerRule)
	for i := range paths {
		paths[i] = fmt.Sprintf("**/nope%02d", i)
	}
	list := make([]Rule, MaxEffectiveRules)
	for i := range list {
		list[i] = Rule{
			ID:           fmt.Sprintf("adversarial-%02d", i),
			Paths:        append([]string(nil), paths...),
			Instructions: "Check adversarial paths.",
		}
	}
	longPath := strings.Repeat("a/", 2047) + "a"
	if len(longPath) > review.MaxChangedPathBytes {
		t.Fatalf("test path length = %d", len(longPath))
	}
	matched, limitations := MatchWithLimitations(list, []review.ChangedFile{{Status: "M", Path: longPath}})
	if len(limitations) != 1 ||
		!strings.Contains(limitations[0], "bounded work limit") ||
		!strings.Contains(limitations[0], "incomplete") {
		t.Fatalf("limitations = %v, want bounded incomplete evaluation limitation", limitations)
	}
	for _, rule := range matched {
		if rule.ID == "" {
			t.Fatalf("matched rule missing id: %+v", rule)
		}
	}
}

func TestMatchWithLimitationsNormalEvaluationHasNoLimitation(t *testing.T) {
	matched, limitations := MatchWithLimitations(
		[]Rule{validRule("src", "src/**")},
		[]review.ChangedFile{{Status: "M", Path: "src/a.go"}},
	)
	if len(limitations) != 0 {
		t.Fatalf("unexpected limitations = %v", limitations)
	}
	if len(matched) != 1 || matched[0].ID != "src" {
		t.Fatalf("matched = %+v, want src", matched)
	}
}

func TestMatchReturnsApplicableRulesWithoutPerHitDetails(t *testing.T) {
	changes := make([]review.ChangedFile, 200)
	for i := range changes {
		changes[i] = review.ChangedFile{Status: "M", Path: fmt.Sprintf("src/file-%03d.go", i)}
	}
	matched := Match([]Rule{validRule("src", "src/**")}, changes)
	if len(matched) != 1 || matched[0].ID != "src" {
		t.Fatalf("applicable rules = %+v, want only src", matched)
	}
	if len(matched[0].Paths) != 1 || matched[0].Paths[0] != "src/**" {
		t.Fatalf("matched rule was not preserved: %+v", matched[0])
	}
	// Matching scans all changes without accumulating per-hit details.
	tailMatch := make([]review.ChangedFile, 150)
	for i := range tailMatch {
		tailMatch[i] = review.ChangedFile{Status: "M", Path: fmt.Sprintf("docs/file-%03d.md", i)}
	}
	tailMatch = append(tailMatch, review.ChangedFile{Status: "D", Path: "src/deleted.go"})
	matched = Match([]Rule{validRule("src", "src/**")}, tailMatch)
	if len(matched) != 1 || matched[0].ID != "src" {
		t.Fatalf("tail match = %+v, want src", matched)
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
	changes := []review.ChangedFile{
		{Status: "A", Path: "db/migrations/001_init.sql"},
		{Status: "M", Path: "db/migrations/README.md"},
		{Status: "R100", Path: "pkg/new.go", OldPath: "internal/auth/session.go"},
		{Status: "D", Path: "db/migrations/002_old.sql"},
		{Status: "R100", Path: "db/migrations/003_moved.sql", OldPath: "legacy/moved.sql"},
		{Status: "M", Path: "pkg/new.go"},
	}
	matched := Match(ruleList, changes)
	wantIDs := []string{"migrations", "go", "sensitive"}
	if len(matched) != len(wantIDs) {
		t.Fatalf("matched len = %d, want %d: %+v", len(matched), len(wantIDs), matched)
	}
	for i, id := range wantIDs {
		if matched[i].ID != id {
			t.Fatalf("matched[%d] = %q, want %q", i, matched[i].ID, id)
		}
	}
	// Deleted paths match.
	if got := Match(ruleList, []review.ChangedFile{{Status: "D", Path: "db/migrations/002_old.sql"}}); len(got) != 1 || got[0].ID != "migrations" {
		t.Fatalf("deletion did not match migrations: %+v", got)
	}
	// Rename destination path matches.
	if got := Match(ruleList, []review.ChangedFile{{Status: "R100", Path: "db/migrations/003_moved.sql", OldPath: "legacy/moved.sql"}}); len(got) != 1 || got[0].ID != "migrations" {
		t.Fatalf("rename destination did not match migrations: %+v", got)
	}
	// Rename source path matches even when the destination is another scope.
	if got := Match(ruleList, []review.ChangedFile{{Status: "R100", Path: "pkg/session.go", OldPath: "internal/auth/session.go"}}); len(got) != 2 || got[0].ID != "go" || got[1].ID != "sensitive" {
		t.Fatalf("rename source did not match sensitive: %+v", got)
	}
	// Excluded path does not match even on its own.
	if got := Match([]Rule{ruleList[0]}, []review.ChangedFile{{Status: "M", Path: "db/migrations/README.md"}}); len(got) != 0 {
		t.Fatalf("excluded path matched: %+v", got)
	}
	// Rename from excluded to included path still applies.
	if got := Match([]Rule{ruleList[0]}, []review.ChangedFile{{Status: "R100", Path: "db/migrations/003.sql", OldPath: "db/migrations/README.md"}}); len(got) != 1 {
		t.Fatalf("rename into migrations did not match: %+v", got)
	}
	// Rename from included to excluded path still applies because the old path
	// was inside the protected scope.
	if got := Match([]Rule{ruleList[0]}, []review.ChangedFile{{Status: "R100", Path: "db/migrations/README.md", OldPath: "db/migrations/004.sql"}}); len(got) != 1 {
		t.Fatalf("rename out of migrations did not match: %+v", got)
	}
}

func TestValidateEffectiveAllowsCombinedLimitAndRejectsOverflow(t *testing.T) {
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
	applicable := []Rule{
		validRule("module", "services/payments/**"),
		{ID: "tests", Paths: []string{"**/*_test.go"}, Instructions: "Check focused tests."},
	}
	got := RenderTrustedMarkdown(applicable)
	if !strings.Contains(got, "### Rule `module`") || !strings.Contains(got, "Review this scoped change carefully.") {
		t.Fatalf("missing trusted rule content: %q", got)
	}
	if strings.Contains(got, "services/payments/**") {
		t.Fatalf("rule patterns leaked into trusted markdown: %q", got)
	}
	if strings.Index(got, "`module`") > strings.Index(got, "`tests`") {
		t.Fatalf("rule order changed: %q", got)
	}
	if RenderTrustedMarkdown(nil) != "" {
		t.Fatal("empty applicable rules rendered non-empty")
	}
}

// MatchPath reports whether a repository-relative slash path matches a
// validated rule pattern. Invalid patterns match nothing.
func MatchPath(pattern, path string) bool {
	if err := ValidatePattern(pattern); err != nil {
		return false
	}
	budget := &workBudget{remaining: MaxMatchWork}
	target, ok := splitMatchPathInto(nil, path, budget)
	if !ok {
		return false
	}
	return matchSegments(compilePattern(pattern), target, budget)
}

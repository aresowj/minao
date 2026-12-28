package repoctx

import (
	"context"
	"sort"
	"strings"
	"testing"
)

type fakeTree struct {
	label     string
	files     map[string]string
	listCalls int
	readCalls int
	readLimit int64
}

func (t *fakeTree) Label() string { return t.label }

func (t *fakeTree) List(_ context.Context, limit int) ([]string, bool, error) {
	t.listCalls++
	paths := make([]string, 0, len(t.files))
	for p := range t.files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	if limit > 0 && len(paths) > limit {
		return paths[:limit], true, nil
	}
	return paths, false, nil
}

func (t *fakeTree) Read(ctx context.Context, p string, maxBytes int64) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	t.readCalls++
	t.readLimit = maxBytes
	data, ok := t.files[p]
	if !ok {
		return nil, false, ErrNotFound
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, true, nil
	}
	return []byte(data), false, nil
}

func collectResult(t *testing.T, tree FileTree, files []string, diff string, limits Limits) Result {
	t.Helper()
	result, err := Collect(context.Background(), Request{
		Tree:         tree,
		ChangedFiles: files,
		Diff:         diff,
		Limits:       limits,
	})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	return result
}

func blockByPrefix(result Result, prefix string) (string, string, bool) {
	for _, block := range result.Blocks {
		if strings.HasPrefix(block.Label, prefix) {
			return block.Label, block.Text, true
		}
	}
	return "", "", false
}

func TestParseUnifiedDiffPreservesLinesStartingWithHeaderMarkers(t *testing.T) {
	diff := `diff --git a/a.go b/a.go
--- a/a.go
+++ b/a.go
@@ -1,2 +1,2 @@
 package a
--- old marker
+++ new marker
`
	files := parseUnifiedDiff(diff)
	fd, ok := files["a.go"]
	if !ok {
		t.Fatalf("parseUnifiedDiff missing a.go: %+v", files)
	}
	if !fd.addedLines[2] || len(fd.addedText) != 1 || fd.addedText[0] != "++ new marker" {
		t.Fatalf("added marker line was misparsed: %+v", fd)
	}
	if len(fd.removedText) != 1 || fd.removedText[0] != "-- old marker" {
		t.Fatalf("removed marker line was misparsed: %+v", fd)
	}
}

func TestParseUnifiedDiffTreatsTrailingContextAsComplete(t *testing.T) {
	diff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,1 @@\n-old\n+new\n"
	files := parseUnifiedDiff(diff)
	fd, ok := files["a.go"]
	if !ok || !fd.addedLines[1] || len(fd.removedText) != 1 || fd.removedText[0] != "old" {
		t.Fatalf("parseUnifiedDiff = %+v", files)
	}
}

func TestCollectIncludesBoundedRelatedDefinitionsCallersTestsAndConfig(t *testing.T) {
	tree := &fakeTree{
		label: "staged Git index (not the working tree)",
		files: map[string]string{
			"internal/app/widget.go": `package app

type Widget struct {
	Name string
}

func (w *Widget) Render() string {
	return w.Name
}

func CreateWidget(name string) *Widget {
	return &Widget{Name: name}
}
`,
			"internal/app/other.go": `package app

type Other struct{}

func (o *Other) Render() string {
	return "other"
}
`,
			"internal/app/caller.go": `package app

func UseWidget() string {
	w := CreateWidget("x")
	return w.Render()
}
`,
			"internal/app/widget_test.go": `package app

import "testing"

func TestCreateWidget(t *testing.T) {
	if CreateWidget("x").Name != "x" {
		t.Fatal("unexpected name")
	}
}
`,
			"schemas/widget.schema.json": `{
  "properties": {
    "Widget": {"type": "string"},
    "CreateWidget": {"type": "object"}
  }
}
`,
			".env":        "SECRET_TOKEN=repoctx-secret-canary\n",
			"vendor/x.go": "package vendor\nfunc CreateWidget() {}\n",
		},
	}
	diff := "diff --git a/internal/app/widget.go b/internal/app/widget.go\n" +
		"--- a/internal/app/widget.go\n" +
		"+++ b/internal/app/widget.go\n" +
		"@@ -5,6 +5,12 @@ type Widget struct {\n" +
		" \tName string\n" +
		" }\n" +
		" \n" +
		"+func (w *Widget) Render() string {\n" +
		"+\treturn w.Name\n" +
		"+}\n" +
		"+\n" +
		" func CreateWidget(name string) *Widget {\n" +
		" \treturn &Widget{Name: name}\n" +
		" }\n"
	result := collectResult(t, tree, []string{"internal/app/widget.go"}, diff, Limits{})
	var labels []string
	for _, block := range result.Blocks {
		labels = append(labels, block.Label)
		if strings.Contains(block.Text, "repoctx-secret-canary") {
			t.Fatalf("secret file content leaked into %s", block.Label)
		}
	}
	if len(result.Blocks) == 0 {
		t.Fatal("expected repository context blocks")
	}
	if _, text, ok := blockByPrefix(result, "repo:definition:"); !ok || !strings.Contains(text, "internal/app/other.go") || !strings.Contains(text, "Render") {
		t.Fatalf("definition blocks = %v\nresult = %+v", labels, result)
	}
	if _, text, ok := blockByPrefix(result, "repo:caller:"); !ok || !strings.Contains(text, "internal/app/caller.go") || !strings.Contains(text, "UseWidget") {
		t.Fatalf("caller blocks = %v\nresult = %+v", labels, result)
	}
	if _, text, ok := blockByPrefix(result, "repo:test:"); !ok || !strings.Contains(text, "TestCreateWidget") {
		t.Fatalf("test blocks = %v\nresult = %+v", labels, result)
	}
	if _, text, ok := blockByPrefix(result, "repo:config:"); !ok || !strings.Contains(text, "widget.schema.json") {
		t.Fatalf("config blocks = %v\nresult = %+v", labels, result)
	}
	if _, text, ok := blockByPrefix(result, "repo:coverage"); !ok || !strings.Contains(text, "staged Git index") || !strings.Contains(text, "Analyzed changed files: 1") {
		t.Fatalf("coverage block missing/incorrect: %q", text)
	}
	if strings.Contains(strings.Join(labels, "\n"), "vendor/") {
		t.Fatalf("excluded vendor file appeared in labels: %v", labels)
	}
	for _, block := range result.Blocks {
		if strings.Contains(block.Label, ".env") || strings.Contains(block.Text, "SECRET_TOKEN") {
			t.Fatalf("secret path appeared in context: %+v", block)
		}
	}
}

func TestCollectCalleesAndLimitsReportCoverage(t *testing.T) {
	tree := &fakeTree{
		label: "pinned commit abc",
		files: map[string]string{
			"a.go": "package a\nfunc Changed() int { return helper() }\n",
			"b.go": "package a\nfunc helper() int { return 1 }\n",
			"c.go": "package a\nfunc Other() int { return Changed() }\n",
		},
	}
	diff := `diff --git a/a.go b/a.go
--- a/a.go
+++ b/a.go
@@ -1,1 +1,1 @@
-package a
+package a
+func Changed() int { return helper() }
`
	result := collectResult(t, tree, []string{"a.go"}, diff, Limits{MaxContextBytes: 2200, MaxRelatedFiles: 1, MaxSnippetLines: 4})
	if _, text, ok := blockByPrefix(result, "repo:callee:"); !ok || !strings.Contains(text, "helper") {
		t.Fatalf("callee block missing: %+v", result)
	}
	foundLimit := false
	for _, lim := range result.Limitations {
		if strings.Contains(lim, "limit") || strings.Contains(lim, "Omitted") || strings.Contains(lim, "truncated") {
			foundLimit = true
		}
	}
	if !foundLimit {
		t.Fatalf("expected limit limitation, got %+v", result.Limitations)
	}
	if _, text, ok := blockByPrefix(result, "repo:coverage"); !ok || !strings.Contains(text, "Omitted") {
		t.Fatalf("coverage did not report omissions: %q", text)
	}
}

func TestCollectNoChangedFilesReportsCoverageAndSecretPathsAreSkipped(t *testing.T) {
	tree := &fakeTree{label: "pinned commit", files: map[string]string{"a.go": "package a"}}
	result := collectResult(t, tree, []string{".env", "vendor/x.go"}, "", Limits{})
	if tree.listCalls != 0 || tree.readCalls != 0 {
		t.Fatalf("clean or sensitive scope still read tree: list=%d read=%d", tree.listCalls, tree.readCalls)
	}
	if _, text, ok := blockByPrefix(result, "repo:coverage"); !ok || !strings.Contains(text, "Analyzed changed files: 0") {
		t.Fatalf("coverage = %q", text)
	}
	if len(result.Blocks) != 1 {
		t.Fatalf("expected only coverage block, got %+v", result.Blocks)
	}
}

func TestCollectContextByteLimitIsBounded(t *testing.T) {
	var big strings.Builder
	big.WriteString("package big\n")
	filler := strings.Repeat("x", 180)
	for i := 0; i < 100; i++ {
		big.WriteString("func Caller" + string(rune('A'+i%26)) + "() { Target(); /* " + filler + " */ }\n")
	}
	tree := &fakeTree{
		label: "index",
		files: map[string]string{
			"changed.go": "package big\nfunc Target() {}\n",
			"caller.go":  big.String(),
		},
	}
	diff := "diff --git a/changed.go b/changed.go\n--- a/changed.go\n+++ b/changed.go\n@@ -1,1 +1,2 @@\n package big\n+func Target() {}\n"
	result := collectResult(t, tree, []string{"changed.go"}, diff, Limits{MaxContextBytes: 1024})
	total := 0
	for _, block := range result.Blocks {
		total += len(block.Label) + len(block.Text)
	}
	if total > 1024 {
		t.Fatalf("rendered context %d bytes exceeds bounded limit: %+v", total, result.Limitations)
	}
	found := false
	for _, lim := range result.Limitations {
		if strings.Contains(lim, "byte") || strings.Contains(lim, "limit") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected byte-limit limitation, got %+v", result.Limitations)
	}
}

func TestCollectSnippetTruncationIsReportedInLimitationsAndCoverage(t *testing.T) {
	tree := &fakeTree{
		label: "index",
		files: map[string]string{
			"changed.go": "package x\nfunc Target() {}\n",
			"caller.go": `package x
func A() { Target() }
// gap 1
// gap 2
// gap 3
// gap 4
func B() { Target() }
// gap 5
// gap 6
// gap 7
// gap 8
func C() { Target() }
// gap 9
// gap 10
// gap 11
// gap 12
func D() { Target() }
`,
		},
	}
	diff := "diff --git a/changed.go b/changed.go\n--- a/changed.go\n+++ b/changed.go\n@@ -1,1 +1,2 @@\n package x\n+func Target() {}\n"

	// Anchor limit: more matching locations than MaxSnippetsPerFile.
	result := collectResult(t, tree, []string{"changed.go"}, diff, Limits{MaxSnippetsPerFile: 1, MaxSnippetLines: 4})
	joinedLimits := strings.Join(result.Limitations, "\n")
	if !strings.Contains(joinedLimits, "matched location") || !strings.Contains(joinedLimits, "snippet limit") {
		t.Fatalf("anchor truncation limitation missing: %+v", result.Limitations)
	}
	if _, coverage, ok := blockByPrefix(result, "repo:coverage"); !ok || !strings.Contains(coverage, "Snippet anchor limit truncated 1") {
		t.Fatalf("coverage missing anchor truncation: %q", coverage)
	}

	// Line cap: four non-overlapping anchors with maxLines = MaxSnippetLines*2.
	result = collectResult(t, tree, []string{"changed.go"}, diff, Limits{MaxSnippetsPerFile: 4, MaxSnippetLines: 2})
	joinedLimits = strings.Join(result.Limitations, "\n")
	if !strings.Contains(joinedLimits, "excerpt output at the") || !strings.Contains(joinedLimits, "line limit") {
		t.Fatalf("snippet line truncation limitation missing: %+v", result.Limitations)
	}
	if _, text, ok := blockByPrefix(result, "repo:caller:caller.go"); !ok || !strings.Contains(text, "more matches omitted") {
		t.Fatalf("caller block missing line-cap marker: %q", text)
	}
	if _, coverage, ok := blockByPrefix(result, "repo:coverage"); !ok || !strings.Contains(coverage, "Snippet line limit truncated 1") {
		t.Fatalf("coverage missing line truncation: %q", coverage)
	}
}

func TestCollectSnippetLineByteTruncationIsReported(t *testing.T) {
	tree := &fakeTree{
		label: "index",
		files: map[string]string{
			"changed.go": "package x\nfunc Target() {}\n",
			"caller.go":  "package x\nfunc Caller() { Target(); /* " + strings.Repeat("z", 400) + " */ }\n",
		},
	}
	diff := "diff --git a/changed.go b/changed.go\n--- a/changed.go\n+++ b/changed.go\n@@ -1,1 +1,2 @@\n package x\n+func Target() {}\n"
	result := collectResult(t, tree, []string{"changed.go"}, diff, Limits{})
	joined := strings.Join(result.Limitations, "\n")
	if !strings.Contains(joined, "excerpt line") || !strings.Contains(joined, "300-byte line limit") {
		t.Fatalf("snippet line byte truncation limitation missing: %+v", result.Limitations)
	}
	if _, coverage, ok := blockByPrefix(result, "repo:coverage"); !ok || !strings.Contains(coverage, "Snippet line byte limit truncated 1") {
		t.Fatalf("coverage missing snippet line byte truncation: %q", coverage)
	}
	if _, text, ok := blockByPrefix(result, "repo:caller:caller.go"); !ok || strings.Contains(text, strings.Repeat("z", 350)) {
		t.Fatalf("caller excerpt was not truncated at the line byte limit: %q", text)
	}
}

func TestCollectValidatesInputsAndHonorsCancellation(t *testing.T) {
	if _, err := Collect(context.Background(), Request{}); err == nil {
		t.Fatal("expected error for nil tree")
	}
	if _, err := Collect(context.Background(), Request{Tree: &fakeTree{}, Limits: Limits{MaxContextBytes: -1}}); err == nil {
		t.Fatal("expected error for negative limit")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Collect(ctx, Request{Tree: &fakeTree{}}); err == nil {
		t.Fatal("expected cancellation error")
	}
}

func TestSensitivePathFiltering(t *testing.T) {
	for _, safe := range []string{"src/app.go", "config/schema.json", ".env.example", "docs/readme.md"} {
		if reason := SensitivePath(safe); reason != "" {
			t.Errorf("SensitivePath(%q) = %q, want safe", safe, reason)
		}
	}
	for _, blocked := range []string{"../secret", ".git/config", ".Git/config", ".SSH/config", ".AWS/credentials", ".GNUPG/private-keys", ".env", ".ENV", "secrets/key.txt", "node_modules/x.js", "vendor/x.go", "auth.json", "cert.pem", "go.sum"} {
		if reason := SensitivePath(blocked); reason == "" {
			t.Errorf("SensitivePath(%q) allowed, want blocked", blocked)
		}
	}
	for _, blocked := range []string{".Git/config", ".SSH/config", ".AWS/credentials", ".GNUPG/private-keys", ".SECRET/key"} {
		if reason := SecretPathReason(blocked); reason == "" {
			t.Errorf("SecretPathReason(%q) allowed, want blocked", blocked)
		}
	}
	for _, allowed := range []string{"build/reports/lint.txt", "target/surefire-reports/test.txt", "coverage/report.sarif"} {
		if reason := SecretPathReason(allowed); reason != "" {
			t.Errorf("SecretPathReason(%q) = %q, want allowed output path", allowed, reason)
		}
	}
}

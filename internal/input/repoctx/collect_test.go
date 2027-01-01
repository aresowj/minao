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
	readPaths []string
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
	t.readPaths = append(t.readPaths, p)
	data, ok := t.files[p]
	if !ok {
		return nil, false, ErrNotFound
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, true, nil
	}
	return []byte(data), false, nil
}

func collectResult(t *testing.T, tree FileTree, files []string, limits Limits) Result {
	t.Helper()
	result, err := Collect(context.Background(), Request{
		Tree:         tree,
		ChangedFiles: files,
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

func TestCollectIncludesNearbyTestsAndRelatedConfigs(t *testing.T) {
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
`,
			"internal/app/other.go": `package app

func Other() string { return "other" }
`,
			"internal/app/caller.go": `package app

func UseWidget() string {
	return (&Widget{Name: "x"}).Render()
}
`,
			"internal/app/widget_test.go": `package app

import "testing"

func TestWidgetRender(t *testing.T) {
	if (&Widget{Name: "x"}).Render() != "x" {
		t.Fatal("unexpected render")
	}
}
`,
			"schemas/widget.schema.json": `{
  "properties": {
    "Widget": {"type": "string"}
  }
}
`,
			".env":        "SECRET_TOKEN=repoctx-secret-canary\n",
			"vendor/x.go": "package vendor\nfunc Widget() {}\n",
		},
	}
	result := collectResult(t, tree, []string{"internal/app/widget.go"}, Limits{})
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
	if _, text, ok := blockByPrefix(result, "repo:test:internal/app/widget_test.go"); !ok || !strings.Contains(text, "TestWidgetRender") {
		t.Fatalf("test block missing: %v\nresult = %+v", labels, result)
	}
	if _, text, ok := blockByPrefix(result, "repo:config:schemas/widget.schema.json"); !ok || !strings.Contains(text, "Widget") {
		t.Fatalf("config block missing: %v\nresult = %+v", labels, result)
	}
	if _, text, ok := blockByPrefix(result, "repo:coverage"); !ok || !strings.Contains(text, "staged Git index") || !strings.Contains(text, "Analyzed changed files: 1") {
		t.Fatalf("coverage block missing/incorrect: %q", text)
	}
	for _, forbidden := range []string{"repo:caller:", "repo:definition:", "repo:callee:"} {
		if strings.Contains(strings.Join(labels, "\n"), forbidden) {
			t.Fatalf("symbol-search context unexpectedly included %s: %v", forbidden, labels)
		}
	}
	if strings.Contains(strings.Join(labels, "\n"), "caller.go") || strings.Contains(strings.Join(labels, "\n"), "other.go") {
		t.Fatalf("unrelated source file appeared in labels: %v", labels)
	}
	if strings.Contains(strings.Join(labels, "\n"), "vendor/") {
		t.Fatalf("excluded vendor file appeared in labels: %v", labels)
	}
	for _, block := range result.Blocks {
		if strings.Contains(block.Label, ".env") || strings.Contains(block.Text, "SECRET_TOKEN") {
			t.Fatalf("secret path appeared in context: %+v", block)
		}
	}
	for _, readPath := range tree.readPaths {
		if readPath != "internal/app/widget_test.go" && readPath != "schemas/widget.schema.json" {
			t.Fatalf("collector read unexpected path %q: %v", readPath, tree.readPaths)
		}
	}
}

func TestCollectLimitsAndCoverageOmittedOrderIsDeterministic(t *testing.T) {
	tree := &fakeTree{
		label: "pinned commit abc",
		files: map[string]string{
			"widget.go":                   "package x\nfunc Widget() {}\n",
			"widget_test.go":              "package x\nfunc TestWidget() {}\n",
			"widget_tests.go":             "package x\nfunc TestWidgetExtra() {}\n",
			"config/widget.schema.json":   `{"title":"Widget"}`,
			"config/widget.config.yaml":   "widget: true\n",
			"config/widget-settings.json": `{"widget": true}`,
		},
	}
	result := collectResult(t, tree, []string{"widget.go"}, Limits{MaxRelatedFiles: 1})
	_, coverage, ok := blockByPrefix(result, "repo:coverage")
	if !ok {
		t.Fatalf("missing coverage: %+v", result)
	}
	testLine := strings.Index(coverage, "Omitted test files due to context limits:")
	configLine := strings.Index(coverage, "Omitted config files due to context limits:")
	if testLine < 0 || configLine < 0 {
		t.Fatalf("coverage missing omitted category lines: %q", coverage)
	}
	if testLine > configLine {
		t.Fatalf("omitted categories not in category order: %q", coverage)
	}
	joined := strings.Join(result.Limitations, "\n")
	if !strings.Contains(joined, "omitted") || !strings.Contains(joined, "limit") {
		t.Fatalf("expected omission limitation, got %+v", result.Limitations)
	}
}

func TestCollectNoChangedFilesReportsCoverageAndSecretPathsAreSkipped(t *testing.T) {
	tree := &fakeTree{label: "pinned commit", files: map[string]string{"a.go": "package a"}}
	result := collectResult(t, tree, []string{".env", "vendor/x.go"}, Limits{})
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
		big.WriteString("func TestBig" + string(rune('A'+i%26)) + "() { /* " + filler + " */ }\n")
	}
	tree := &fakeTree{
		label: "index",
		files: map[string]string{
			"changed.go":      "package big\nfunc Target() {}\n",
			"changed_test.go": big.String(),
		},
	}
	result := collectResult(t, tree, []string{"changed.go"}, Limits{MaxContextBytes: 1024})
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

func TestCollectSnippetLineByteTruncationIsReported(t *testing.T) {
	tree := &fakeTree{
		label: "index",
		files: map[string]string{
			"changed.go":      "package x\nfunc Target() {}\n",
			"changed_test.go": "package x\nfunc TestTarget() { /* " + strings.Repeat("z", 400) + " */ }\n",
		},
	}
	result := collectResult(t, tree, []string{"changed.go"}, Limits{})
	joined := strings.Join(result.Limitations, "\n")
	if !strings.Contains(joined, "excerpt line") || !strings.Contains(joined, "300-byte line limit") {
		t.Fatalf("snippet line byte truncation limitation missing: %+v", result.Limitations)
	}
	if _, coverage, ok := blockByPrefix(result, "repo:coverage"); !ok || !strings.Contains(coverage, "Snippet line byte limit truncated 1") {
		t.Fatalf("coverage missing snippet line byte truncation: %q", coverage)
	}
	if _, text, ok := blockByPrefix(result, "repo:test:changed_test.go"); !ok || strings.Contains(text, strings.Repeat("z", 350)) {
		t.Fatalf("test excerpt was not truncated at the line byte limit: %q", text)
	}
}

func TestCollectSkipsOversizedAndBinaryRelatedFiles(t *testing.T) {
	tree := &fakeTree{
		label: "index",
		files: map[string]string{
			"changed.go":          "package x\n",
			"changed_test.go":     strings.Repeat("x", 200),
			"config/changed.json": "{\x00}",
		},
	}
	result := collectResult(t, tree, []string{"changed.go"}, Limits{MaxFileBytes: 64})
	joined := strings.Join(result.Limitations, "\n")
	if !strings.Contains(joined, "larger than") || !strings.Contains(joined, "unreadable or binary") {
		t.Fatalf("expected size/binary limitations, got %+v", result.Limitations)
	}
	if _, _, ok := blockByPrefix(result, "repo:test:"); ok {
		t.Fatalf("oversized test file included: %+v", result.Blocks)
	}
	if _, _, ok := blockByPrefix(result, "repo:config:"); ok {
		t.Fatalf("binary config file included: %+v", result.Blocks)
	}
}

func TestCollectCapsCandidateReadsBeforeSelection(t *testing.T) {
	files := map[string]string{
		"widget.go":            "package x\n",
		"config/widget-a.json": "{\"widget\": 1}",
		"config/widget-b.json": "{\"widget\": 2}",
		"config/widget-c.json": "{\"widget\": 3}",
		"config/widget-d.json": "{\"widget\": 4}",
		"config/widget-e.json": "{\"widget\": 5}",
	}
	tree := &fakeTree{label: "index", files: files}
	result := collectResult(t, tree, []string{"widget.go"}, Limits{
		MaxCandidateFiles: 2,
		MaxFileBytes:      4,
		MaxRelatedFiles:   4,
	})
	if tree.readCalls != 2 || len(tree.readPaths) != 2 {
		t.Fatalf("candidate reads = %d (%v), want bounded to 2", tree.readCalls, tree.readPaths)
	}
	joined := strings.Join(result.Limitations, "\n")
	if !strings.Contains(joined, "candidate inspection stopped at the 2-file limit") {
		t.Fatalf("candidate stop limitation missing: %+v", result.Limitations)
	}
	if _, coverage, ok := blockByPrefix(result, "repo:coverage"); !ok || !strings.Contains(coverage, "candidate inspection stopped at the 2-file limit") {
		t.Fatalf("coverage missing candidate stop note: %q", coverage)
	}
}

func TestCollectFiltersCredentialPathsAndCandidates(t *testing.T) {
	tree := &fakeTree{
		label: "index",
		files: map[string]string{
			"config.go":                 "package x\n",
			"config/config.schema.yaml": "SAFE_CONFIG_CONTENT",
			"config/credentials.yaml":   "CREDENTIALS_YAML_CANARY",
			".kube/config":              "KUBE_CONFIG_CANARY",
			".docker/config.json":       "DOCKER_CONFIG_CANARY",
			".config/gcloud/application_default_credentials.json": "GCLOUD_CANARY",
			".config/gh/hosts.yml":                                "GH_HOSTS_CANARY",
			".vault/token":                                        "VAULT_TOKEN_CANARY",
		},
	}
	result := collectResult(t, tree, []string{"config.go"}, Limits{})
	labels := ""
	all := ""
	for _, block := range result.Blocks {
		labels += block.Label + "\n"
		all += block.Text + "\n"
	}
	if !strings.Contains(labels, "repo:config:config/config.schema.yaml") {
		t.Fatalf("safe related config missing: %s", labels)
	}
	for _, canary := range []string{"CREDENTIALS_YAML_CANARY", "KUBE_CONFIG_CANARY", "DOCKER_CONFIG_CANARY", "GCLOUD_CANARY", "GH_HOSTS_CANARY", "VAULT_TOKEN_CANARY"} {
		if strings.Contains(all, canary) {
			t.Fatalf("credential canary %q leaked into context: %s", canary, all)
		}
	}
	for _, readPath := range tree.readPaths {
		if readPath != "config/config.schema.yaml" {
			t.Fatalf("credential or unrelated candidate was read: %v", tree.readPaths)
		}
	}

	// A changed credential-named source file is itself skipped and cannot
	// drive related credential reads.
	credTree := &fakeTree{
		label: "index",
		files: map[string]string{
			"credentials.go":          "package x\n",
			"credentials.yaml":        "CREDENTIALS_CANDIDATE_CANARY",
			"config/credentials.yaml": "NESTED_CREDENTIALS_CANARY",
		},
	}
	result = collectResult(t, credTree, []string{"credentials.go"}, Limits{})
	if credTree.readCalls != 0 {
		t.Fatalf("credential changed file caused related reads: %v", credTree.readPaths)
	}
	if _, text, ok := blockByPrefix(result, "repo:coverage"); !ok || !strings.Contains(text, "Analyzed changed files: 0") {
		t.Fatalf("credential changed file coverage = %q", text)
	}
	if !strings.Contains(strings.Join(result.Limitations, "\n"), "skipped") {
		t.Fatalf("credential changed file skip not reported: %+v", result.Limitations)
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
	for _, blocked := range []string{"../secret", "src/foo.generated.go", "__snapshots__/x.json", ".git/config", ".Git/config", ".SSH/config", ".AWS/credentials", ".GNUPG/private-keys", ".env", ".ENV", "secrets/key.txt", "node_modules/x.js", "vendor/x.go", "auth.json", "cert.pem", "go.sum", ".kube/config", ".KUBE/config", ".docker/config.json", ".config/gcloud/application_default_credentials.json", ".config/gh/hosts.yml", ".vault/token", "config/credentials.yaml", "config/credentials.prod.yaml", "credentials.go", "kubeconfig", "token.json", "password.txt", "api_key.json"} {
		if reason := SensitivePath(blocked); reason == "" {
			t.Errorf("SensitivePath(%q) allowed, want blocked", blocked)
		}
	}
	for _, blocked := range []string{".Git/config", ".SSH/config", ".AWS/credentials", ".GNUPG/private-keys", ".SECRET/key", ".Kube/config", ".Docker/config.json", ".config/gcloud/application_default_credentials.json", ".vault/token", "credentials.yaml", "token.json"} {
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

func TestCollectRedactsSensitiveContentInRelatedFiles(t *testing.T) {
	const secret = "synthetic-repoctx-content-secret-321"
	tree := &fakeTree{
		label: "index",
		files: map[string]string{
			"changed.go":      "package x\n",
			"changed_test.go": "package x\nconst apiKey = \"API_KEY=" + secret + "\"\nfunc TestConfig() { API_KEY=" + secret + " }\n",
		},
	}
	result := collectResult(t, tree, []string{"changed.go"}, Limits{})
	_, text, ok := blockByPrefix(result, "repo:test:changed_test.go")
	if !ok {
		t.Fatalf("missing related test block: %+v", result)
	}
	if strings.Contains(text, secret) {
		t.Fatalf("related file content leaked secret: %q", text)
	}
	if !strings.Contains(text, "[REDACTED]") {
		t.Fatalf("related file content missing redaction marker: %q", text)
	}
	if !strings.Contains(strings.Join(result.Limitations, "\n"), "redacted sensitive content in repository context file") {
		t.Fatalf("missing redaction limitation: %+v", result.Limitations)
	}
}

type failingSecondReadTree struct {
	label string
	files map[string]string
	reads map[string]int
	mode  string // "notfound", "error", "toolarge", "binary"
}

func (t *failingSecondReadTree) Label() string { return t.label }

func (t *failingSecondReadTree) List(_ context.Context, limit int) ([]string, bool, error) {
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

func (t *failingSecondReadTree) Read(_ context.Context, p string, maxBytes int64) ([]byte, bool, error) {
	if t.reads == nil {
		t.reads = make(map[string]int)
	}
	t.reads[p]++
	data, ok := t.files[p]
	if !ok {
		return nil, false, ErrNotFound
	}
	if t.reads[p] >= 2 {
		switch t.mode {
		case "notfound":
			return nil, false, ErrNotFound
		case "error":
			return nil, false, context.DeadlineExceeded
		case "toolarge":
			return nil, true, nil
		case "binary":
			return []byte{0x00, 0xff}, false, nil
		}
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, true, nil
	}
	return []byte(data), false, nil
}

func TestCollectReportsUnavailableExcerptsOnSecondReadFailure(t *testing.T) {
	cases := []struct {
		mode string
		want string
	}{
		{mode: "notfound", want: "became unavailable before excerpt extraction"},
		{mode: "error", want: "could not re-read"},
		{mode: "toolarge", want: "exceeded"},
		{mode: "binary", want: "became binary or non-UTF-8 before excerpt extraction"},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			tree := &failingSecondReadTree{
				label: "local working tree",
				mode:  tc.mode,
				files: map[string]string{
					"widget.go":      "package x\nfunc Widget() {}\n",
					"widget_test.go": "package x\nfunc TestWidget() {}\n",
				},
			}
			result := collectResult(t, tree, []string{"widget.go"}, Limits{})
			if _, _, ok := blockByPrefix(result, "repo:test:"); ok {
				t.Fatalf("unexpected excerpt block for unavailable file: %+v", result.Blocks)
			}
			_, coverage, ok := blockByPrefix(result, "repo:coverage")
			if !ok {
				t.Fatalf("missing coverage block: %+v", result)
			}
			if !strings.Contains(coverage, "Included related files: test 0") ||
				!strings.Contains(coverage, "Unavailable test files during excerpt extraction: 1") {
				t.Fatalf("coverage did not reflect unavailable excerpt:\n%s", coverage)
			}
			limitations := strings.Join(result.Limitations, "\n")
			if !strings.Contains(limitations, tc.want) || !strings.Contains(limitations, "widget_test.go") {
				t.Fatalf("limitations = %q, want %q", limitations, tc.want)
			}
		})
	}
}

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func structuredMaterialContext(files map[string]string, excluded int) review.ReviewContext {
	keys := make([]string, 0, len(files))
	for key := range files {
		keys = append(keys, key)
	}
	// Deterministic order independent of map iteration.
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			if keys[j] < keys[i] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}
	ctx := review.ReviewContext{}
	for _, key := range keys {
		text := files[key]
		ctx.Text = append(ctx.Text, review.LabeledText{Label: key, Text: text})
		ctx.Units = append(ctx.Units, review.ReviewUnit{
			ID: key, Label: key, SourceLabel: key, Path: key, Kind: "text",
			Text: text, Index: 1, Count: 1,
		})
	}
	ctx.Coverage = &review.Coverage{Selected: len(keys), Excluded: excluded}
	return ctx
}

func passStructuredBackend(id string, maxInput int64, calls *int, contexts *[]review.ExecutionRequest) *fakeBackend {
	return &fakeBackend{
		id:   id,
		caps: review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: maxInput, MaxTimeoutSeconds: 1200},
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			if calls != nil {
				*calls++
			}
			if contexts != nil {
				*contexts = append(*contexts, request)
			}
			return review.ExecutionResult{
				Status:         review.StatusCompleted,
				ResponseFormat: review.ResponseFormatStructured,
				Verdict:        review.VerdictPass,
				Summary:        "Batch complete.",
			}, nil
		},
	}
}

func TestBatchedReviewSplitsDeterministicallyAndAggregates(t *testing.T) {
	files := map[string]string{
		"alpha/a.go": "package alpha\n\nfunc A() int { return 1 }\n" + strings.Repeat("a", 1500),
		"alpha/b.go": "package alpha\n\nimport \"example/alpha\"\n\nfunc B() int { return A() }\n" + strings.Repeat("b", 1500),
		"beta/c.go":  "package beta\n\nfunc C() string { return \"c\" }\n" + strings.Repeat("c", 1500),
		"beta/d.go":  "package beta\n\nfunc D() string { return C() }\n" + strings.Repeat("d", 1500),
	}
	material := structuredMaterialContext(files, 2)
	calls := 0
	var contexts []review.ExecutionRequest
	backend := &fakeBackend{
		id:   "opencode",
		caps: review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: 9000, MaxTimeoutSeconds: 1200},
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			calls++
			contexts = append(contexts, request)
			result := review.ExecutionResult{
				Status:         review.StatusCompleted,
				ResponseFormat: review.ResponseFormatStructured,
				Verdict:        review.VerdictPass,
				Summary:        "Batch summary.",
			}
			for _, block := range request.Context.Text {
				if block.Label == "alpha/a.go" {
					result.Findings = []review.Finding{{
						Severity: review.SeverityHigh, Location: review.Location{Path: "alpha/a.go", StartLine: 3},
						Description: "Finding from the batch containing alpha/a.go.",
					}}
				}
			}
			return result, nil
		},
	}
	publisher := &fakePublisher{}
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: okDiscovery(t),
		Source:    &fakeSource{context: material},
		Backends:  map[string]review.Backend{"deepseek": backend},
		Publisher: publisher,
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek",
		ExplicitModel:    "deepseek/deepseek-flash",
		AuthorizePublish: true,
		MaxAttempts:      1,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if calls < 2 {
		t.Fatalf("expected multiple batches, got %d calls", calls)
	}
	if outcome.Result.Status != review.StatusCompleted || outcome.Result.Verdict != review.VerdictChangesRequested {
		t.Fatalf("result = %+v", outcome.Result)
	}
	if len(outcome.Result.Findings) != 1 {
		t.Fatalf("deduped findings = %+v", outcome.Result.Findings)
	}
	if outcome.Result.Coverage == nil {
		t.Fatal("missing coverage")
	}
	cov := outcome.Result.Coverage
	if cov.Selected != 4 || cov.Reviewed != 4 || cov.Excluded != 2 || cov.Failed != 0 || cov.Truncated != 0 {
		t.Fatalf("coverage = %+v", cov)
	}
	if outcome.Result.Budget == nil || outcome.Result.Budget.Requests != calls || outcome.Result.Budget.Batches != calls || outcome.Result.Budget.MaxRequestBytes > 9000 {
		t.Fatalf("budget = %+v", outcome.Result.Budget)
	}
	if publisher.callCount() != 1 {
		t.Fatalf("publisher calls = %d, want 1", publisher.callCount())
	}
	// Batches must be deterministic and bounded, and all files appear once.
	seenLabels := map[string]int{}
	for _, req := range contexts {
		if estimateInputBytes(req.Instructions, req.Context) > 9000 {
			t.Fatalf("batch input %d exceeds cap: %+v", estimateInputBytes(req.Instructions, req.Context), req.Context.Text)
		}
		for _, block := range req.Context.Text {
			if strings.HasPrefix(block.Label, "review:") || strings.HasPrefix(block.Label, "git:") {
				continue
			}
			seenLabels[block.Label]++
		}
	}
	for path := range files {
		if seenLabels[path] != 1 {
			t.Fatalf("file %q reviewed %d times in labels %v", path, seenLabels[path], seenLabels)
		}
	}
	// Files are emitted in predictable first-seen order.
	order := []string{}
	for _, req := range contexts {
		for _, block := range req.Context.Text {
			if _, ok := files[block.Label]; ok {
				order = append(order, block.Label)
			}
		}
	}
	wantOrder := []string{"alpha/a.go", "alpha/b.go", "beta/c.go", "beta/d.go"}
	if strings.Join(order, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("batch file order = %v, want %v", order, wantOrder)
	}
	// Deterministic repeat with same material.
	firstContexts := append([]review.ExecutionRequest(nil), contexts...)
	second := &fakeBackend{id: "opencode", caps: backend.caps, execute: backend.execute}
	engine2 := mustEngine(t, Options{Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t), Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": second}})
	if _, err := engine2.Run(context.Background(), sampleRequest(), RunOptions{ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1}, nil); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	secondContexts := second.captured()
	if len(secondContexts) != len(firstContexts) {
		t.Fatalf("non-deterministic batch count: %d vs %d", len(secondContexts), len(firstContexts))
	}
	for i := range firstContexts {
		if len(secondContexts[i].Context.Text) != len(firstContexts[i].Context.Text) {
			t.Fatalf("batch %d differs: %+v vs %+v", i, firstContexts[i].Context.Text, secondContexts[i].Context.Text)
		}
		for j := range firstContexts[i].Context.Text {
			if firstContexts[i].Context.Text[j].Label != secondContexts[i].Context.Text[j].Label {
				t.Fatalf("batch %d block %d non-deterministic: %q vs %q", i, j, firstContexts[i].Context.Text[j].Label, secondContexts[i].Context.Text[j].Label)
			}
		}
	}
}

func TestBatchFailureBlocksApprovalAndPublishesOnce(t *testing.T) {
	files := map[string]string{
		"one.go":   strings.Repeat("one\n", 500),
		"two.go":   strings.Repeat("two\n", 500),
		"three.go": strings.Repeat("three\n", 500),
	}
	material := structuredMaterialContext(files, 0)
	calls := 0
	backend := &fakeBackend{
		id:   "opencode",
		caps: review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: 8000, MaxTimeoutSeconds: 1200},
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			calls++
			if calls > 1 {
				return review.ExecutionResult{}, fmt.Errorf("backend failure on batch")
			}
			return review.ExecutionResult{Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured, Verdict: review.VerdictPass, Summary: "ok"}, nil
		},
	}
	publisher := &fakePublisher{}
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend}, Publisher: publisher,
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", AuthorizePublish: true, MaxAttempts: 1,
	}, nil)
	if err == nil {
		t.Fatal("expected batch failure error")
	}
	if calls < 2 {
		t.Fatalf("expected second batch failure, calls=%d", calls)
	}
	if outcome.Result.Status != review.StatusFailed || outcome.Result.Approved() || outcome.Result.Verdict != "" {
		t.Fatalf("result = %+v", outcome.Result)
	}
	if outcome.Result.Coverage == nil || outcome.Result.Coverage.Failed == 0 || outcome.Result.Coverage.Reviewed >= outcome.Result.Coverage.Selected {
		t.Fatalf("coverage = %+v", outcome.Result.Coverage)
	}
	if publisher.callCount() != 1 {
		t.Fatalf("publisher calls = %d, want 1", publisher.callCount())
	}
	if publisher.results[0].Status != review.StatusFailed {
		t.Fatalf("published result = %+v", publisher.results[0])
	}
}

func TestBatchTruncationAndDeliberateExclusionsDiffer(t *testing.T) {
	t.Run("request budget truncation blocks approval", func(t *testing.T) {
		files := map[string]string{
			"a.go": strings.Repeat("a", 2000),
			"b.go": strings.Repeat("b", 2000),
			"c.go": strings.Repeat("c", 2000),
		}
		material := structuredMaterialContext(files, 0)
		backend := passStructuredBackend("opencode", 8000, nil, nil)
		engine := mustEngine(t, Options{Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t), Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend}})
		outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
			ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1, MaxRequests: 1,
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if outcome.Result.Verdict != review.VerdictComment || outcome.Result.Approved() {
			t.Fatalf("truncated result must not approve: %+v", outcome.Result)
		}
		cov := outcome.Result.Coverage
		if cov == nil || cov.Truncated == 0 || cov.Reviewed >= cov.Selected {
			t.Fatalf("coverage = %+v", cov)
		}
		if len(outcome.Result.Limitations) == 0 {
			t.Fatal("missing coverage limitation")
		}
	})
	t.Run("deliberate exclusions are not gaps", func(t *testing.T) {
		files := map[string]string{"a.go": "package a\n", "b.go": "package b\n"}
		material := structuredMaterialContext(files, 3)
		backend := passStructuredBackend("opencode", 1<<20, nil, nil)
		engine := mustEngine(t, Options{Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t), Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend}})
		outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
			ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if outcome.Result.Status != review.StatusCompleted || outcome.Result.Verdict != review.VerdictPass || !outcome.Result.Approved() {
			t.Fatalf("excluded-only scope should still allow approval: %+v", outcome.Result)
		}
		if outcome.Result.Coverage.Excluded != 3 || outcome.Result.Coverage.Truncated != 0 || outcome.Result.Coverage.Failed != 0 {
			t.Fatalf("coverage = %+v", outcome.Result.Coverage)
		}
	})
}

func TestHunkContinuitySplitsOversizedFile(t *testing.T) {
	var units []review.ReviewUnit
	var texts []string
	for i := 1; i <= 4; i++ {
		text := fmt.Sprintf("diff --git a/big.go b/big.go\n--- a/big.go\n+++ b/big.go\n@@ -%d,1 +%d,1 @@\n-old%d\n+new%d %s\n", i, i, i, i, strings.Repeat("x", 300))
		texts = append(texts, text)
		units = append(units, review.ReviewUnit{
			ID: fmt.Sprintf("big.go#%d", i), Label: fmt.Sprintf("git:diff:big.go#%d", i), SourceLabel: "git:diff",
			Path: "big.go", Kind: "hunk", Text: text, Index: i, Count: 4,
		})
	}
	material := review.ReviewContext{
		Units:    units,
		Coverage: &review.Coverage{Selected: 1},
	}
	var contexts []review.ExecutionRequest
	backend := passStructuredBackend("opencode", 7500, nil, &contexts)
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t), Source: &fakeSource{context: material},
		Backends: map[string]review.Backend{"deepseek": backend},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(contexts) < 2 {
		t.Fatalf("expected oversized file to split across batches, calls=%d", len(contexts))
	}
	seen := map[string]int{}
	for _, req := range contexts {
		if estimateInputBytes(req.Instructions, req.Context) > 7500 {
			t.Fatalf("hunk batch exceeds budget: %d", estimateInputBytes(req.Instructions, req.Context))
		}
		for _, block := range req.Context.Text {
			if strings.Contains(block.Label, "big.go#") {
				seen[block.Label]++
				if !strings.Contains(block.Text, "diff --git a/big.go b/big.go") {
					t.Fatalf("hunk continuation lost file header: %q", block.Text)
				}
			}
		}
	}
	for i := 1; i <= 4; i++ {
		key := fmt.Sprintf("git:diff:big.go#%d", i)
		if seen[key] != 1 {
			t.Fatalf("hunk %s reviewed %d times: %v", key, seen[key], seen)
		}
	}
	if outcome.Result.Coverage.Reviewed != 1 || outcome.Result.Coverage.Truncated != 0 || outcome.Result.Coverage.Selected != 1 {
		t.Fatalf("coverage = %+v", outcome.Result.Coverage)
	}
}

func TestStructuredPreviewExposesCoverageBatchesAndBudget(t *testing.T) {
	files := map[string]string{
		"a.go": strings.Repeat("secret-content-a ", 150),
		"b.go": strings.Repeat("secret-content-b ", 150),
		"c.go": strings.Repeat("secret-content-c ", 150),
	}
	material := structuredMaterialContext(files, 1)
	backend := &fakeBackend{
		id:   "opencode",
		caps: review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: 8000, MaxTimeoutSeconds: 1200},
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			t.Fatal("dry-run must not call backend")
			return review.ExecutionResult{}, nil
		},
	}
	engine := mustEngine(t, Options{Registry: mustDefaultRegistry(t), Discovery: noAuthDiscovery(t), Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend}})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", DryRun: true,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if outcome.Preview == nil {
		t.Fatal("missing preview")
	}
	preview := outcome.Preview
	if preview.Coverage == nil || preview.Coverage.Selected != 3 || preview.Coverage.Excluded != 1 || len(preview.Batches) < 2 {
		t.Fatalf("preview coverage/batches = %+v %+v", preview.Coverage, preview.Batches)
	}
	if preview.Budget == nil || preview.Budget.MaxRequestBytes <= 0 || preview.Budget.MaxRequests == 0 || preview.Budget.MaxTotalInputBytes == 0 {
		t.Fatalf("preview budget = %+v", preview.Budget)
	}
	encoded, err := json.Marshal(preview)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "secret-content") {
		t.Fatalf("preview leaked material: %s", encoded)
	}
}

func TestBatchCancellationStopsBeforeNextBatch(t *testing.T) {
	files := map[string]string{
		"a.go": strings.Repeat("a", 2000),
		"b.go": strings.Repeat("b", 2000),
		"c.go": strings.Repeat("c", 2000),
	}
	material := structuredMaterialContext(files, 0)
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	backend := &fakeBackend{
		id:   "opencode",
		caps: review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: 8000, MaxTimeoutSeconds: 1200},
		execute: func(_ context.Context, _ review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			calls++
			cancel()
			return review.ExecutionResult{Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured, Verdict: review.VerdictPass, Summary: "ok"}, nil
		},
	}
	publisher := &fakePublisher{}
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t), Source: &fakeSource{context: material},
		Backends: map[string]review.Backend{"deepseek": backend}, Publisher: publisher,
	})
	outcome, err := engine.Run(ctx, sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1, AuthorizePublish: true,
	}, nil)
	if err == nil || review.ErrorClassOf(err) != review.ClassCanceled {
		t.Fatalf("err = %v class %s", err, review.ErrorClassOf(err))
	}
	if calls != 1 {
		t.Fatalf("calls after cancellation = %d, want 1", calls)
	}
	if outcome.Result.Status != review.StatusFailed || outcome.Result.Coverage == nil || outcome.Result.Coverage.Failed == 0 {
		t.Fatalf("outcome = %+v", outcome.Result)
	}
	if publisher.callCount() != 0 {
		t.Fatalf("publisher calls on cancellation = %d", publisher.callCount())
	}
}

func TestBatchPlannerStressCoversManyFilesWithinBudgets(t *testing.T) {
	files := make(map[string]string, 150)
	for i := 0; i < 150; i++ {
		key := fmt.Sprintf("pkg%02d/file%03d.go", i%20, i)
		files[key] = fmt.Sprintf("package p%02d\n// file %d %s\n", i%20, i, strings.Repeat("z", 120))
	}
	material := structuredMaterialContext(files, 0)
	calls := 0
	backend := &fakeBackend{
		id:   "opencode",
		caps: review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: 9000, MaxTimeoutSeconds: 1200},
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			calls++
			return review.ExecutionResult{Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured, Verdict: review.VerdictPass, Summary: "ok"}, nil
		},
	}
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if calls < 2 || calls > DefaultMaxRequests {
		t.Fatalf("calls = %d, want batched within %d", calls, DefaultMaxRequests)
	}
	if outcome.Result.Status != review.StatusCompleted || outcome.Result.Coverage == nil {
		t.Fatalf("result = %+v", outcome.Result)
	}
	cov := outcome.Result.Coverage
	if cov.Selected != 150 || cov.Reviewed != 150 || cov.Failed != 0 || cov.Truncated != 0 {
		t.Fatalf("coverage = %+v", cov)
	}
	if outcome.Result.Budget == nil || outcome.Result.Budget.Batches != calls || outcome.Result.Budget.Requests != calls {
		t.Fatalf("budget = %+v calls=%d", outcome.Result.Budget, calls)
	}
}

func TestPredictableBatchesKeepInputOrderWithoutDependencyClustering(t *testing.T) {
	files := map[string]string{
		"cmd/main.go": "package main\nimport \"example.com/mod/lib\"\n" + strings.Repeat("m", 900),
		"lib/lib.go":  "package lib\nfunc X() {}\n" + strings.Repeat("l", 900),
		"docs/doc.md": "# Docs\n" + strings.Repeat("d", 900),
	}
	material := structuredMaterialContext(files, 0)
	var contexts []review.ExecutionRequest
	backend := passStructuredBackend("opencode", 8000, nil, &contexts)
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend},
	})
	if _, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
	}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(contexts) < 2 {
		t.Fatalf("expected multiple batches, got %d", len(contexts))
	}
	order := []string{}
	for _, req := range contexts {
		for _, block := range req.Context.Text {
			if _, ok := files[block.Label]; ok {
				order = append(order, block.Label)
			}
		}
	}
	want := []string{"cmd/main.go", "docs/doc.md", "lib/lib.go"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("batch file order = %v, want %v", order, want)
	}
}

func TestBatchedUsageAndCostAreAggregatedWhenReported(t *testing.T) {
	files := map[string]string{
		"a.go": strings.Repeat("a", 900),
		"b.go": strings.Repeat("b", 900),
		"c.go": strings.Repeat("c", 900),
	}
	material := structuredMaterialContext(files, 0)
	backend := &fakeBackend{
		id:   "opencode",
		caps: review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: 8000, MaxTimeoutSeconds: 1200},
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{
				Status:         review.StatusCompleted,
				ResponseFormat: review.ResponseFormatStructured,
				Verdict:        review.VerdictPass,
				Summary:        "ok",
				Usage:          &review.Usage{InputTokens: 100, OutputTokens: 20, CachedInputTokens: 10, CostUSD: 0.0125},
			}, nil
		},
	}
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	batches := len(backend.captured())
	if batches < 2 {
		t.Fatalf("expected multiple batches, got %d", batches)
	}
	if outcome.Result.Usage == nil || outcome.Result.Usage.InputTokens != int64(100*batches) ||
		outcome.Result.Usage.OutputTokens != int64(20*batches) ||
		outcome.Result.Usage.CachedInputTokens != int64(10*batches) {
		t.Fatalf("usage = %+v batches=%d", outcome.Result.Usage, batches)
	}
	if outcome.Result.Usage.CostUSD < 0.0124*float64(batches) || outcome.Result.Usage.CostUSD > 0.0126*float64(batches) {
		t.Fatalf("cost = %v", outcome.Result.Usage.CostUSD)
	}
	for _, attempt := range outcome.Result.Attempts {
		if attempt.Usage == nil || attempt.Usage.InputTokens != 100 {
			t.Fatalf("attempt usage = %+v", attempt)
		}
	}
}

func TestSingleBatchUnitOnlyEvidenceIsSentToBackend(t *testing.T) {
	patch := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+UNIQUE_UNIT_ONLY_HUNK\n"
	material := review.ReviewContext{
		Text: []review.LabeledText{
			{Label: "git:changed-files", Text: "a.go"},
			{Label: "git:stat", Text: " a.go | 2 +-"},
		},
		Units: []review.ReviewUnit{{
			ID: "a.go#1", Label: "git:diff:a.go#1", SourceLabel: "git:diff", Path: "a.go",
			Kind: "file", Text: patch, Index: 1, Count: 1,
		}},
		Coverage: &review.Coverage{Selected: 1},
	}
	backend := passStructuredBackend("opencode", 1<<20, nil, nil)
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	requests := backend.captured()
	if len(requests) != 1 {
		t.Fatalf("calls = %d, want single batch", len(requests))
	}
	joined := ""
	for _, block := range requests[0].Context.Text {
		joined += block.Text + "\n"
	}
	if !strings.Contains(joined, "UNIQUE_UNIT_ONLY_HUNK") {
		t.Fatalf("backend received no unit patch evidence: %+v", requests[0].Context.Text)
	}
	if outcome.Result.Coverage == nil || outcome.Result.Coverage.Reviewed != 1 || !outcome.Result.Approved() {
		t.Fatalf("result = %+v", outcome.Result)
	}
}

func TestOmittedSplitChunkMarksOriginalFileTruncated(t *testing.T) {
	var units []review.ReviewUnit
	for i := 1; i <= 18; i++ {
		text := fmt.Sprintf("diff --git a/big.go b/big.go\n--- a/big.go\n+++ b/big.go\n@@ -%d,1 +%d,1 @@\n-old%d\n+new%d %s\n", i, i, i, i, strings.Repeat("x", 180))
		units = append(units, review.ReviewUnit{
			ID: fmt.Sprintf("big.go#%d", i), Label: fmt.Sprintf("git:diff:big.go#%d", i), SourceLabel: "git:diff",
			Path: "big.go", Kind: "hunk", Text: text, Index: i, Count: 18,
		})
	}
	material := review.ReviewContext{Units: units, Coverage: &review.Coverage{Selected: 1}}
	backend := passStructuredBackend("opencode", 8000, nil, nil)
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1, MaxRequests: 1,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if outcome.Result.Status != review.StatusCompleted || outcome.Result.Verdict != review.VerdictComment || outcome.Result.Approved() {
		t.Fatalf("omitted chunk must not approve: %+v", outcome.Result)
	}
	if outcome.Result.Coverage == nil || outcome.Result.Coverage.Selected != 1 ||
		outcome.Result.Coverage.Truncated != 1 || outcome.Result.Coverage.Reviewed != 0 {
		t.Fatalf("coverage = %+v", outcome.Result.Coverage)
	}
	if len(outcome.Result.Limitations) == 0 {
		t.Fatal("missing coverage limitation")
	}
}

func TestActionModeReceivesUnitOnlyEvidenceAndCompleteCoverage(t *testing.T) {
	patch := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+ACTION_UNIT_HUNK\n"
	material := review.ReviewContext{
		Text: []review.LabeledText{{Label: "git:changed-files", Text: "a.go"}},
		Units: []review.ReviewUnit{{
			ID: "a.go#1", Label: "git:diff:a.go#1", SourceLabel: "git:diff", Path: "a.go",
			Kind: "file", Text: patch, Index: 1, Count: 1,
		}},
		Coverage: &review.Coverage{Selected: 1},
	}
	var preparedContext review.ReviewContext
	bridge := &ActionBridge{
		Prepare: func(_ context.Context, request review.ExecutionRequest) (PreparedAction, error) {
			preparedContext = request.Context
			return &fakePrep{}, nil
		},
		Resume: func(context.Context, review.ExecutionRequest, PreparedAction, ActionCompletion) (review.ExecutionResult, error) {
			return review.ExecutionResult{
				Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured,
				Verdict: review.VerdictPass, Summary: "Action complete.",
			}, nil
		},
	}
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Action: bridge,
		Backends: map[string]review.Backend{"deepseek": &fakeBackend{id: "opencode"}},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
		ActionCompletion: &ActionCompletion{ExitCode: 0},
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	joined := ""
	for _, block := range preparedContext.Text {
		joined += block.Text + "\n"
	}
	if !strings.Contains(joined, "ACTION_UNIT_HUNK") {
		t.Fatalf("action prepare received no unit evidence: %+v", preparedContext.Text)
	}
	if outcome.Result.Status != review.StatusCompleted || outcome.Result.Verdict != review.VerdictPass || !outcome.Result.Approved() {
		t.Fatalf("result = %+v", outcome.Result)
	}
	if outcome.Result.Coverage == nil || outcome.Result.Coverage.Reviewed != 1 || outcome.Result.Coverage.Truncated != 0 {
		t.Fatalf("coverage = %+v", outcome.Result.Coverage)
	}
}

func TestMaxRequestsOnePreventsSingleBatchFailover(t *testing.T) {
	first := &fakeBackend{
		id: "opencode",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{}, quotaFailure()
		},
	}
	second := &fakeBackend{id: "opencode"}
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: commandcodeDeepseekDiscovery(t),
		Source:   &fakeSource{context: sampleContext()},
		Backends: map[string]review.Backend{"commandcode": first, "deepseek": second},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "commandcode",
		ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
		MaxAttempts:      4,
		MaxRequests:      1,
	}, nil)
	if err == nil {
		t.Fatal("expected request-budget failure")
	}
	if first.callCount() != 1 || second.callCount() != 0 {
		t.Fatalf("calls first=%d second=%d, want 1/0", first.callCount(), second.callCount())
	}
	if outcome.Result.Status != review.StatusFailed || outcome.Result.Approved() {
		t.Fatalf("result = %+v", outcome.Result)
	}
}

func TestPlannerPreservesPreexistingCoverageFailuresAndTruncations(t *testing.T) {
	t.Run("failed directory-style entry", func(t *testing.T) {
		material := review.ReviewContext{
			Text:     []review.LabeledText{{Label: "ok.go", Text: "package ok\n"}},
			Units:    []review.ReviewUnit{{ID: "ok.go", Label: "ok.go", SourceLabel: "ok.go", Path: "ok.go", Text: "package ok\n"}},
			Coverage: &review.Coverage{Selected: 2, Failed: 1},
		}
		backend := passStructuredBackend("opencode", 1<<20, nil, nil)
		engine := mustEngine(t, Options{
			Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
			Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend},
		})
		outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
			ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		cov := outcome.Result.Coverage
		if cov == nil || cov.Selected != 2 || cov.Failed != 1 || cov.Reviewed != 1 || cov.Complete() {
			t.Fatalf("coverage = %+v", cov)
		}
		if outcome.Result.Verdict != review.VerdictComment || outcome.Result.Approved() {
			t.Fatalf("result = %+v", outcome.Result)
		}
	})
	t.Run("name-status style truncation with complete parsed units", func(t *testing.T) {
		material := review.ReviewContext{
			Text:     []review.LabeledText{{Label: "ok.go", Text: "package ok\n"}},
			Units:    []review.ReviewUnit{{ID: "ok.go", Label: "ok.go", SourceLabel: "ok.go", Path: "ok.go", Text: "package ok\n"}},
			Coverage: &review.Coverage{Selected: 1, Truncated: 1},
		}
		backend := passStructuredBackend("opencode", 1<<20, nil, nil)
		engine := mustEngine(t, Options{
			Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
			Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend},
		})
		outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
			ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		cov := outcome.Result.Coverage
		if cov == nil || cov.Selected != 1 || cov.Truncated != 1 || cov.Complete() {
			t.Fatalf("coverage = %+v", cov)
		}
		if outcome.Result.Verdict != review.VerdictComment || outcome.Result.Approved() {
			t.Fatalf("result = %+v", outcome.Result)
		}
	})
}

func TestAttachmentCoverageAndFailedAttachmentOnlyBatch(t *testing.T) {
	unitText := "package a\n" + strings.Repeat("a", 800)
	attachment := review.Attachment{
		Name: "shot.png", MediaType: "image/png", Path: "/tmp/shot.png", SizeBytes: 1800, SHA256: "abc",
	}
	material := review.ReviewContext{
		Text:        []review.LabeledText{{Label: "a.go", Text: unitText}},
		Attachments: []review.Attachment{attachment},
		Units:       []review.ReviewUnit{{ID: "a.go", Label: "a.go", SourceLabel: "a.go", Path: "a.go", Text: unitText}},
		Coverage:    &review.Coverage{Selected: 2},
	}
	calls := 0
	backend := &fakeBackend{
		id:   "opencode",
		caps: review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: 9000, MaxTimeoutSeconds: 1200, SupportedMediaTypes: []string{"image/png"}},
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			calls++
			if calls == 2 {
				return review.ExecutionResult{}, fmt.Errorf("attachment batch failed")
			}
			return review.ExecutionResult{Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured, Verdict: review.VerdictPass, Summary: "ok"}, nil
		},
	}
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
	}, nil)
	if err == nil {
		t.Fatal("expected attachment batch failure")
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2 (unit batch + attachment-only batch)", calls)
	}
	requests := backend.captured()
	if len(requests) != 2 || len(requests[1].Context.Attachments) != 1 || len(requests[1].Context.Text) == 0 {
		t.Fatalf("attachment batch requests = %+v", requests)
	}
	cov := outcome.Result.Coverage
	if cov == nil || cov.Selected != 2 || cov.Failed != 1 || cov.Reviewed != 1 || cov.Truncated != 0 {
		t.Fatalf("coverage = %+v", cov)
	}
	if outcome.Result.Status != review.StatusFailed || outcome.Result.Approved() {
		t.Fatalf("result = %+v", outcome.Result)
	}
	t.Run("placed attachment counts reviewed", func(t *testing.T) {
		smallAttach := attachment
		smallAttach.SizeBytes = 10
		material2 := review.ReviewContext{
			Text:        []review.LabeledText{{Label: "a.go", Text: "package a\n"}},
			Attachments: []review.Attachment{smallAttach},
			Units:       []review.ReviewUnit{{ID: "a.go", Label: "a.go", SourceLabel: "a.go", Path: "a.go", Text: "package a\n"}},
			Coverage:    &review.Coverage{Selected: 2},
		}
		backend2 := &fakeBackend{
			id:   "opencode",
			caps: review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: 1 << 20, MaxTimeoutSeconds: 1200, SupportedMediaTypes: []string{"image/png"}},
			execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				return review.ExecutionResult{Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured, Verdict: review.VerdictPass, Summary: "ok"}, nil
			},
		}
		engine2 := mustEngine(t, Options{
			Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
			Source: &fakeSource{context: material2}, Backends: map[string]review.Backend{"deepseek": backend2},
		})
		outcome2, err := engine2.Run(context.Background(), sampleRequest(), RunOptions{
			ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if outcome2.Result.Coverage == nil || outcome2.Result.Coverage.Selected != 2 || outcome2.Result.Coverage.Reviewed != 2 || !outcome2.Result.Approved() {
			t.Fatalf("result = %+v coverage=%+v", outcome2.Result, outcome2.Result.Coverage)
		}
	})
}

func TestBatchedPreviousFindingsUseCentralizedPolicyAndCanonicalMarkdown(t *testing.T) {
	files := map[string]string{
		"a.go": strings.Repeat("a", 1400),
		"b.go": strings.Repeat("b", 1400),
	}
	material := structuredMaterialContext(files, 0)
	material.Text = append([]review.LabeledText{{
		Label: "pr:previous-review",
		Text:  "- **[high]** `a.go:3` — prior issue",
	}}, material.Text...)
	backend := &fakeBackend{
		id:   "opencode",
		caps: review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: 9000, MaxTimeoutSeconds: 1200},
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{
				Status:         review.StatusCompleted,
				ResponseFormat: review.ResponseFormatStructured,
				Verdict:        review.VerdictPass,
				Summary:        "Batch summary.",
				PreviousFindings: []review.PreviousFinding{{
					Severity:    review.SeverityHigh,
					Location:    review.Location{Path: "a.go", StartLine: 3},
					Description: "prior issue",
					Status:      review.PreviousFindingNotAddressed,
					Evidence:    "still present",
				}},
			}, nil
		},
	}
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if backend.callCount() < 2 {
		t.Fatalf("expected multiple batches, got %d", backend.callCount())
	}
	if outcome.Result.Status != review.StatusCompleted || outcome.Result.Verdict != review.VerdictChangesRequested {
		t.Fatalf("result = %+v", outcome.Result)
	}
	if len(outcome.Result.PreviousFindings) != 1 || outcome.Result.PreviousFindings[0].Status != review.PreviousFindingNotAddressed {
		t.Fatalf("previous findings = %+v", outcome.Result.PreviousFindings)
	}
	joinedLimitations := strings.Join(outcome.Result.Limitations, "\n")
	if !strings.Contains(joinedLimitations, "previous findings remain unresolved") ||
		!strings.Contains(joinedLimitations, "severity gate escalated verdict") {
		t.Fatalf("limitations = %+v", outcome.Result.Limitations)
	}
	if !strings.Contains(outcome.Result.Markdown, "## Previous Findings") ||
		!strings.Contains(outcome.Result.Markdown, "Review verdict: REQUEST_CHANGES") ||
		strings.Contains(outcome.Result.Markdown, "### Batch") {
		t.Fatalf("markdown = %s", outcome.Result.Markdown)
	}
}

func TestBatchStructuredResponseInvalidLocationFailsClosed(t *testing.T) {
	files := map[string]string{
		"a.go": strings.Repeat("a", 1200),
		"b.go": strings.Repeat("b", 1200),
	}
	material := structuredMaterialContext(files, 0)
	backend := &fakeBackend{
		id:   "opencode",
		caps: review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: 1 << 20, MaxTimeoutSeconds: 1200},
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{
				Status:         review.StatusCompleted,
				ResponseFormat: review.ResponseFormatStructured,
				Verdict:        review.VerdictPass,
				Summary:        "ok",
				Findings: []review.Finding{{
					Severity: review.SeverityLow, Location: review.Location{Path: "missing.go", StartLine: 1},
					Description: "invented location",
				}},
			}, nil
		},
	}
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
	}, nil)
	if err == nil {
		t.Fatal("expected invalid batch location to fail review")
	}
	if outcome.Result.Status != review.StatusFailed || outcome.Result.Verdict != "" || outcome.Result.Approved() {
		t.Fatalf("result = %+v", outcome.Result)
	}
}

func TestSharedContextTruncationReportsCoverageGapInPreviewAndResult(t *testing.T) {
	secret := strings.Repeat("secret-shared-", 1000)
	material := structuredMaterialContext(map[string]string{"a.go": "package a\n"}, 0)
	material.Text = append(material.Text, review.LabeledText{Label: "shared:notes", Text: secret})
	backend := passStructuredBackend("opencode", 9000, nil, nil)
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend},
	})
	previewOutcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", DryRun: true, MaxAttempts: 1,
	}, nil)
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if previewOutcome.Preview == nil || previewOutcome.Preview.Coverage == nil {
		t.Fatalf("preview = %+v", previewOutcome.Preview)
	}
	if previewOutcome.Preview.Coverage.Truncated == 0 || previewOutcome.Preview.Coverage.Complete() {
		t.Fatalf("preview coverage = %+v", previewOutcome.Preview.Coverage)
	}
	if !strings.Contains(strings.Join(previewOutcome.Preview.Limitations, "\n"), "shared review context block") {
		t.Fatalf("preview limitations = %+v", previewOutcome.Preview.Limitations)
	}
	encoded, _ := json.Marshal(previewOutcome.Preview)
	if strings.Contains(string(encoded), "secret-shared-secret-shared") {
		t.Fatalf("preview leaked truncated shared context")
	}

	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", MaxAttempts: 1,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if outcome.Result.Status != review.StatusCompleted || outcome.Result.Verdict != review.VerdictComment || outcome.Result.Approved() {
		t.Fatalf("result = %+v", outcome.Result)
	}
	if outcome.Result.Coverage == nil || outcome.Result.Coverage.Truncated != 1 || outcome.Result.Coverage.Complete() {
		t.Fatalf("coverage = %+v", outcome.Result.Coverage)
	}
	limitations := strings.Join(outcome.Result.Limitations, "\n")
	if !strings.Contains(limitations, "shared review context block") || !strings.Contains(limitations, "approval withheld") {
		t.Fatalf("limitations = %+v", outcome.Result.Limitations)
	}
}

func TestOversizedPreviousReviewContextRejectedInPreviewAndRun(t *testing.T) {
	material := structuredMaterialContext(map[string]string{"a.go": "package a\n"}, 0)
	material.Text = append(material.Text, review.LabeledText{
		Label: "pr:previous-review",
		Text:  strings.Repeat("previous finding ", 2500),
	})
	backend := passStructuredBackend("opencode", 9000, nil, nil)
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend},
	})
	for _, dryRun := range []bool{true, false} {
		outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
			ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash", DryRun: dryRun, MaxAttempts: 1,
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "previous review context") {
			t.Fatalf("dryRun=%v err=%v outcome=%+v", dryRun, err, outcome)
		}
		if outcome.Preview != nil {
			t.Fatalf("dryRun=%v returned preview for rejected previous context", dryRun)
		}
	}
	if backend.callCount() != 0 {
		t.Fatalf("backend called %d times", backend.callCount())
	}
}

func TestSingleBatchFailoverCountsFailedAttemptAgainstTotalInputBudget(t *testing.T) {
	material := structuredMaterialContext(map[string]string{"a.go": "package a\n"}, 0)
	caps := review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: 9000, MaxTimeoutSeconds: 1200}
	first := &fakeBackend{
		id:   "opencode",
		caps: caps,
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{}, quotaFailure()
		},
	}
	second := passStructuredBackend("opencode", 9000, nil, nil)
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: commandcodeDeepseekDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"commandcode": first, "deepseek": second},
	})
	opts := RunOptions{
		ExplicitProvider: "commandcode",
		ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
		MaxAttempts:      4,
	}
	previewOpts := opts
	previewOpts.DryRun = true
	previewOutcome, err := engine.Run(context.Background(), sampleRequest(), previewOpts, nil)
	if err != nil || previewOutcome.Preview == nil || previewOutcome.Preview.Budget == nil {
		t.Fatalf("dry-run err=%v preview=%+v", err, previewOutcome.Preview)
	}
	attemptBytes := previewOutcome.Preview.Budget.InputBytes
	if attemptBytes <= 0 {
		t.Fatalf("attempt bytes = %d", attemptBytes)
	}
	opts.MaxTotalInputBytes = attemptBytes + attemptBytes/10
	outcome, err := engine.Run(context.Background(), sampleRequest(), opts, nil)
	if err == nil {
		t.Fatal("expected failed review when failover cannot fit total budget")
	}
	if first.callCount() != 1 || second.callCount() != 0 {
		t.Fatalf("calls first=%d second=%d, want 1/0", first.callCount(), second.callCount())
	}
	if outcome.Result.Status != review.StatusFailed || outcome.Result.Approved() {
		t.Fatalf("result = %+v", outcome.Result)
	}
	if outcome.Result.Budget == nil || outcome.Result.Budget.Requests != 1 ||
		outcome.Result.Budget.InputBytes != attemptBytes || outcome.Result.Budget.InputBytes > opts.MaxTotalInputBytes {
		t.Fatalf("budget = %+v max=%d attempt=%d", outcome.Result.Budget, opts.MaxTotalInputBytes, attemptBytes)
	}
}

func TestMultiBatchFailoverRespectsTightTotalInputBudget(t *testing.T) {
	files := map[string]string{
		"a.go": strings.Repeat("a", 1500),
		"b.go": strings.Repeat("b", 1500),
	}
	material := structuredMaterialContext(files, 0)
	caps := review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: 9000, MaxTimeoutSeconds: 1200}
	first := &fakeBackend{
		id:   "opencode",
		caps: caps,
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{}, quotaFailure()
		},
	}
	second := passStructuredBackend("opencode", 9000, nil, nil)
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: commandcodeDeepseekDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"commandcode": first, "deepseek": second},
	})
	opts := RunOptions{
		ExplicitProvider: "commandcode",
		ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
		MaxAttempts:      4,
	}
	previewOpts := opts
	previewOpts.DryRun = true
	previewOutcome, err := engine.Run(context.Background(), sampleRequest(), previewOpts, nil)
	if err != nil || previewOutcome.Preview == nil || previewOutcome.Preview.Budget == nil {
		t.Fatalf("dry-run err=%v preview=%+v", err, previewOutcome.Preview)
	}
	batches := len(previewOutcome.Preview.Batches)
	if batches < 2 {
		t.Fatalf("expected multiple batches, got %+v", previewOutcome.Preview.Batches)
	}
	planned := previewOutcome.Preview.Budget.InputBytes
	opts.MaxTotalInputBytes = planned + planned/int64(batches)/2
	outcome, err := engine.Run(context.Background(), sampleRequest(), opts, nil)
	if err == nil {
		t.Fatal("expected budget failure after failover consumed total input budget")
	}
	if first.callCount() != 1 || second.callCount() != 1 {
		t.Fatalf("calls first=%d second=%d, want 1/1", first.callCount(), second.callCount())
	}
	if outcome.Result.Status != review.StatusFailed || outcome.Result.Approved() {
		t.Fatalf("result = %+v", outcome.Result)
	}
	if outcome.Result.Budget == nil || outcome.Result.Budget.Requests != 2 ||
		outcome.Result.Budget.InputBytes <= 0 || outcome.Result.Budget.InputBytes > opts.MaxTotalInputBytes {
		t.Fatalf("budget = %+v max=%d", outcome.Result.Budget, opts.MaxTotalInputBytes)
	}
	if outcome.Result.Coverage == nil || outcome.Result.Coverage.Failed == 0 {
		t.Fatalf("coverage = %+v", outcome.Result.Coverage)
	}
}

func TestBatchFailurePublicationErrorPreservesOriginalFailure(t *testing.T) {
	files := map[string]string{
		"a.go": strings.Repeat("a", 1500),
		"b.go": strings.Repeat("b", 1500),
	}
	material := structuredMaterialContext(files, 0)
	calls := 0
	backend := &fakeBackend{
		id:   "opencode",
		caps: review.Capabilities{ReadOnly: true, NetworkAccess: true, MaxInputBytes: 9000, MaxTimeoutSeconds: 1200},
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			calls++
			if calls > 1 {
				return review.ExecutionResult{}, timeoutFailure()
			}
			return review.ExecutionResult{Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured, Verdict: review.VerdictPass, Summary: "ok"}, nil
		},
	}
	publisher := &fakePublisher{err: errors.New("publish rejected")}
	engine := mustEngine(t, Options{
		Registry: mustDefaultRegistry(t), Discovery: okDiscovery(t),
		Source: &fakeSource{context: material}, Backends: map[string]review.Backend{"deepseek": backend}, Publisher: publisher,
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek", ExplicitModel: "deepseek/deepseek-flash",
		AuthorizePublish: true, MaxAttempts: 1,
	}, nil)
	if err == nil {
		t.Fatal("expected batch failure")
	}
	if review.ErrorClassOf(err) != review.ClassTimeout || outcome.ExitCode != ExitTimeout {
		t.Fatalf("err class=%s outcome=%+v err=%v", review.ErrorClassOf(err), outcome, err)
	}
	if publisher.callCount() != 1 || len(publisher.results) != 1 || publisher.results[0].Status != review.StatusFailed {
		t.Fatalf("publisher calls=%d results=%+v", publisher.callCount(), publisher.results)
	}
}

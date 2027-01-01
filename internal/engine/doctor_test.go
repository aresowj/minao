package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func TestDoctorDiscoveryOnlyReportsAllProvidersWithoutLiveProbes(t *testing.T) {
	discovery := okDiscovery(t)
	var mu sync.Mutex
	localCalls := 0
	makeBackend := func(id string) *fakeBackend {
		return &fakeBackend{
			id: id,
			doctor: func(context.Context, review.Model) error {
				mu.Lock()
				localCalls++
				mu.Unlock()
				return nil
			},
		}
	}
	claude := makeBackend("claude")
	opencode := makeBackend("opencode")
	binaryCalls := 0
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: discovery,
		Backends:  map[string]review.Backend{"claude": claude, "opencode": opencode},
	})
	report, err := engine.Doctor(context.Background(), DoctorOptions{
		DiscoveryOnly: true,
		BinaryResolver: func(rp provider.ResolvedProvider) (string, error) {
			binaryCalls++
			return "/fake/bin/" + rp.Harness.Binary, nil
		},
	})
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	if !report.OK() || report.ExitCode() != ExitSuccess {
		t.Fatalf("report not OK: %+v", report)
	}
	if len(report.Providers) != 8 {
		t.Fatalf("providers = %d, want 8", len(report.Providers))
	}
	wantOrder := []string{"anthropic", "commandcode", "deepseek", "opencode", "opencode-go", "openrouter", "vercel", "vercel-token-pass"}
	for i, entry := range report.Providers {
		if entry.Provider != wantOrder[i] {
			t.Fatalf("providers[%d] = %q, want %q", i, entry.Provider, wantOrder[i])
		}
		if entry.ProbeStatus != "SKIPPED" || entry.ProbeDetail != "discovery-only" {
			t.Fatalf("%s probe = %q/%q", entry.Provider, entry.ProbeStatus, entry.ProbeDetail)
		}
		if entry.BinaryStatus != "FOUND" || entry.ResolvedBinary == "" {
			t.Fatalf("%s binary = %+v", entry.Provider, entry)
		}
		if !entry.PromptExists || entry.AuthStatus != "FOUND" {
			t.Fatalf("%s auth/prompt = %+v", entry.Provider, entry)
		}
		if entry.Harness == "" || entry.Model == "" || entry.Effort == "" {
			t.Fatalf("%s missing routing metadata: %+v", entry.Provider, entry)
		}
	}
	if binaryCalls != 8 || localCalls != 8 {
		t.Fatalf("binaryCalls=%d localCalls=%d, want 8/8", binaryCalls, localCalls)
	}
	if claude.callCount() != 0 || opencode.callCount() != 0 {
		t.Fatalf("discovery-only executed probes: claude=%d opencode=%d", claude.callCount(), opencode.callCount())
	}
}

func TestDoctorTargetOverrideAndPromptChecks(t *testing.T) {
	discovery := okDiscovery(t)
	backend := &fakeBackend{id: "opencode"}
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: discovery,
		Backends:  map[string]review.Backend{"opencode": backend},
	})
	resolver := func(rp provider.ResolvedProvider) (string, error) { return "/fake/" + rp.Harness.Binary, nil }
	report, err := engine.Doctor(context.Background(), DoctorOptions{
		Provider:       "deepseek",
		ModelOverride:  "deepseek/custom-model",
		EffortOverride: "high",
		DiscoveryOnly:  true,
		BinaryResolver: resolver,
	})
	if err != nil {
		t.Fatalf("Doctor override: %v", err)
	}
	if len(report.Providers) != 1 {
		t.Fatalf("providers = %d", len(report.Providers))
	}
	entry := report.Providers[0]
	if entry.Provider != "deepseek" || entry.Model != "deepseek/custom-model" || entry.Effort != "high" {
		t.Fatalf("override entry = %+v", entry)
	}
	if !report.OK() {
		t.Fatalf("override report not OK: %+v", report)
	}
	discovery.mu.Lock()
	probes := append([]provider.ProbeRequest(nil), discovery.probes...)
	discovery.mu.Unlock()
	if len(probes) == 0 || probes[0].Model != "deepseek/custom-model" {
		t.Fatalf("auth probe did not use override model: %+v", probes)
	}

	root := t.TempDir()
	report, err = engine.Doctor(context.Background(), DoctorOptions{
		Provider: "deepseek", ProjectRoot: root, BinaryResolver: resolver,
	})
	if err != nil {
		t.Fatalf("Doctor missing prompt: %v", err)
	}
	if report.OK() || len(report.Providers) != 1 {
		t.Fatalf("missing prompt report = %+v", report)
	}
	entry = report.Providers[0]
	if entry.PromptExists || entry.ProbeStatus != "MISSING_PROMPT" {
		t.Fatalf("missing prompt entry = %+v", entry)
	}
	if backend.callCount() != 0 {
		t.Fatalf("backend ran with missing prompt: %d", backend.callCount())
	}

	// Create the declared prompt file and confirm discovery succeeds again.
	promptPath := root + "/.github/prompts/review-opencode.md"
	if err := writeTestFile(promptPath, "review prompt\n"); err != nil {
		t.Fatalf("write prompt: %v", err)
	}
	report, err = engine.Doctor(context.Background(), DoctorOptions{
		Provider: "deepseek", ProjectRoot: root, DiscoveryOnly: true, BinaryResolver: resolver,
	})
	if err != nil {
		t.Fatalf("Doctor with prompt: %v", err)
	}
	if !report.OK() || !report.Providers[0].PromptExists || report.Providers[0].ProbeStatus != "SKIPPED" {
		t.Fatalf("prompt-present report = %+v", report)
	}
}

func TestDoctorMissingBinaryFailsClosed(t *testing.T) {
	discovery := okDiscovery(t)
	backend := &fakeBackend{id: "opencode"}
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: discovery,
		Backends:  map[string]review.Backend{"opencode": backend},
	})
	report, err := engine.Doctor(context.Background(), DoctorOptions{
		Provider: "deepseek",
		BinaryResolver: func(provider.ResolvedProvider) (string, error) {
			return "", errors.New("not found")
		},
	})
	if err != nil {
		t.Fatalf("Doctor missing binary: %v", err)
	}
	if report.OK() {
		t.Fatalf("missing binary report OK: %+v", report)
	}
	entry := report.Providers[0]
	if entry.BinaryStatus != "MISSING" || entry.ProbeStatus != "MISSING_BINARY" || !strings.Contains(entry.ProbeDetail, "Binary 'opencode' not found") {
		t.Fatalf("missing binary entry = %+v", entry)
	}
	if backend.callCount() != 0 {
		t.Fatalf("backend executed: %d", backend.callCount())
	}
}

func TestDoctorLiveProbesClassifyFailuresAndRedact(t *testing.T) {
	discovery := okDiscovery(t)
	opencodeBackend := &fakeBackend{id: "opencode"}
	claudeBackend := &fakeBackend{id: "claude"}
	opencodeProbe := &probeFakeBackend{
		fakeBackend: opencodeBackend,
		probe: func(ctx context.Context, model review.Model) error {
			switch model.Provider {
			case "commandcode":
				return nil
			case "deepseek":
				return errors.New("quota exhausted sk-abcdefghijklmnop\n" + strings.Repeat("x", 300))
			case "openrouter":
				return errors.New("401 unauthorized")
			case "opencode":
				return errors.New("model not found")
			case "opencode-go":
				return errors.New("temporary transport failure")
			default:
				return nil
			}
		},
	}
	claudeProbe := &probeFakeBackend{fakeBackend: claudeBackend}
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: discovery,
		Backends: map[string]review.Backend{
			"opencode": opencodeProbe,
			"claude":   claudeProbe,
		},
	})
	report, err := engine.Doctor(context.Background(), DoctorOptions{
		Timeout:        5 * time.Second,
		BinaryResolver: func(rp provider.ResolvedProvider) (string, error) { return "/fake/bin/" + rp.Harness.Binary, nil },
	})
	if err != nil {
		t.Fatalf("Doctor live: %v", err)
	}
	if report.OK() || report.ExitCode() != ExitFailure {
		t.Fatalf("live failures report OK: %+v", report)
	}
	byProvider := make(map[string]DoctorProvider)
	for _, entry := range report.Providers {
		byProvider[entry.Provider] = entry
	}
	wantStatus := map[string]string{
		"anthropic":   "OK",
		"commandcode": "OK",
		"deepseek":    "QUOTA_OR_COOLDOWN",
		"opencode":    "MODEL_UNAVAILABLE",
		"opencode-go": "ERROR",
		"openrouter":  "UNAUTHENTICATED",
	}
	for name, want := range wantStatus {
		entry := byProvider[name]
		if entry.ProbeStatus != want {
			t.Errorf("%s probe status = %q, want %q (%+v)", name, entry.ProbeStatus, want, entry)
		}
	}
	deepseek := byProvider["deepseek"]
	if strings.Contains(deepseek.ProbeDetail, "sk-abcdefghijklmnop") {
		t.Fatalf("probe detail leaked credential: %q", deepseek.ProbeDetail)
	}
	if strings.ContainsAny(deepseek.ProbeDetail, "\r\n") || len(deepseek.ProbeDetail) > 183 {
		t.Fatalf("probe detail not bounded single-line: %q", deepseek.ProbeDetail)
	}
	if opencodeBackend.callCount() != 0 || claudeBackend.callCount() != 0 {
		t.Fatalf("probe-capable backend fell back to Execute: opencode=%d claude=%d", opencodeBackend.callCount(), claudeBackend.callCount())
	}
}

func TestDoctorLiveProbeFallsBackToExecuteAndHandlesResultFailure(t *testing.T) {
	discovery := okDiscovery(t)
	var captured []review.ExecutionRequest
	backend := &fakeBackend{
		id: "opencode",
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			captured = append(captured, request)
			return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "OK"}, nil
		},
	}
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: discovery,
		Backends:  map[string]review.Backend{"opencode": backend},
	})
	report, err := engine.Doctor(context.Background(), DoctorOptions{
		Provider:       "deepseek",
		Timeout:        5 * time.Second,
		BinaryResolver: func(provider.ResolvedProvider) (string, error) { return "/fake/opencode", nil },
	})
	if err != nil {
		t.Fatalf("Doctor Execute probe: %v", err)
	}
	if !report.OK() || report.Providers[0].ProbeStatus != "OK" || report.Providers[0].ProbeDetail != "Model responded" {
		t.Fatalf("report = %+v", report)
	}
	if len(captured) != 1 {
		t.Fatalf("Execute calls = %d, want 1", len(captured))
	}
	req := captured[0]
	if req.Model.Provider != "deepseek" || req.Model.ID != "deepseek/deepseek-flash" {
		t.Fatalf("probe model = %+v", req.Model)
	}
	if !strings.Contains(req.Instructions, "Connectivity check") || len(req.Context.Text) != 1 || len(req.Context.Attachments) != 0 {
		t.Fatalf("unexpected connectivity request: %+v", req)
	}
	if req.TimeoutSeconds <= 0 {
		t.Fatalf("probe timeout = %d", req.TimeoutSeconds)
	}

	failed := &fakeBackend{
		id: "opencode",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{Status: review.StatusFailed, Reason: "quota exhausted"}, nil
		},
	}
	engineFailed := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: okDiscovery(t),
		Backends:  map[string]review.Backend{"opencode": failed},
	})
	report, err = engineFailed.Doctor(context.Background(), DoctorOptions{
		Provider:       "deepseek",
		Timeout:        5 * time.Second,
		BinaryResolver: func(provider.ResolvedProvider) (string, error) { return "/fake/opencode", nil },
	})
	if err != nil {
		t.Fatalf("Doctor failed result probe: %v", err)
	}
	if report.OK() || report.Providers[0].ProbeStatus != "QUOTA_OR_COOLDOWN" || !strings.Contains(report.Providers[0].ProbeDetail, "quota exhausted") {
		t.Fatalf("failed result report = %+v", report)
	}
}

func TestDoctorProbeTimeoutClassification(t *testing.T) {
	discovery := okDiscovery(t)
	base := &fakeBackend{id: "opencode"}
	probe := &probeFakeBackend{
		fakeBackend: base,
		probe: func(context.Context, review.Model) error {
			return context.DeadlineExceeded
		},
	}
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: discovery,
		Backends:  map[string]review.Backend{"opencode": probe},
	})
	report, err := engine.Doctor(context.Background(), DoctorOptions{
		Provider:       "deepseek",
		Timeout:        time.Second,
		BinaryResolver: func(provider.ResolvedProvider) (string, error) { return "/fake/opencode", nil },
	})
	if err != nil {
		t.Fatalf("Doctor timeout: %v", err)
	}
	if report.OK() || report.Providers[0].ProbeStatus != "TIMEOUT" {
		t.Fatalf("timeout report = %+v", report)
	}
}

func TestDoctorFailsClosedOnMissingAuthAndUnmappedCredentials(t *testing.T) {
	discovery := noAuthDiscovery(t)
	var probeCalls int
	base := &fakeBackend{id: "opencode"}
	probe := &probeFakeBackend{
		fakeBackend: base,
		probe: func(context.Context, review.Model) error {
			probeCalls++
			return nil
		},
	}
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: discovery,
		Backends:  map[string]review.Backend{"opencode": probe},
	})
	report, err := engine.Doctor(context.Background(), DoctorOptions{
		Provider:       "deepseek",
		Timeout:        5 * time.Second,
		BinaryResolver: func(provider.ResolvedProvider) (string, error) { return "/fake/opencode", nil },
	})
	if err != nil {
		t.Fatalf("Doctor missing auth: %v", err)
	}
	if report.OK() {
		t.Fatalf("missing auth report OK: %+v", report)
	}
	entry := report.Providers[0]
	if entry.AuthStatus != "MISSING" || entry.ProbeStatus != "MISSING_AUTH" || !strings.Contains(entry.AuthDetail, "DEEPSEEK_API_KEY") {
		t.Fatalf("missing auth entry = %+v", entry)
	}
	if probeCalls != 0 || base.callCount() != 0 {
		t.Fatalf("model calls before auth success: probe=%d execute=%d", probeCalls, base.callCount())
	}

	reg := mustDefaultRegistry(t)
	reg.Providers["mystery"] = provider.Provider{
		DisplayName: "Mystery",
		Harness:     "opencode",
		OpenWeight:  true,
		Model:       "mystery/model",
		Effort:      "default",
	}
	reg.FallbackList = []provider.FallbackEntry{{Provider: "mystery", Model: "mystery/model"}}
	unmappedBackend := &fakeBackend{id: "opencode"}
	unmappedEngine := mustEngine(t, Options{
		Registry:  reg,
		Discovery: okDiscovery(t),
		Source:    &fakeSource{context: sampleContext()},
		Backends:  map[string]review.Backend{"opencode": unmappedBackend},
	})
	report, err = unmappedEngine.Doctor(context.Background(), DoctorOptions{
		Provider:       "mystery",
		DiscoveryOnly:  true,
		BinaryResolver: func(provider.ResolvedProvider) (string, error) { return "/fake/opencode", nil },
	})
	if err != nil {
		t.Fatalf("Doctor unmapped: %v", err)
	}
	if report.OK() || report.Providers[0].ProbeStatus != "MISSING_AUTH" || report.Providers[0].AuthStatus != "MISSING" {
		t.Fatalf("unmapped doctor report = %+v", report)
	}
	if len(report.Providers[0].AuthEnvFound) != 0 || len(report.Providers[0].ProfilesFound) != 0 {
		t.Fatalf("unmapped credentials reported found: %+v", report.Providers[0])
	}
	if _, err := unmappedEngine.Run(context.Background(), sampleRequest(), RunOptions{}, nil); err == nil || !errors.Is(err, ErrNoEligibleModel) {
		t.Fatalf("unmapped fallback err = %v", err)
	}
	if unmappedBackend.callCount() != 0 {
		t.Fatalf("unmapped fallback executed backend: %d", unmappedBackend.callCount())
	}
}

func TestDoctorCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: okDiscovery(t),
		Backends:  map[string]review.Backend{"opencode": &fakeBackend{id: "opencode"}},
	})
	_, err := engine.Doctor(ctx, DoctorOptions{
		Provider:       "deepseek",
		DiscoveryOnly:  true,
		BinaryResolver: func(provider.ResolvedProvider) (string, error) { return "/fake/opencode", nil },
	})
	if err == nil || review.ErrorClassOf(err) != review.ClassCanceled {
		t.Fatalf("cancelled Doctor err = %v (class %s)", err, review.ErrorClassOf(err))
	}
}

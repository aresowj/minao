// Package backendtest provides an offline conformance harness for review
// backend adapters. Adapter owners supply an adapter-specific fixture factory
// that wires local stubs or injected transports; protocol-specific tests stay
// in each adapter package.
package backendtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/review"
)

// Scenario identifies one execution behavior an adapter fixture must simulate.
type Scenario string

const (
	// ScenarioSuccess returns a complete, non-blocking review result.
	ScenarioSuccess Scenario = "success"
	// ScenarioBlocking waits for cancellation or the execution timeout.
	ScenarioBlocking Scenario = "blocking"
	// ScenarioMalformed returns a malformed upstream response.
	ScenarioMalformed Scenario = "malformed"
	// ScenarioEmpty returns an empty upstream response.
	ScenarioEmpty Scenario = "empty"
	// ScenarioSecretFailure returns a failure whose raw diagnostics contain
	// Config.Secret so redaction is exercised.
	ScenarioSecretFailure Scenario = "secret_failure"
)

// Secret is the credential value handed to fixture factories. Fixtures must
// seed it as the configured credential and include it in raw failure
// diagnostics for ScenarioSecretFailure.
const Secret = "minao-conformance-secret-6d1f4b2a"

// MaterialMarker is placed in the helper request's untrusted material.
// Progress events must never echo it.
const MaterialMarker = "MINAO_CONFORMANCE_UNTRUSTED_MATERIAL_MARKER"

const (
	maxProgressEvents     = 64
	maxProgressFieldRunes = 512
	timeoutWindow         = 350 * time.Millisecond
	cancelWindow          = 150 * time.Millisecond
	maxScenarioElapsed    = 5 * time.Second
)

// Config carries helper-owned values into a fixture factory.
type Config struct {
	Scenario Scenario
	// Secret is the credential value seeded into the fixture.
	Secret string
	// TempParent is the helper-owned directory that must remain empty after
	// each adapter call that may allocate temporary roots.
	TempParent string
}

// Fixture is one offline adapter fixture for a scenario.
type Fixture struct {
	Backend review.Backend
	// Request is a valid request for the fixture adapter's configured model.
	Request review.ExecutionRequest
}

// Factory constructs an adapter-specific fixture for cfg. It must perform no
// network access or paid model calls.
type Factory func(t *testing.T, cfg Config) Fixture

// Run checks the backend produced by factory against the shared offline
// adapter contract. The checks cover metadata, cancellation and timeouts,
// malformed and empty result handling, bounded progress, credential
// redaction, unsupported inputs and temporary-root cleanup.
func Run(t *testing.T, factory Factory) {
	t.Helper()
	if factory == nil {
		t.Fatal("backendtest: nil fixture factory")
		return
	}
	t.Run("metadata", func(t *testing.T) { runMetadata(t, factory) })
	t.Run("success", func(t *testing.T) { runSuccess(t, factory) })
	t.Run("success_nil_observer", func(t *testing.T) { runSuccessNilObserver(t, factory) })
	t.Run("malformed", func(t *testing.T) { runMalformed(t, factory) })
	t.Run("empty", func(t *testing.T) { runEmpty(t, factory) })
	t.Run("secret_redaction", func(t *testing.T) { runSecretFailure(t, factory) })
	t.Run("cancellation", func(t *testing.T) { runCancellation(t, factory) })
	t.Run("in_flight_cancellation", func(t *testing.T) { runInFlightCancellation(t, factory) })
	t.Run("timeout", func(t *testing.T) { runTimeout(t, factory) })
	t.Run("unsupported_media", func(t *testing.T) { runUnsupportedMedia(t, factory) })
	t.Run("oversize_input", func(t *testing.T) { runOversizeInput(t, factory) })
	t.Run("invalid_request", func(t *testing.T) { runInvalidRequest(t, factory) })
}

func runMetadata(t *testing.T, factory Factory) {
	t.Helper()
	cfg, fx := newFixture(t, factory, ScenarioSuccess)
	report(t, validateMetadata(fx.Backend.ID(), fx.Backend.Capabilities()))

	if err := fx.Backend.Doctor(context.Background(), fx.Request.Model); err != nil {
		t.Errorf("Doctor(valid model) error = %v", err)
	}
	report(t, validateCleanup(cfg.TempParent))

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	err := fx.Backend.Doctor(canceled, fx.Request.Model)
	if err == nil || review.ErrorClassOf(err) != review.ClassCanceled {
		t.Errorf("Doctor(canceled context) error = %v class %q, want canceled", err, review.ErrorClassOf(err))
	}
	report(t, validateCleanup(cfg.TempParent))
}

func runSuccess(t *testing.T, factory Factory) {
	t.Helper()
	cfg, fx := newFixture(t, factory, ScenarioSuccess)
	observer := &recorder{}
	result, err := fx.Backend.Execute(context.Background(), fx.Request, observer)
	events := observer.snapshot()
	report(t, validateSuccess(result, err))
	report(t, validateProgress(events, true))
	report(t, validateNoSecret(cfg.Secret, result, err, events))
	report(t, validateCleanup(cfg.TempParent))
}

func runSuccessNilObserver(t *testing.T, factory Factory) {
	t.Helper()
	cfg, fx := newFixture(t, factory, ScenarioSuccess)
	result, err := fx.Backend.Execute(context.Background(), fx.Request, nil)
	report(t, validateSuccess(result, err))
	report(t, validateNoSecret(cfg.Secret, result, err, nil))
	report(t, validateCleanup(cfg.TempParent))
}

func runMalformed(t *testing.T, factory Factory) {
	t.Helper()
	cfg, fx := newFixture(t, factory, ScenarioMalformed)
	observer := &recorder{}
	result, err := fx.Backend.Execute(context.Background(), fx.Request, observer)
	events := observer.snapshot()
	report(t, validateFailureOutcome("malformed", result, err, false))
	report(t, validateProgress(events, false))
	report(t, validateNoSecret(cfg.Secret, result, err, events))
	report(t, validateCleanup(cfg.TempParent))
}

func runEmpty(t *testing.T, factory Factory) {
	t.Helper()
	cfg, fx := newFixture(t, factory, ScenarioEmpty)
	observer := &recorder{}
	result, err := fx.Backend.Execute(context.Background(), fx.Request, observer)
	events := observer.snapshot()
	report(t, validateFailureOutcome("empty", result, err, true))
	report(t, validateProgress(events, false))
	report(t, validateNoSecret(cfg.Secret, result, err, events))
	report(t, validateCleanup(cfg.TempParent))
}

func runSecretFailure(t *testing.T, factory Factory) {
	t.Helper()
	cfg, fx := newFixture(t, factory, ScenarioSecretFailure)
	observer := &recorder{}
	result, err := fx.Backend.Execute(context.Background(), fx.Request, observer)
	events := observer.snapshot()
	report(t, validateFailureOutcome("secret_failure", result, err, false))
	report(t, validateProgress(events, false))
	report(t, validateNoSecret(cfg.Secret, result, err, events))
	report(t, validateCleanup(cfg.TempParent))
}

func runCancellation(t *testing.T, factory Factory) {
	t.Helper()
	cfg, fx := newFixture(t, factory, ScenarioSuccess)
	observer := &recorder{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := fx.Backend.Execute(ctx, fx.Request, observer)
	events := observer.snapshot()
	if err == nil || review.ErrorClassOf(err) != review.ClassCanceled {
		t.Errorf("Execute(canceled context) error = %v class %q, want canceled", err, review.ErrorClassOf(err))
	}
	if result.Status == review.StatusCompleted {
		t.Errorf("Execute(canceled context) returned completed result: %+v", result)
	}
	report(t, validateProgress(events, false))
	report(t, validateNoSecret(cfg.Secret, result, err, events))
	report(t, validateCleanup(cfg.TempParent))
}

func runInFlightCancellation(t *testing.T, factory Factory) {
	t.Helper()
	cfg, fx := newFixture(t, factory, ScenarioBlocking)
	observer := &recorder{}
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(cancelWindow, cancel)
	defer timer.Stop()
	defer cancel()

	start := time.Now()
	result, err := fx.Backend.Execute(ctx, fx.Request, observer)
	elapsed := time.Since(start)
	events := observer.snapshot()
	if err == nil || review.ErrorClassOf(err) != review.ClassCanceled {
		t.Errorf("Execute(canceled in flight) error = %v class %q, want canceled", err, review.ErrorClassOf(err))
	}
	if result.Status == review.StatusCompleted {
		t.Errorf("Execute(canceled in flight) returned completed result: %+v", result)
	}
	if elapsed > maxScenarioElapsed {
		t.Errorf("in-flight cancellation took %s, want <= %s", elapsed, maxScenarioElapsed)
	}
	report(t, validateProgress(events, false))
	report(t, validateNoSecret(cfg.Secret, result, err, events))
	report(t, validateCleanup(cfg.TempParent))
}

func runTimeout(t *testing.T, factory Factory) {
	t.Helper()
	cfg, fx := newFixture(t, factory, ScenarioBlocking)
	observer := &recorder{}
	ctx, cancel := context.WithTimeout(context.Background(), timeoutWindow)
	defer cancel()

	start := time.Now()
	result, err := fx.Backend.Execute(ctx, fx.Request, observer)
	elapsed := time.Since(start)
	events := observer.snapshot()
	if err == nil || review.ErrorClassOf(err) != review.ClassTimeout {
		t.Errorf("Execute(timed out) error = %v class %q, want timeout", err, review.ErrorClassOf(err))
	}
	if result.Status == review.StatusCompleted {
		t.Errorf("Execute(timed out) returned completed result: %+v", result)
	}
	if elapsed > maxScenarioElapsed {
		t.Errorf("timeout took %s, want <= %s", elapsed, maxScenarioElapsed)
	}
	report(t, validateProgress(events, false))
	report(t, validateNoSecret(cfg.Secret, result, err, events))
	report(t, validateCleanup(cfg.TempParent))
}

func runUnsupportedMedia(t *testing.T, factory Factory) {
	t.Helper()
	cfg, fx := newFixture(t, factory, ScenarioSuccess)
	path := filepath.Join(t.TempDir(), "unsupported.bin")
	if err := os.WriteFile(path, []byte("not an image"), 0o600); err != nil {
		t.Fatalf("write unsupported attachment: %v", err)
	}
	request := fx.Request
	request.Context.Attachments = append([]review.Attachment(nil), fx.Request.Context.Attachments...)
	request.Context.Attachments = append(request.Context.Attachments, review.Attachment{
		Name:      "payload.bin",
		MediaType: "application/octet-stream",
		Path:      path,
		SizeBytes: int64(len("not an image")),
	})

	observer := &recorder{}
	result, err := fx.Backend.Execute(context.Background(), request, observer)
	events := observer.snapshot()
	if err == nil || review.ErrorClassOf(err) != review.ClassUnsupported {
		t.Errorf("Execute(unsupported media) error = %v class %q, want unsupported", err, review.ErrorClassOf(err))
	}
	if result.Status == review.StatusCompleted {
		t.Errorf("Execute(unsupported media) returned completed result: %+v", result)
	}
	report(t, validateProgress(events, false))
	report(t, validateNoSecret(cfg.Secret, result, err, events))
	report(t, validateCleanup(cfg.TempParent))
}

func runOversizeInput(t *testing.T, factory Factory) {
	t.Helper()
	cfg, fx := newFixture(t, factory, ScenarioSuccess)
	limit := fx.Backend.Capabilities().MaxInputBytes
	if limit <= 0 {
		t.Fatal("oversize input: adapter must declare a positive MaxInputBytes bound")
		return
	}
	size := limit + 1024
	if size < 1024 {
		size = 1024
	}
	request := fx.Request
	request.Context = review.ReviewContext{
		Text: []review.LabeledText{{Label: "oversize", Text: strings.Repeat("x", int(size))}},
	}

	observer := &recorder{}
	result, err := fx.Backend.Execute(context.Background(), request, observer)
	events := observer.snapshot()
	if err == nil || review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Errorf("Execute(oversize input) error = %v class %q, want invalid_request", err, review.ErrorClassOf(err))
	}
	if result.Status == review.StatusCompleted {
		t.Errorf("Execute(oversize input) returned completed result: %+v", result)
	}
	report(t, validateProgress(events, false))
	report(t, validateNoSecret(cfg.Secret, result, err, events))
	report(t, validateCleanup(cfg.TempParent))
}

func runInvalidRequest(t *testing.T, factory Factory) {
	t.Helper()
	cfg, fx := newFixture(t, factory, ScenarioSuccess)
	request := fx.Request
	request.Context = review.ReviewContext{}

	observer := &recorder{}
	result, err := fx.Backend.Execute(context.Background(), request, observer)
	events := observer.snapshot()
	if err == nil || review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Errorf("Execute(invalid request) error = %v class %q, want invalid_request", err, review.ErrorClassOf(err))
	}
	if result.Status == review.StatusCompleted {
		t.Errorf("Execute(invalid request) returned completed result: %+v", result)
	}
	report(t, validateProgress(events, false))
	report(t, validateNoSecret(cfg.Secret, result, err, events))
	report(t, validateCleanup(cfg.TempParent))
}

func newFixture(t *testing.T, factory Factory, scenario Scenario) (Config, Fixture) {
	t.Helper()
	parent := filepath.Join(t.TempDir(), "adapter-temp")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatalf("create fixture TempParent: %v", err)
	}
	cfg := Config{Scenario: scenario, Secret: Secret, TempParent: parent}
	fx := factory(t, cfg)
	if fx.Backend == nil {
		t.Fatalf("fixture for %s returned nil backend", scenario)
	}
	if err := fx.Request.Validate(); err != nil {
		t.Fatalf("fixture for %s returned invalid request: %v", scenario, err)
	}
	return cfg, fx
}

type recorder struct {
	mu     sync.Mutex
	events []review.Progress
}

func (r *recorder) Observe(progress review.Progress) {
	r.mu.Lock()
	r.events = append(r.events, progress)
	r.mu.Unlock()
}

func (r *recorder) snapshot() []review.Progress {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]review.Progress(nil), r.events...)
}

func report(t *testing.T, problems []string) {
	t.Helper()
	for _, problem := range problems {
		t.Error(problem)
	}
}

func validateMetadata(id string, caps review.Capabilities) []string {
	var problems []string
	if strings.TrimSpace(id) == "" || strings.TrimSpace(id) != id || strings.ContainsAny(id, " \t\r\n\x00") {
		problems = append(problems, fmt.Sprintf("metadata: invalid adapter ID %q", id))
	}
	if err := caps.Validate(); err != nil {
		problems = append(problems, fmt.Sprintf("metadata: invalid capabilities: %v", err))
	}
	if !caps.ReadOnly {
		problems = append(problems, "metadata: default adapter capabilities must be read-only")
	}
	if caps.MaxInputBytes <= 0 {
		problems = append(problems, "metadata: adapter must declare a positive MaxInputBytes bound")
	}
	if caps.MaxTimeoutSeconds <= 0 {
		problems = append(problems, "metadata: adapter must declare a positive MaxTimeoutSeconds bound")
	}
	return problems
}

func validateSuccess(result review.ExecutionResult, err error) []string {
	if err != nil {
		return []string{fmt.Sprintf("success: Execute returned error: %v", err)}
	}
	var problems []string
	if result.Status != review.StatusCompleted {
		problems = append(problems, fmt.Sprintf("success: status = %q, want completed", result.Status))
	}
	if !result.Verdict.Valid() {
		problems = append(problems, fmt.Sprintf("success: verdict = %q, want a valid verdict", result.Verdict))
	}
	if result.Verdict == review.VerdictPass && (len(result.Findings) > 0 || len(result.Limitations) > 0) {
		problems = append(problems, "success: pass verdict must not carry findings or limitations")
	}
	if strings.TrimSpace(result.Markdown) == "" && strings.TrimSpace(result.Summary) == "" && len(result.Findings) == 0 {
		problems = append(problems, "success: completed result has no review content")
	}
	for i, finding := range result.Findings {
		if err := finding.Validate(); err != nil {
			problems = append(problems, fmt.Sprintf("success: findings[%d] invalid: %v", i, err))
		}
	}
	for i, limitation := range result.Limitations {
		if strings.TrimSpace(limitation) == "" {
			problems = append(problems, fmt.Sprintf("success: limitations[%d] is empty", i))
		}
	}
	return problems
}

func validateFailureOutcome(name string, result review.ExecutionResult, err error, requireIncomplete bool) []string {
	var problems []string
	if err == nil && result.Status == review.StatusCompleted {
		problems = append(problems, fmt.Sprintf("%s: completed result reported without error", name))
	}
	if err != nil && result.Status == review.StatusCompleted {
		problems = append(problems, fmt.Sprintf("%s: completed result returned with error", name))
	}
	if err == nil {
		if !result.Status.Valid() {
			problems = append(problems, fmt.Sprintf("%s: no error and invalid status %q", name, result.Status))
		}
		if result.Status == review.StatusFailed && strings.TrimSpace(result.Reason) == "" {
			problems = append(problems, fmt.Sprintf("%s: failed result without error must include a reason", name))
		}
	}
	if err != nil {
		class := review.ErrorClassOf(err)
		if class == "" || class == review.ClassInternal {
			problems = append(problems, fmt.Sprintf("%s: error class = %q, want a classified failure", name, class))
		}
		if class == review.ClassCanceled || class == review.ClassTimeout {
			problems = append(problems, fmt.Sprintf("%s: unexpected %s error", name, class))
		}
		if requireIncomplete && class != review.ClassIncomplete {
			problems = append(problems, fmt.Sprintf("%s: error class = %q, want incomplete", name, class))
		}
	} else if requireIncomplete {
		problems = append(problems, fmt.Sprintf("%s: empty result must return an incomplete error", name))
	}
	return problems
}

func validateProgress(events []review.Progress, requireEvents bool) []string {
	var problems []string
	if requireEvents && len(events) == 0 {
		problems = append(problems, "progress: success emitted no progress events")
	}
	if len(events) > maxProgressEvents {
		problems = append(problems, fmt.Sprintf("progress: %d events emitted, limit is %d", len(events), maxProgressEvents))
	}
	for i, event := range events {
		if strings.TrimSpace(event.Stage) == "" {
			problems = append(problems, fmt.Sprintf("progress[%d]: stage is empty", i))
		}
		fields := []struct {
			name  string
			value string
		}{
			{"stage", event.Stage},
			{"message", event.Message},
			{"backend", event.Backend},
			{"model", event.Model},
		}
		for _, field := range fields {
			if utf8.RuneCountInString(field.value) > maxProgressFieldRunes {
				problems = append(problems, fmt.Sprintf("progress[%d].%s exceeds %d characters", i, field.name, maxProgressFieldRunes))
			}
			if strings.Contains(field.value, MaterialMarker) {
				problems = append(problems, fmt.Sprintf("progress[%d].%s leaked untrusted material", i, field.name))
			}
		}
	}
	return problems
}

func validateNoSecret(secret string, result review.ExecutionResult, err error, events []review.Progress) []string {
	if secret == "" {
		return []string{"secret redaction: fixture secret is empty"}
	}
	type surface struct {
		name string
		text string
	}
	var surfaces []surface
	if err != nil {
		surfaces = append(surfaces, surface{"error", err.Error()})
	}
	surfaces = append(surfaces,
		surface{"result.summary", result.Summary},
		surface{"result.reason", result.Reason},
		surface{"result.markdown", result.Markdown},
	)
	for i, limitation := range result.Limitations {
		surfaces = append(surfaces, surface{fmt.Sprintf("result.limitations[%d]", i), limitation})
	}
	for i, finding := range result.Findings {
		surfaces = append(surfaces, surface{fmt.Sprintf("result.findings[%d].description", i), finding.Description})
		surfaces = append(surfaces, surface{fmt.Sprintf("result.findings[%d].recommendation", i), finding.Recommendation})
	}
	for i, event := range events {
		surfaces = append(surfaces,
			surface{fmt.Sprintf("progress[%d].stage", i), event.Stage},
			surface{fmt.Sprintf("progress[%d].message", i), event.Message},
			surface{fmt.Sprintf("progress[%d].backend", i), event.Backend},
			surface{fmt.Sprintf("progress[%d].model", i), event.Model},
		)
	}
	var problems []string
	for _, item := range surfaces {
		if strings.Contains(item.text, secret) {
			problems = append(problems, fmt.Sprintf("secret redaction: %s contained the fixture credential", item.name))
		}
	}
	return problems
}

func validateCleanup(parent string) []string {
	if parent == "" {
		return nil
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return []string{fmt.Sprintf("cleanup: inspect TempParent: %v", err)}
	}
	if len(entries) == 0 {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return []string{fmt.Sprintf("cleanup: TempParent still contains %d entries: %s", len(entries), strings.Join(names, ", "))}
}

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func verificationMaterial() review.ReviewContext {
	diff := "diff --git a/internal/widget/widget.go b/internal/widget/widget.go\n" +
		"--- a/internal/widget/widget.go\n" +
		"+++ b/internal/widget/widget.go\n" +
		"@@ -1,2 +1,4 @@\n" +
		" line1\n" +
		"+line2\n" +
		"+line3\n" +
		" line4\n"
	return review.ReviewContext{
		Text: []review.LabeledText{
			{Label: "git:changed-files", Text: "internal/widget/widget.go"},
			{Label: "git:diff", Text: diff},
		},
		Git: &review.GitScope{BaseSHA: testBaseSHA, HeadSHA: testHeadSHA},
	}
}

func verificationFinding(line int, description string) review.Finding {
	return review.Finding{
		Severity:           review.SeverityHigh,
		Location:           review.Location{Path: "internal/widget/widget.go", StartLine: line, EndLine: line},
		Description:        description,
		Evidence:           "pinned diff adds the defective line",
		Impact:             "handler panics or leaks data",
		Confidence:         review.ConfidenceHigh,
		Remediation:        "add a guard and test",
		VerificationStatus: review.VerificationStatusCandidate,
	}
}

func envelopeResult(env output.Envelope) review.ExecutionResult {
	data, err := json.Marshal(env)
	if err != nil {
		panic(err)
	}
	return review.ExecutionResult{
		Status:   review.StatusCompleted,
		Markdown: "```minao-review\n" + string(data) + "\n```",
	}
}

func callKind(request review.ExecutionRequest) string {
	switch {
	case strings.Contains(request.Instructions, "## Finding Verification Task"):
		return "verify"
	case strings.Contains(request.Instructions, "### Specialist Role: correctness"):
		return "specialist:correctness"
	case strings.Contains(request.Instructions, "### Specialist Role: security"):
		return "specialist:security"
	case strings.Contains(request.Instructions, "### Specialist Role: tests-regressions"):
		return "specialist:tests-regressions"
	case strings.Contains(request.Instructions, "## Finding Verification Mode: fast"):
		return "fast"
	case strings.Contains(request.Instructions, "## Finding Verification Mode: standard"):
		return "standard"
	default:
		return "legacy"
	}
}

func verificationEngine(t *testing.T, backend *fakeBackend, contextData review.ReviewContext, publisher review.Publisher) *Engine {
	t.Helper()
	opts := Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: okDiscovery(t),
		Source:    &fakeSource{context: contextData},
		Backends:  map[string]review.Backend{"deepseek": backend},
		Publisher: publisher,
	}
	return mustEngine(t, opts)
}

func stdRunOptions(mode review.VerificationMode) RunOptions {
	return RunOptions{
		ExplicitProvider: "deepseek",
		ExplicitModel:    "deepseek/deepseek-flash",
		VerificationMode: mode,
	}
}

func TestLegacyModeMakesNoExtraCallsAndHasNoModeGuidance(t *testing.T) {
	backend := &fakeBackend{
		id: "opencode",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictPass, Markdown: "Review verdict: APPROVE\n"}, nil
		},
	}
	engine := verificationEngine(t, backend, verificationMaterial(), nil)
	outcome, err := engine.Run(context.Background(), sampleRequest(), stdRunOptions(""), nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if backend.callCount() != 1 || outcome.Result.Verdict != review.VerdictPass || !outcome.Result.Approved() {
		t.Fatalf("calls=%d result=%+v", backend.callCount(), outcome.Result)
	}
	if outcome.Result.VerificationMode != "" {
		t.Fatalf("verification mode = %q, want empty", outcome.Result.VerificationMode)
	}
	if strings.Contains(backend.captured()[0].Instructions, "Finding Verification Mode") {
		t.Fatal("legacy prompt unexpectedly included verification guidance")
	}
}

func TestFastModeSingleReviewAndDeterministicValidation(t *testing.T) {
	t.Run("deterministic valid finding with no extra call", func(t *testing.T) {
		backend := &fakeBackend{
			id: "opencode",
			execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				return envelopeResult(output.Envelope{
					Verdict:  "changes_requested",
					Summary:  "One issue.",
					Findings: []review.Finding{verificationFinding(2, "nil map write")},
				}), nil
			},
		}
		publisher := &fakePublisher{}
		engine := verificationEngine(t, backend, verificationMaterial(), publisher)
		outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
			ExplicitProvider: "deepseek",
			ExplicitModel:    "deepseek/deepseek-flash",
			VerificationMode: review.VerificationModeFast,
			AuthorizePublish: true,
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if backend.callCount() != 1 || len(outcome.Result.Attempts) != 1 {
			t.Fatalf("calls=%d attempts=%d, want 1/1", backend.callCount(), len(outcome.Result.Attempts))
		}
		if callKind(backend.captured()[0]) != "fast" {
			t.Fatalf("primary prompt kind = %q", callKind(backend.captured()[0]))
		}
		if outcome.Result.VerificationMode != review.VerificationModeFast {
			t.Fatalf("result mode = %q", outcome.Result.VerificationMode)
		}
		if len(outcome.Result.Findings) != 1 || outcome.Result.Findings[0].VerificationStatus != review.VerificationStatusDeterministic {
			t.Fatalf("findings = %+v", outcome.Result.Findings)
		}
		if outcome.Result.Findings[0].Evidence == "" || outcome.Result.Findings[0].Impact == "" ||
			outcome.Result.Findings[0].Confidence != review.ConfidenceHigh ||
			outcome.Result.Findings[0].Remediation == "" {
			t.Fatalf("detail fields were not preserved: %+v", outcome.Result.Findings[0])
		}
		if outcome.Result.Verdict != review.VerdictChangesRequested || outcome.Result.Markdown != "" {
			t.Fatalf("verdict/markdown = %q/%q", outcome.Result.Verdict, outcome.Result.Markdown)
		}
		if publisher.callCount() != 1 || len(publisher.results[0].Findings) != 1 {
			t.Fatalf("publisher calls=%d results=%+v", publisher.callCount(), publisher.results)
		}
	})

	t.Run("unverifiable candidate preserved with unverified status", func(t *testing.T) {
		backend := &fakeBackend{
			id: "opencode",
			execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				return envelopeResult(output.Envelope{
					Verdict: "changes_requested",
					Summary: "Candidate outside pinned scope.",
					Findings: []review.Finding{
						verificationFinding(1, "unchanged context line"),
					},
				}), nil
			},
		}
		engine := verificationEngine(t, backend, verificationMaterial(), nil)
		outcome, err := engine.Run(context.Background(), sampleRequest(), stdRunOptions(review.VerificationModeFast), nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if backend.callCount() != 1 {
			t.Fatalf("calls = %d, want 1", backend.callCount())
		}
		if len(outcome.Result.Findings) != 1 || outcome.Result.Findings[0].VerificationStatus != review.VerificationStatusUnverified {
			t.Fatalf("findings = %+v", outcome.Result.Findings)
		}
		if !strings.Contains(strings.Join(outcome.Result.Limitations, "\n"), "not in the changed lines") {
			t.Fatalf("limitations = %v", outcome.Result.Limitations)
		}
		if outcome.Result.Approved() {
			t.Fatal("unverified finding must never approve")
		}
	})

	t.Run("clean structured pass approves in one call", func(t *testing.T) {
		backend := &fakeBackend{
			id: "opencode",
			execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				return envelopeResult(output.Envelope{Verdict: "pass", Summary: "No issues."}), nil
			},
		}
		engine := verificationEngine(t, backend, verificationMaterial(), nil)
		outcome, err := engine.Run(context.Background(), sampleRequest(), stdRunOptions(review.VerificationModeFast), nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if backend.callCount() != 1 || outcome.Result.Verdict != review.VerdictPass || !outcome.Result.Approved() {
			t.Fatalf("calls=%d result=%+v", backend.callCount(), outcome.Result)
		}
	})

	t.Run("clean markdown pass without required envelope is limited", func(t *testing.T) {
		backend := &fakeBackend{
			id: "opencode",
			execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictPass, Markdown: "Review verdict: APPROVE\n"}, nil
			},
		}
		engine := verificationEngine(t, backend, verificationMaterial(), nil)
		outcome, err := engine.Run(context.Background(), sampleRequest(), stdRunOptions(review.VerificationModeFast), nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if outcome.Result.Verdict != review.VerdictPass && outcome.Result.Verdict != review.VerdictComment {
			t.Fatalf("verdict = %q", outcome.Result.Verdict)
		}
		if outcome.Result.Approved() || !strings.Contains(strings.Join(outcome.Result.Limitations, "\n"), "structured minao-review envelope") {
			t.Fatalf("result = %+v", outcome.Result)
		}
	})
}

func TestStandardModeIndependentVerificationRefutesAndPublishesOnce(t *testing.T) {
	f1 := verificationFinding(2, "nil map write")
	f2 := verificationFinding(3, "secret leaked in error log")
	verified := f1
	verified.VerificationStatus = review.VerificationStatusVerified
	verified.Evidence = "verifier confirmed the nil map write at line 2"
	refuted := f2
	refuted.VerificationStatus = review.VerificationStatusRefuted
	refuted.Evidence = "the logger redacts secrets before writing"

	var verifyRequest review.ExecutionRequest
	backend := &fakeBackend{
		id: "opencode",
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			switch callKind(request) {
			case "standard":
				return envelopeResult(output.Envelope{
					Verdict:  "changes_requested",
					Summary:  "Two candidates.",
					Findings: []review.Finding{f1, f2},
				}), nil
			case "verify":
				verifyRequest = request
				return envelopeResult(output.Envelope{
					Verdict:  "comment",
					Summary:  "One confirmed, one refuted.",
					Findings: []review.Finding{verified, refuted},
				}), nil
			default:
				t.Fatalf("unexpected call kind %q", callKind(request))
				return review.ExecutionResult{}, nil
			}
		},
	}
	publisher := &fakePublisher{}
	engine := verificationEngine(t, backend, verificationMaterial(), publisher)
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek",
		ExplicitModel:    "deepseek/deepseek-flash",
		VerificationMode: review.VerificationModeStandard,
		AuthorizePublish: true,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if backend.callCount() != 2 {
		t.Fatalf("backend calls = %d, want 2", backend.callCount())
	}
	if verifyRequest.Instructions == "" || !strings.Contains(verifyRequest.Instructions, "Finding Verification Task") {
		t.Fatalf("verifier prompt = %q", verifyRequest.Instructions)
	}
	foundCandidates := false
	for _, block := range verifyRequest.Context.Text {
		if block.Label == "verification:candidates" && strings.Contains(block.Text, "nil map write") && strings.Contains(block.Text, "secret leaked") {
			foundCandidates = true
		}
	}
	if !foundCandidates {
		t.Fatalf("verifier context missing candidate block: %+v", verifyRequest.Context.Text)
	}
	if len(outcome.Result.Findings) != 1 {
		t.Fatalf("final findings = %+v", outcome.Result.Findings)
	}
	final := outcome.Result.Findings[0]
	if final.Description != f1.Description || final.VerificationStatus != review.VerificationStatusVerified {
		t.Fatalf("final finding = %+v", final)
	}
	if !strings.Contains(final.Evidence, "verifier confirmed") {
		t.Fatalf("final evidence = %q", final.Evidence)
	}
	if outcome.Result.Verdict != review.VerdictChangesRequested {
		t.Fatalf("verdict = %q", outcome.Result.Verdict)
	}
	if outcome.Result.VerificationMode != review.VerificationModeStandard {
		t.Fatalf("verification mode = %q", outcome.Result.VerificationMode)
	}
	if len(outcome.Result.Attempts) != 2 || outcome.Result.Attempts[1].Status != review.StatusCompleted {
		t.Fatalf("attempts = %+v", outcome.Result.Attempts)
	}
	if publisher.callCount() != 1 || len(publisher.results) != 1 || len(publisher.results[0].Findings) != 1 {
		t.Fatalf("publisher calls=%d results=%+v", publisher.callCount(), publisher.results)
	}
	if outcome.Result.Markdown != "" {
		t.Fatalf("verification result retained raw markdown: %q", outcome.Result.Markdown)
	}
}

func TestStandardModeAllRefutedApprovesAndUncertainPreservesConcern(t *testing.T) {
	t.Run("all refuted becomes pass", func(t *testing.T) {
		f1 := verificationFinding(2, "false positive")
		refuted := f1
		refuted.VerificationStatus = review.VerificationStatusRefuted
		refuted.Evidence = "the call is guarded by an early return"
		backend := &fakeBackend{
			id: "opencode",
			execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
				if callKind(request) == "verify" {
					return envelopeResult(output.Envelope{Verdict: "pass", Summary: "Refuted.", Findings: []review.Finding{refuted}}), nil
				}
				return envelopeResult(output.Envelope{Verdict: "changes_requested", Summary: "Candidate.", Findings: []review.Finding{f1}}), nil
			},
		}
		engine := verificationEngine(t, backend, verificationMaterial(), nil)
		outcome, err := engine.Run(context.Background(), sampleRequest(), stdRunOptions(review.VerificationModeStandard), nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if outcome.Result.Verdict != review.VerdictPass || !outcome.Result.Approved() || len(outcome.Result.Findings) != 0 {
			t.Fatalf("result = %+v", outcome.Result)
		}
		if len(outcome.Result.Limitations) != 0 {
			t.Fatalf("limitations = %v", outcome.Result.Limitations)
		}
	})

	t.Run("uncertain keeps finding and blocks approval", func(t *testing.T) {
		f1 := verificationFinding(2, "uncertain issue")
		uncertain := f1
		uncertain.VerificationStatus = review.VerificationStatusUncertain
		uncertain.Evidence = "material was insufficient to confirm"
		backend := &fakeBackend{
			id: "opencode",
			execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
				if callKind(request) == "verify" {
					return envelopeResult(output.Envelope{Verdict: "comment", Summary: "Uncertain.", Findings: []review.Finding{uncertain}}), nil
				}
				return envelopeResult(output.Envelope{Verdict: "changes_requested", Summary: "Candidate.", Findings: []review.Finding{f1}}), nil
			},
		}
		engine := verificationEngine(t, backend, verificationMaterial(), nil)
		outcome, err := engine.Run(context.Background(), sampleRequest(), stdRunOptions(review.VerificationModeStandard), nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(outcome.Result.Findings) != 1 || outcome.Result.Findings[0].VerificationStatus != review.VerificationStatusUncertain {
			t.Fatalf("findings = %+v", outcome.Result.Findings)
		}
		if outcome.Result.Verdict != review.VerdictChangesRequested || outcome.Result.Approved() {
			t.Fatalf("result = %+v", outcome.Result)
		}
	})
}

func TestIncompleteVerificationPreservesUnresolvedCandidates(t *testing.T) {
	cases := []struct {
		name     string
		verifier func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error)
		wantText string
		wantFind int
	}{
		{
			name: "backend failure",
			verifier: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				return review.ExecutionResult{}, errors.New("verification provider failed")
			},
			wantText: "Independent verification did not complete",
			wantFind: 1,
		},
		{
			name: "malformed response",
			verifier: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				return review.ExecutionResult{Status: review.StatusCompleted, Markdown: "```minao-review\n{\"verdict\":\n```"}, nil
			},
			wantText: "Independent verification did not complete",
			wantFind: 1,
		},
		{
			name: "missing decision",
			verifier: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				return envelopeResult(output.Envelope{Verdict: "comment", Summary: "No decisions.", Limitations: nil}), nil
			},
			wantText: "unresolved",
			wantFind: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f1 := verificationFinding(2, "candidate issue")
			backend := &fakeBackend{
				id: "opencode",
				execute: func(ctx context.Context, request review.ExecutionRequest, observer review.Observer) (review.ExecutionResult, error) {
					if callKind(request) == "verify" {
						return tc.verifier(ctx, request, observer)
					}
					return envelopeResult(output.Envelope{Verdict: "changes_requested", Summary: "Candidate.", Findings: []review.Finding{f1}}), nil
				},
			}
			engine := verificationEngine(t, backend, verificationMaterial(), nil)
			outcome, err := engine.Run(context.Background(), sampleRequest(), stdRunOptions(review.VerificationModeStandard), nil)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if len(outcome.Result.Findings) != tc.wantFind || outcome.Result.Findings[0].VerificationStatus != review.VerificationStatusUnverified {
				t.Fatalf("findings = %+v", outcome.Result.Findings)
			}
			if !strings.Contains(strings.Join(outcome.Result.Limitations, "\n"), tc.wantText) {
				t.Fatalf("limitations = %v, want %q", outcome.Result.Limitations, tc.wantText)
			}
			if outcome.Result.Verdict != review.VerdictChangesRequested || outcome.Result.Approved() {
				t.Fatalf("result = %+v", outcome.Result)
			}
			if backend.callCount() != 2 {
				t.Fatalf("calls = %d, want 2", backend.callCount())
			}
		})
	}
}

func TestVerificationRespectsCancellationAndBudgets(t *testing.T) {
	t.Run("parent cancellation stops verification immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		f1 := verificationFinding(2, "candidate issue")
		backend := &fakeBackend{
			id: "opencode",
			execute: func(execCtx context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
				if callKind(request) == "verify" {
					cancel()
					<-execCtx.Done()
					return review.ExecutionResult{}, execCtx.Err()
				}
				return envelopeResult(output.Envelope{Verdict: "changes_requested", Summary: "Candidate.", Findings: []review.Finding{f1}}), nil
			},
		}
		publisher := &fakePublisher{}
		engine := verificationEngine(t, backend, verificationMaterial(), publisher)
		outcome, err := engine.Run(ctx, sampleRequest(), RunOptions{
			ExplicitProvider: "deepseek",
			ExplicitModel:    "deepseek/deepseek-flash",
			VerificationMode: review.VerificationModeStandard,
			AuthorizePublish: true,
		}, nil)
		if err == nil || review.ErrorClassOf(err) != review.ClassCanceled {
			t.Fatalf("err = %v (class %s)", err, review.ErrorClassOf(err))
		}
		if outcome.Result.Status != review.StatusFailed || outcome.Result.Approved() {
			t.Fatalf("result = %+v", outcome.Result)
		}
		if backend.callCount() != 2 {
			t.Fatalf("calls = %d, want 2 (no further calls after cancel)", backend.callCount())
		}
		if len(outcome.Result.Attempts) != 2 || outcome.Result.Attempts[1].Status != review.StatusFailed {
			t.Fatalf("attempts = %+v", outcome.Result.Attempts)
		}
		if publisher.callCount() != 0 {
			t.Fatalf("canceled run published %d times", publisher.callCount())
		}
	})

	t.Run("step budget exhaustion skips verifier and preserves unverified finding", func(t *testing.T) {
		clock := newFakeClock()
		f1 := verificationFinding(2, "candidate issue")
		backend := &fakeBackend{
			id: "opencode",
			execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				clock.Advance(91 * time.Second)
				return envelopeResult(output.Envelope{Verdict: "changes_requested", Summary: "Candidate.", Findings: []review.Finding{f1}}), nil
			},
		}
		engine := verificationEngine(t, backend, verificationMaterial(), nil)
		engine.clock = clock
		outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
			ExplicitProvider: "deepseek",
			ExplicitModel:    "deepseek/deepseek-flash",
			VerificationMode: review.VerificationModeStandard,
			StepBudget:       StepBudgetReserve + MinimumAttemptBudget + 30*time.Second,
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if backend.callCount() != 1 {
			t.Fatalf("calls = %d, want 1 (no room for verifier)", backend.callCount())
		}
		if len(outcome.Result.Findings) != 1 || outcome.Result.Findings[0].VerificationStatus != review.VerificationStatusUnverified {
			t.Fatalf("findings = %+v", outcome.Result.Findings)
		}
		if !strings.Contains(strings.Join(outcome.Result.Limitations, "\n"), "budget") {
			t.Fatalf("limitations = %v", outcome.Result.Limitations)
		}
		if outcome.Result.Verdict != review.VerdictChangesRequested || outcome.Result.Approved() {
			t.Fatalf("result = %+v", outcome.Result)
		}
	})

	t.Run("logical total budget deadline during verification fails closed", func(t *testing.T) {
		clock := newFakeClock()
		reg := mustDefaultRegistry(t)
		profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
			Provider:           "deepseek",
			Model:              "deepseek/deepseek-flash",
			FallbackList:       []provider.FallbackEntry{},
			TotalBudgetSeconds: 100,
		})
		f1 := verificationFinding(2, "candidate issue")
		backend := &fakeBackend{
			id: "opencode",
			execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
				if callKind(request) == "verify" {
					clock.Advance(20 * time.Second)
					return envelopeResult(output.Envelope{Verdict: "comment", Summary: "Done."}), nil
				}
				clock.Advance(90 * time.Second)
				return envelopeResult(output.Envelope{Verdict: "changes_requested", Summary: "Candidate.", Findings: []review.Finding{f1}}), nil
			},
		}
		engine := mustEngine(t, Options{
			Registry:  reg,
			Discovery: okDiscovery(t),
			Source:    &fakeSource{context: verificationMaterial()},
			Backends:  map[string]review.Backend{"deepseek": backend},
			Profile:   &profile,
			Clock:     clock,
		})
		outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
			VerificationMode: review.VerificationModeStandard,
		}, nil)
		if err == nil || review.ErrorClassOf(err) != review.ClassTimeout {
			t.Fatalf("err = %v (class %s)", err, review.ErrorClassOf(err))
		}
		if outcome.Result.Status != review.StatusFailed || outcome.Result.Approved() {
			t.Fatalf("result = %+v", outcome.Result)
		}
		if backend.callCount() != 2 {
			t.Fatalf("calls = %d, want 2", backend.callCount())
		}
		if len(outcome.Result.Attempts) != 2 || !strings.Contains(outcome.Result.Attempts[1].Reason, "deadline") {
			t.Fatalf("attempts = %+v", outcome.Result.Attempts)
		}
	})
}

func TestDeepModeSpecialistsDeduplicateAndVerify(t *testing.T) {
	a := verificationFinding(2, "nil map write in handler")
	a2 := verificationFinding(2, "nil map write in handler path")
	c := verificationFinding(3, "secret leaked in error log")
	verifiedA := a
	verifiedA.VerificationStatus = review.VerificationStatusVerified
	verifiedA.Evidence = "verifier confirmed nil map write"
	verifiedC := c
	verifiedC.VerificationStatus = review.VerificationStatusVerified
	verifiedC.Evidence = "verifier confirmed secret log"

	var verifyRequest review.ExecutionRequest
	var kinds []string
	backend := &fakeBackend{
		id: "opencode",
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			kind := callKind(request)
			kinds = append(kinds, kind)
			switch kind {
			case "specialist:correctness":
				return envelopeResult(output.Envelope{Verdict: "changes_requested", Summary: "Correctness summary.", Findings: []review.Finding{a}}), nil
			case "specialist:security":
				return envelopeResult(output.Envelope{Verdict: "changes_requested", Summary: "Security summary.", Findings: []review.Finding{a2, c}}), nil
			case "specialist:tests-regressions":
				return envelopeResult(output.Envelope{Verdict: "pass", Summary: "Tests summary."}), nil
			case "verify":
				verifyRequest = request
				return envelopeResult(output.Envelope{Verdict: "comment", Summary: "Verified.", Findings: []review.Finding{verifiedA, verifiedC}}), nil
			default:
				t.Fatalf("unexpected call kind %q", kind)
				return review.ExecutionResult{}, nil
			}
		},
	}
	publisher := &fakePublisher{}
	engine := verificationEngine(t, backend, verificationMaterial(), publisher)
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek",
		ExplicitModel:    "deepseek/deepseek-flash",
		VerificationMode: review.VerificationModeDeep,
		AuthorizePublish: true,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	wantKinds := []string{"specialist:correctness", "specialist:security", "specialist:tests-regressions", "verify"}
	if len(kinds) != len(wantKinds) {
		t.Fatalf("kinds = %v, want %v", kinds, wantKinds)
	}
	for i := range wantKinds {
		if kinds[i] != wantKinds[i] {
			t.Fatalf("kinds = %v, want %v", kinds, wantKinds)
		}
	}
	var candidatePayload string
	for _, block := range verifyRequest.Context.Text {
		if block.Label == "verification:candidates" {
			candidatePayload = block.Text
		}
	}
	var candidates []map[string]any
	if err := json.Unmarshal([]byte(candidatePayload), &candidates); err != nil {
		t.Fatalf("candidate payload invalid: %v\n%s", err, candidatePayload)
	}
	if len(candidates) != 2 {
		t.Fatalf("deduplicated candidates = %d, want 2: %s", len(candidates), candidatePayload)
	}
	if len(outcome.Result.Findings) != 2 {
		t.Fatalf("final findings = %+v", outcome.Result.Findings)
	}
	for _, finding := range outcome.Result.Findings {
		if finding.VerificationStatus != review.VerificationStatusVerified {
			t.Fatalf("finding not verified: %+v", finding)
		}
	}
	if !strings.Contains(outcome.Result.Summary, "Correctness summary.") ||
		!strings.Contains(outcome.Result.Summary, "Security summary.") ||
		!strings.Contains(outcome.Result.Summary, "Tests summary.") {
		t.Fatalf("summary = %q", outcome.Result.Summary)
	}
	if outcome.Result.Verdict != review.VerdictChangesRequested {
		t.Fatalf("verdict = %q", outcome.Result.Verdict)
	}
	if len(outcome.Result.Attempts) != 4 {
		t.Fatalf("attempts = %d, want 4: %+v", len(outcome.Result.Attempts), outcome.Result.Attempts)
	}
	if publisher.callCount() != 1 {
		t.Fatalf("publisher calls = %d, want 1", publisher.callCount())
	}
}

func TestDeepModeIncompleteSpecialistCoveragePreventsApproval(t *testing.T) {
	backend := &fakeBackend{
		id: "opencode",
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			switch callKind(request) {
			case "specialist:correctness":
				return envelopeResult(output.Envelope{Verdict: "pass", Summary: "Correctness clean."}), nil
			case "specialist:security":
				return review.ExecutionResult{}, errors.New("security specialist failed")
			case "specialist:tests-regressions":
				return envelopeResult(output.Envelope{Verdict: "pass", Summary: "Tests clean."}), nil
			default:
				t.Fatalf("unexpected call kind %q", callKind(request))
				return review.ExecutionResult{}, nil
			}
		},
	}
	engine := verificationEngine(t, backend, verificationMaterial(), nil)
	outcome, err := engine.Run(context.Background(), sampleRequest(), stdRunOptions(review.VerificationModeDeep), nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if backend.callCount() != 3 {
		t.Fatalf("calls = %d, want 3 (no verifier call without candidates)", backend.callCount())
	}
	if !strings.Contains(strings.Join(outcome.Result.Limitations, "\n"), `Deep specialist review (security) did not complete`) {
		t.Fatalf("limitations = %v", outcome.Result.Limitations)
	}
	if outcome.Result.Verdict != review.VerdictComment || outcome.Result.Approved() {
		t.Fatalf("result = %+v", outcome.Result)
	}
}

func TestVerificationUsesReadOnlyResolverForAutofix(t *testing.T) {
	workspace := t.TempDir()
	material := verificationMaterial()
	material.Workspace = workspace
	grant := policyGrantForTest()
	f1 := verificationFinding(2, "candidate issue")
	verified := f1
	verified.VerificationStatus = review.VerificationStatusVerified
	verified.Evidence = "read-only verifier confirmed"

	writable := &fakeBackend{
		id:   "opencode",
		caps: review.Capabilities{ReadOnly: false, NetworkAccess: true, MaxInputBytes: 1 << 20, MaxTimeoutSeconds: 1200},
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			if callKind(request) == "verify" {
				t.Fatal("writable backend received verification call")
			}
			return envelopeResult(output.Envelope{Verdict: "changes_requested", Summary: "Candidate.", Findings: []review.Finding{f1}}), nil
		},
	}
	readOnly := &fakeBackend{
		id: "opencode",
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			if callKind(request) != "verify" {
				t.Fatalf("read-only backend received non-verification call %q", callKind(request))
			}
			return envelopeResult(output.Envelope{Verdict: "comment", Summary: "Verified.", Findings: []review.Finding{verified}}), nil
		},
	}
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: okDiscovery(t),
		Source:    &fakeSource{context: material},
		BackendFor: func(provider.ResolvedProvider, string) (review.Backend, error) {
			return writable, nil
		},
		BackendForReadOnly: func(provider.ResolvedProvider, string) (review.Backend, error) {
			return readOnly, nil
		},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek",
		ExplicitModel:    "deepseek/deepseek-flash",
		VerificationMode: review.VerificationModeStandard,
		AutoFix:          true,
		FixAuthorized:    true,
		FixGrant:         grant,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if writable.callCount() != 1 || readOnly.callCount() != 1 {
		t.Fatalf("writable=%d readOnly=%d, want 1/1", writable.callCount(), readOnly.callCount())
	}
	if len(outcome.Result.Findings) != 1 || outcome.Result.Findings[0].VerificationStatus != review.VerificationStatusVerified {
		t.Fatalf("findings = %+v", outcome.Result.Findings)
	}

	// Without a separate read-only resolver, autofix verification refuses to
	// call the writable backend and preserves the unresolved candidate.
	noReadOnly := &fakeBackend{
		id:   "opencode",
		caps: readableWritableCaps(),
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			return envelopeResult(output.Envelope{Verdict: "changes_requested", Summary: "Candidate.", Findings: []review.Finding{f1}}), nil
		},
	}
	engine = mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: okDiscovery(t),
		Source:    &fakeSource{context: material},
		BackendFor: func(provider.ResolvedProvider, string) (review.Backend, error) {
			return noReadOnly, nil
		},
	})
	outcome, err = engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek",
		ExplicitModel:    "deepseek/deepseek-flash",
		VerificationMode: review.VerificationModeStandard,
		AutoFix:          true,
		FixAuthorized:    true,
		FixGrant:         grant,
	}, nil)
	if err != nil {
		t.Fatalf("Run without read-only resolver: %v", err)
	}
	if noReadOnly.callCount() != 1 {
		t.Fatalf("writable backend calls = %d, want 1", noReadOnly.callCount())
	}
	if len(outcome.Result.Findings) != 1 || outcome.Result.Findings[0].VerificationStatus != review.VerificationStatusUnverified {
		t.Fatalf("findings = %+v", outcome.Result.Findings)
	}
	if !strings.Contains(strings.Join(outcome.Result.Limitations, "\n"), "read-only") {
		t.Fatalf("limitations = %v", outcome.Result.Limitations)
	}
}

func readableWritableCaps() review.Capabilities {
	return review.Capabilities{ReadOnly: false, NetworkAccess: true, MaxInputBytes: 1 << 20, MaxTimeoutSeconds: 1200}
}

func policyGrantForTest() policy.FixGrant {
	return policy.FixGrant{AllowFix: true, HeadRef: "feat/fix", BaseRef: "main", HeadOID: testHeadSHA}
}

func TestActionResumeRunsIndependentVerificationReadOnlyAndPublishesOnce(t *testing.T) {
	finding := verificationFinding(2, "candidate issue")
	verified := finding
	verified.VerificationStatus = review.VerificationStatusVerified
	verified.Evidence = "read-only post-action verifier confirmed"
	var preparedReq review.ExecutionRequest
	bridge := &ActionBridge{
		Prepare: func(_ context.Context, request review.ExecutionRequest) (PreparedAction, error) {
			preparedReq = request
			return &fakePrep{}, nil
		},
		Resume: func(context.Context, review.ExecutionRequest, PreparedAction, ActionCompletion) (review.ExecutionResult, error) {
			return envelopeResult(output.Envelope{Verdict: "comment", Summary: "Action candidate.", Findings: []review.Finding{finding}}), nil
		},
	}
	writable := &fakeBackend{id: "opencode"}
	readOnly := &fakeBackend{
		id: "opencode",
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			if callKind(request) != "verify" {
				t.Fatalf("read-only backend received %q", callKind(request))
			}
			return envelopeResult(output.Envelope{Verdict: "comment", Summary: "Verified.", Findings: []review.Finding{verified}}), nil
		},
	}
	publisher := &fakePublisher{}
	eng := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: okDiscovery(t),
		Source:    &fakeSource{context: verificationMaterial()},
		BackendFor: func(provider.ResolvedProvider, string) (review.Backend, error) {
			return writable, nil
		},
		BackendForReadOnly: func(provider.ResolvedProvider, string) (review.Backend, error) {
			return readOnly, nil
		},
		Action:    bridge,
		Publisher: publisher,
	})
	inv, err := eng.PrepareAction(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek",
		ExplicitModel:    "deepseek/deepseek-flash",
		VerificationMode: review.VerificationModeStandard,
		AuthorizePublish: true,
	}, nil)
	if err != nil {
		t.Fatalf("PrepareAction: %v", err)
	}
	defer inv.Close()
	if !strings.Contains(preparedReq.Instructions, "Finding Verification Mode: standard") {
		t.Fatalf("action prompt missing standard guidance: %q", preparedReq.Instructions)
	}
	outcome, err := eng.ResumeAction(context.Background(), inv, ActionCompletion{ExitCode: 0}, nil)
	if err != nil {
		t.Fatalf("ResumeAction: %v", err)
	}
	if writable.callCount() != 0 {
		t.Fatalf("writable backend called %d times", writable.callCount())
	}
	if readOnly.callCount() != 1 {
		t.Fatalf("read-only verifier calls = %d, want 1", readOnly.callCount())
	}
	if outcome.Result.VerificationMode != review.VerificationModeStandard ||
		len(outcome.Result.Findings) != 1 ||
		outcome.Result.Findings[0].VerificationStatus != review.VerificationStatusVerified {
		t.Fatalf("result = %+v", outcome.Result)
	}
	if len(outcome.Result.Attempts) != 2 {
		t.Fatalf("attempts = %d, want 2: %+v", len(outcome.Result.Attempts), outcome.Result.Attempts)
	}
	if publisher.callCount() != 1 {
		t.Fatalf("publisher calls = %d, want 1", publisher.callCount())
	}
}

func TestStandardModeVerifierCandidateIDsPreventMisattribution(t *testing.T) {
	f1 := verificationFinding(2, "nil map write in handler")
	f2 := verificationFinding(2, "secret leaked in error log")
	verifiedF2 := f2
	verifiedF2.CandidateID = "candidate-1"
	verifiedF2.VerificationStatus = review.VerificationStatusVerified
	verifiedF2.Evidence = "verifier confirmed secret leak"
	refutedF1 := f1
	refutedF1.CandidateID = "candidate-0"
	refutedF1.VerificationStatus = review.VerificationStatusRefuted
	refutedF1.Evidence = "handler guards nil map"
	backend := &fakeBackend{
		id: "opencode",
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			if callKind(request) == "verify" {
				// Reordered outputs rely on candidate_id identity, not position.
				return envelopeResult(output.Envelope{Verdict: "comment", Summary: "Verified.", Findings: []review.Finding{verifiedF2, refutedF1}}), nil
			}
			return envelopeResult(output.Envelope{Verdict: "changes_requested", Summary: "Candidates.", Findings: []review.Finding{f1, f2}}), nil
		},
	}
	engine := verificationEngine(t, backend, verificationMaterial(), nil)
	outcome, err := engine.Run(context.Background(), sampleRequest(), stdRunOptions(review.VerificationModeStandard), nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(outcome.Result.Findings) != 1 {
		t.Fatalf("findings = %+v", outcome.Result.Findings)
	}
	final := outcome.Result.Findings[0]
	if final.Description != f2.Description || final.VerificationStatus != review.VerificationStatusVerified || final.CandidateID != "" {
		t.Fatalf("misattributed final finding = %+v", final)
	}
	if strings.Contains(strings.Join(outcome.Result.Limitations, "\n"), "unresolved") {
		t.Fatalf("unexpected unresolved limitation: %v", outcome.Result.Limitations)
	}
}

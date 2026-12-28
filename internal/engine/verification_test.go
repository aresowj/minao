package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

const verificationPath = "internal/widget/widget.go"

func verificationMaterial() review.ReviewContext {
	lines := make([]string, 0, 40)
	for i := 1; i <= 40; i++ {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	return review.ReviewContext{
		Text: []review.LabeledText{
			{Label: verificationPath, Text: strings.Join(lines, "\n") + "\n"},
			{Label: "pr:previous-review", Text: "`" + verificationPath + "`"},
		},
	}
}

func verificationFinding(line int, severity review.Severity, description string) review.Finding {
	return review.Finding{
		Severity:       severity,
		Location:       review.Location{Path: verificationPath, StartLine: line, EndLine: line},
		Description:    description,
		Recommendation: "add a guard",
	}
}

func structuredResult(verdict review.Verdict, summary string, findings []review.Finding, limitations []string, previous []review.PreviousFinding) review.ExecutionResult {
	return review.ExecutionResult{
		Status:           review.StatusCompleted,
		ResponseFormat:   review.ResponseFormatStructured,
		Verdict:          verdict,
		Summary:          summary,
		Findings:         findings,
		PreviousFindings: previous,
		Limitations:      limitations,
	}
}

func isVerificationRequest(request review.ExecutionRequest) bool {
	return strings.Contains(request.Instructions, "## Independent Verification Task")
}

func testVerificationEngine(t *testing.T, backend review.Backend, opts Options) *Engine {
	t.Helper()
	if opts.Registry == nil {
		opts.Registry = mustDefaultRegistry(t)
	}
	if opts.Discovery == nil {
		opts.Discovery = okDiscovery(t)
	}
	if opts.Source == nil {
		opts.Source = &fakeSource{context: verificationMaterial()}
	}
	if opts.Backends == nil {
		opts.Backends = map[string]review.Backend{"deepseek": backend}
	}
	return mustEngine(t, opts)
}

func verificationRunOptions(enable bool) RunOptions {
	return RunOptions{
		ExplicitProvider: "deepseek",
		ExplicitModel:    "deepseek/deepseek-flash",
		VerifyFindings:   enable,
	}
}

func TestVerificationDefaultKeepsOneCall(t *testing.T) {
	backend := &fakeBackend{
		id: "opencode",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return structuredResult(review.VerdictChangesRequested, "Issue.", []review.Finding{
				verificationFinding(2, review.SeverityHigh, "nil map write"),
			}, nil, nil), nil
		},
	}
	engine := testVerificationEngine(t, backend, Options{})
	outcome, err := engine.Run(context.Background(), sampleRequest(), verificationRunOptions(false), nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if backend.callCount() != 1 || len(outcome.Result.Attempts) != 1 {
		t.Fatalf("calls=%d attempts=%d, want 1/1", backend.callCount(), len(outcome.Result.Attempts))
	}
	if len(outcome.Result.Findings) != 1 || outcome.Result.Verdict != review.VerdictChangesRequested {
		t.Fatalf("result = %+v", outcome.Result)
	}
	if isVerificationRequest(backend.captured()[0]) {
		t.Fatal("default prompt unexpectedly requested verification")
	}
}

func TestVerificationOptInRefutesWithCounterevidenceAndPreservesPrevious(t *testing.T) {
	previous := []review.PreviousFinding{{
		Severity:    review.SeverityMedium,
		Location:    review.Location{Path: verificationPath, StartLine: 1, EndLine: 1},
		Description: "previous issue",
		Status:      review.PreviousFindingAddressed,
		Evidence:    "fixed",
	}}
	mainFindings := []review.Finding{
		verificationFinding(2, review.SeverityHigh, "nil map write"),
		verificationFinding(3, review.SeverityLow, "style note"),
	}
	backend := &fakeBackend{
		id: "opencode",
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			if isVerificationRequest(request) {
				return structuredResult(review.VerdictComment, "Refuted.", nil,
					[]string{"Refuted candidate 1: a focused test covers this path"}, nil), nil
			}
			return structuredResult(review.VerdictComment, "Issues.", mainFindings, nil, previous), nil
		},
	}
	engine := testVerificationEngine(t, backend, Options{})
	outcome, err := engine.Run(context.Background(), sampleRequest(), verificationRunOptions(true), nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if backend.callCount() != 2 || len(outcome.Result.Attempts) != 2 {
		t.Fatalf("calls=%d attempts=%d, want 2/2", backend.callCount(), len(outcome.Result.Attempts))
	}
	requests := backend.captured()
	if !isVerificationRequest(requests[1]) || requests[1].RequestID != sampleRequest().ID+"-verify" {
		t.Fatalf("verification request = id %q", requests[1].RequestID)
	}
	candidatesFound := false
	for _, block := range requests[1].Context.Text {
		if block.Label == "verification:candidates" && strings.Contains(block.Text, `"candidate": 1`) {
			candidatesFound = true
		}
	}
	if !candidatesFound {
		t.Fatalf("verification request missing candidate payload: %+v", requests[1].Context.Text)
	}
	if len(outcome.Result.Findings) != 1 || outcome.Result.Findings[0].Description != "style note" {
		t.Fatalf("findings = %+v", outcome.Result.Findings)
	}
	if len(outcome.Result.PreviousFindings) != 1 || outcome.Result.PreviousFindings[0].Status != review.PreviousFindingAddressed {
		t.Fatalf("previous findings = %+v", outcome.Result.PreviousFindings)
	}
	for _, limitation := range outcome.Result.Limitations {
		if strings.Contains(limitation, "Refuted candidate") {
			t.Fatalf("internal refutation leaked into limitations: %q", limitation)
		}
	}
}

func TestVerificationOptInVerifiesKeptCandidateAndAttemptCounts(t *testing.T) {
	finding := verificationFinding(2, review.SeverityHigh, "nil map write")
	backend := &fakeBackend{
		id: "opencode",
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			if isVerificationRequest(request) {
				return structuredResult(review.VerdictComment, "Confirmed.", []review.Finding{finding}, nil, nil), nil
			}
			return structuredResult(review.VerdictChangesRequested, "Issue.", []review.Finding{finding}, nil, nil), nil
		},
	}
	engine := testVerificationEngine(t, backend, Options{})
	outcome, err := engine.Run(context.Background(), sampleRequest(), verificationRunOptions(true), nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if backend.callCount() != 2 || len(outcome.Result.Attempts) != 2 {
		t.Fatalf("calls=%d attempts=%d", backend.callCount(), len(outcome.Result.Attempts))
	}
	if outcome.Result.Attempts[1].Status != review.StatusCompleted || len(outcome.Result.Findings) != 1 {
		t.Fatalf("attempts=%+v findings=%+v", outcome.Result.Attempts, outcome.Result.Findings)
	}
}

func TestVerificationSkipsCallWhenNoSignificantFindings(t *testing.T) {
	backend := &fakeBackend{
		id: "opencode",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return structuredResult(review.VerdictComment, "Minor.", []review.Finding{
				verificationFinding(2, review.SeverityLow, "style note"),
			}, nil, nil), nil
		},
	}
	engine := testVerificationEngine(t, backend, Options{})
	outcome, err := engine.Run(context.Background(), sampleRequest(), verificationRunOptions(true), nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if backend.callCount() != 1 || len(outcome.Result.Attempts) != 1 || len(outcome.Result.Findings) != 1 {
		t.Fatalf("calls=%d attempts=%d findings=%+v", backend.callCount(), len(outcome.Result.Attempts), outcome.Result.Findings)
	}
}

func TestVerificationFailsClosedOnIncompleteVerification(t *testing.T) {
	mainFinding := verificationFinding(2, review.SeverityHigh, "nil map write")
	cases := map[string]func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error){
		"call error": func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{}, errors.New("verification backend failed")
		},
		"malformed response": func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{Status: review.StatusCompleted, Markdown: "not a structured review"}, nil
		},
		"missing decision": func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return structuredResult(review.VerdictComment, "Done.", nil, nil, nil), nil
		},
		"extra limitation": func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return structuredResult(review.VerdictComment, "Done.", []review.Finding{mainFinding},
				[]string{"could not inspect a file"}, nil), nil
		},
	}
	for name, verifyResponse := range cases {
		t.Run(name, func(t *testing.T) {
			backend := &fakeBackend{
				id: "opencode",
				execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
					if isVerificationRequest(request) {
						return verifyResponse(context.Background(), request, nil)
					}
					return structuredResult(review.VerdictComment, "Issue.", []review.Finding{mainFinding}, nil, nil), nil
				},
			}
			engine := testVerificationEngine(t, backend, Options{})
			outcome, err := engine.Run(context.Background(), sampleRequest(), verificationRunOptions(true), nil)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if backend.callCount() != 2 || len(outcome.Result.Attempts) != 2 {
				t.Fatalf("calls=%d attempts=%d", backend.callCount(), len(outcome.Result.Attempts))
			}
			if outcome.Result.Attempts[1].Status != review.StatusFailed {
				t.Fatalf("verification attempt = %+v", outcome.Result.Attempts[1])
			}
			if len(outcome.Result.Findings) != 1 || outcome.Result.Findings[0].Description != mainFinding.Description {
				t.Fatalf("findings were dropped or changed: %+v", outcome.Result.Findings)
			}
			foundLimitation := false
			for _, limitation := range outcome.Result.Limitations {
				if strings.Contains(limitation, "Independent verification did not complete") {
					foundLimitation = true
				}
			}
			if !foundLimitation || outcome.Result.Approved() {
				t.Fatalf("result not fail-closed: %+v", outcome.Result)
			}
		})
	}
}

func TestVerificationBoundsCandidates(t *testing.T) {
	mainFindings := make([]review.Finding, 0, 17)
	for i := 1; i <= 17; i++ {
		mainFindings = append(mainFindings, verificationFinding(i, review.SeverityHigh, fmt.Sprintf("issue %d", i)))
	}
	backend := &fakeBackend{
		id: "opencode",
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			if isVerificationRequest(request) {
				return structuredResult(review.VerdictComment, "Verified.", mainFindings[:16], nil, nil), nil
			}
			return structuredResult(review.VerdictChangesRequested, "Many issues.", mainFindings, nil, nil), nil
		},
	}
	engine := testVerificationEngine(t, backend, Options{})
	outcome, err := engine.Run(context.Background(), sampleRequest(), verificationRunOptions(true), nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if backend.callCount() != 2 || len(outcome.Result.Findings) != 17 {
		t.Fatalf("calls=%d findings=%d", backend.callCount(), len(outcome.Result.Findings))
	}
	foundLimit := false
	for _, limitation := range outcome.Result.Limitations {
		if strings.Contains(limitation, "beyond the 16-candidate limit") {
			foundLimit = true
		}
	}
	if !foundLimit {
		t.Fatalf("limitations = %+v", outcome.Result.Limitations)
	}
}

func TestVerificationRefutingOnlyBlockingFindingClearsStaleVerdict(t *testing.T) {
	mainFinding := verificationFinding(2, review.SeverityHigh, "nil map write")
	backend := &fakeBackend{
		id: "opencode",
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			if isVerificationRequest(request) {
				return structuredResult(review.VerdictComment, "Verified as false positive.", nil,
					[]string{"Refuted candidate 1: callers always initialize the map"}, nil), nil
			}
			return structuredResult(review.VerdictChangesRequested, "Blocking issue.", []review.Finding{mainFinding}, nil, nil), nil
		},
	}
	engine := testVerificationEngine(t, backend, Options{})
	outcome, err := engine.Run(context.Background(), sampleRequest(), verificationRunOptions(true), nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if outcome.Result.Verdict == review.VerdictChangesRequested || len(outcome.Result.Findings) != 0 {
		t.Fatalf("stale blocking result: %+v", outcome.Result)
	}
	if outcome.Result.Summary != "Verified as false positive." {
		t.Fatalf("summary was not updated from verifier result: %q", outcome.Result.Summary)
	}
}

func TestVerificationRequiresReadOnlyBackendAndSeparateAutoFixResolver(t *testing.T) {
	primary := &fakeBackend{
		id: "opencode",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return structuredResult(review.VerdictComment, "Issue.", []review.Finding{
				verificationFinding(2, review.SeverityHigh, "nil map write"),
			}, nil, nil), nil
		},
	}
	nonReadOnlyCalls := 0
	engine := testVerificationEngine(t, primary, Options{
		BackendForReadOnly: func(_ provider.ResolvedProvider, _ string) (review.Backend, error) {
			nonReadOnlyCalls++
			return &fakeBackend{
				id:   "opencode",
				caps: review.Capabilities{ReadOnly: false, MaxInputBytes: 1 << 20, MaxTimeoutSeconds: 1200},
				execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
					return structuredResult(review.VerdictComment, "Unexpected.", nil, nil, nil), nil
				},
			}, nil
		},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), verificationRunOptions(true), nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if primary.callCount() != 1 || nonReadOnlyCalls != 1 {
		t.Fatalf("primary calls=%d read-only resolver calls=%d", primary.callCount(), nonReadOnlyCalls)
	}
	if len(outcome.Result.Findings) != 1 {
		t.Fatalf("findings were dropped: %+v", outcome.Result.Findings)
	}
	found := false
	for _, limitation := range outcome.Result.Limitations {
		if strings.Contains(limitation, "read-only") {
			found = true
		}
	}
	if !found {
		t.Fatalf("limitations = %+v", outcome.Result.Limitations)
	}

	missing := &Engine{registry: mustDefaultRegistry(t)}
	_, routeErr := missing.verificationRoute(verificationState{
		opts: RunOptions{AutoFix: true},
		route: RoutePlan{
			Selection: provider.Selection{Provider: "deepseek"},
			Model:     review.Model{Provider: "deepseek", ID: "deepseek/deepseek-flash"},
		},
	})
	if routeErr == nil || !strings.Contains(routeErr.Error(), "separate read-only backend resolver") {
		t.Fatalf("verificationRoute auto-fix error = %v", routeErr)
	}
}

func TestVerificationActionResumeUsesReadOnlyBackend(t *testing.T) {
	verifyBackend := &fakeBackend{
		id: "opencode",
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			if !isVerificationRequest(request) {
				t.Fatal("action resume verification call had wrong prompt")
			}
			return structuredResult(review.VerdictComment, "Refuted.", nil,
				[]string{"Refuted candidate 1: contradicting test"}, nil), nil
		},
	}
	actionBackend := &fakeBackend{
		id: "claude",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			t.Fatal("action primary backend Execute must not run")
			return review.ExecutionResult{}, nil
		},
	}
	bridge := &ActionBridge{
		Prepare: func(ctx context.Context, request review.ExecutionRequest) (PreparedAction, error) {
			return &fakePrep{}, nil
		},
		Resume: func(ctx context.Context, request review.ExecutionRequest, _ PreparedAction, completion ActionCompletion) (review.ExecutionResult, error) {
			return structuredResult(review.VerdictComment, "Issue.", []review.Finding{
				verificationFinding(2, review.SeverityHigh, "nil map write"),
			}, nil, nil), nil
		},
	}
	engine := testVerificationEngine(t, actionBackend, Options{
		Backends: map[string]review.Backend{"deepseek": actionBackend, "opencode": verifyBackend},
		Action:   bridge,
		BackendForReadOnly: func(provider.ResolvedProvider, string) (review.Backend, error) {
			return verifyBackend, nil
		},
	})
	inv, err := engine.PrepareAction(context.Background(), sampleRequest(), verificationRunOptions(true), nil)
	if err != nil {
		t.Fatalf("PrepareAction: %v", err)
	}
	outcome, err := engine.ResumeAction(context.Background(), inv, ActionCompletion{ExitCode: 0}, nil)
	if err != nil {
		t.Fatalf("ResumeAction: %v", err)
	}
	if verifyBackend.callCount() != 1 || len(outcome.Result.Attempts) != 2 {
		t.Fatalf("verify calls=%d attempts=%d", verifyBackend.callCount(), len(outcome.Result.Attempts))
	}
	if len(outcome.Result.Findings) != 0 {
		t.Fatalf("refuted finding was not removed: %+v", outcome.Result.Findings)
	}
}

func TestVerificationUsesProfileOptInUnlessRunOverrides(t *testing.T) {
	enabled := true
	profile := provider.ResolvedProfile{
		Provider:       "deepseek",
		Model:          "deepseek/deepseek-flash",
		VerifyFindings: &enabled,
	}
	mainFinding := verificationFinding(2, review.SeverityHigh, "nil map write")
	backend := &fakeBackend{
		id: "opencode",
		execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
			if isVerificationRequest(request) {
				return structuredResult(review.VerdictComment, "Refuted.", nil,
					[]string{"Refuted candidate 1: test covers it"}, nil), nil
			}
			return structuredResult(review.VerdictChangesRequested, "Issue.", []review.Finding{mainFinding}, nil, nil), nil
		},
	}
	engine := testVerificationEngine(t, backend, Options{Profile: &profile})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		Profile: &profile,
	}, nil)
	if err != nil {
		t.Fatalf("Run profile opt-in: %v", err)
	}
	if backend.callCount() != 2 || len(outcome.Result.Findings) != 0 {
		t.Fatalf("profile opt-in calls=%d findings=%+v", backend.callCount(), outcome.Result.Findings)
	}
	if outcome.Result.Verdict == review.VerdictChangesRequested {
		t.Fatalf("refuted primary finding kept stale blocking verdict: %+v", outcome.Result)
	}

	// An explicit run-level false disables the profile opt-in.
	backend2 := &fakeBackend{
		id: "opencode",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return structuredResult(review.VerdictChangesRequested, "Issue.", []review.Finding{mainFinding}, nil, nil), nil
		},
	}
	engine2 := testVerificationEngine(t, backend2, Options{Profile: &profile})
	_, err = engine2.Run(context.Background(), sampleRequest(), RunOptions{
		Profile:           &profile,
		VerifyFindings:    false,
		VerifyFindingsSet: true,
	}, nil)
	if err != nil {
		t.Fatalf("Run explicit disable: %v", err)
	}
	if backend2.callCount() != 1 {
		t.Fatalf("explicit disable calls = %d, want 1", backend2.callCount())
	}
}

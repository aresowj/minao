package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aresowj/minao/internal/prompt"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func resolvedTestProfile(t *testing.T, reg *provider.Registry, raw provider.ReviewProfile) provider.ResolvedProfile {
	t.Helper()
	profile, err := provider.ResolveProfile(reg, raw)
	if err != nil {
		t.Fatalf("ResolveProfile: %v", err)
	}
	return profile
}

func TestEngineOptionsProfileIsImmutableValidatedAndRouted(t *testing.T) {
	reg := mustDefaultRegistry(t)
	profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
		Provider: "openrouter",
		Model:    "openrouter/deepseek/deepseek-v4.1-flash",
		Effort:   "high",
		FallbackList: []provider.FallbackEntry{
			{Provider: "deepseek", Model: "deepseek/deepseek-flash"},
		},
		Focus:                 "profile focus",
		Criteria:              "profile criteria",
		MaxAttempts:           2,
		AttemptTimeoutSeconds: 45,
		TotalBudgetSeconds:    600,
	})
	engine := mustEngine(t, Options{
		Registry:    reg,
		Discovery:   okDiscovery(t),
		Source:      &fakeSource{context: sampleContext()},
		Backends:    map[string]review.Backend{"openrouter": &fakeBackend{id: "opencode"}, "deepseek": &fakeBackend{id: "opencode"}},
		Profile:     &profile,
		ProfileName: "security",
	})

	// Mutating the caller's profile after New must not change routing.
	profile.FallbackList[0].Provider = "deepseek-broken"
	profile.FallbackList[0].Model = "broken-model"

	primary, err := engine.PlanRoute(context.Background(), RouteInput{RequireAuth: true})
	if err != nil {
		t.Fatalf("PlanRoute primary: %v", err)
	}
	if primary.Selection.Provider != "openrouter" || primary.Selection.Model != "openrouter/deepseek/deepseek-v4.1-flash" ||
		primary.Selection.Effort != "high" || primary.Selection.Source != "profile" || primary.TimeoutSeconds != 45 {
		t.Fatalf("primary route = %+v", primary)
	}

	explicit, err := engine.PlanRoute(context.Background(), RouteInput{
		ExplicitProvider: "deepseek",
		ExplicitModel:    "deepseek/deepseek-flash",
		RequireAuth:      true,
	})
	if err != nil {
		t.Fatalf("explicit PlanRoute: %v", err)
	}
	if explicit.Selection.Provider != "deepseek" || explicit.Selection.Source != "explicit" ||
		explicit.Selection.Effort != "high" || explicit.TimeoutSeconds != 45 {
		t.Fatalf("explicit route = %+v", explicit)
	}

	next, err := engine.NextRoute(context.Background(), RouteInput{
		Excludes:    []string{routeKey("openrouter", "openrouter/deepseek/deepseek-v4.1-flash")},
		RequireAuth: true,
	})
	if err != nil {
		t.Fatalf("NextRoute: %v", err)
	}
	if next.Selection.Provider != "deepseek" || next.Selection.Model != "deepseek/deepseek-flash" {
		t.Fatalf("next route = %+v", next)
	}

	defaults := engine.Defaults()
	if defaults.Profile == nil || defaults.ProfileName != "security" {
		t.Fatalf("defaults profile = %+v name=%q", defaults.Profile, defaults.ProfileName)
	}
	defaults.Profile.Provider = "deepseek"
	defaults.Profile.FallbackList[0].Provider = "mutated"
	again, err := engine.PlanRoute(context.Background(), RouteInput{RequireAuth: true})
	if err != nil || again.Selection.Provider != "openrouter" {
		t.Fatalf("Defaults mutation changed engine route: %+v, %v", again, err)
	}

	_, err = New(Options{Registry: reg, Profile: &provider.ResolvedProfile{Provider: "missing-provider"}})
	if err == nil || review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("unknown profile provider err = %v (class %s)", err, review.ErrorClassOf(err))
	}
	bad := resolvedTestProfile(t, reg, provider.ReviewProfile{
		Provider: "deepseek",
		Model:    "deepseek/deepseek-flash",
	})
	bad.Provider = "missing-provider"
	if _, err := engine.Run(context.Background(), sampleRequest(), RunOptions{Profile: &bad}, nil); err == nil ||
		review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("unknown run profile err = %v (class %s)", err, review.ErrorClassOf(err))
	}
}

func TestEngineProfileAuthAndCapabilityFailuresAreNotAccepted(t *testing.T) {
	reg := mustDefaultRegistry(t)
	profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
		Provider:     "deepseek",
		Model:        "deepseek/deepseek-flash",
		FallbackList: []provider.FallbackEntry{},
	})
	backend := &fakeBackend{id: "opencode"}
	engine := mustEngine(t, Options{
		Registry:  reg,
		Discovery: noAuthDiscovery(t),
		Source:    &fakeSource{context: sampleContext()},
		Backends:  map[string]review.Backend{"deepseek": backend},
		Profile:   &profile,
	})
	if _, err := engine.Run(context.Background(), sampleRequest(), RunOptions{}, nil); err == nil ||
		review.ErrorClassOf(err) != review.ClassUnavailable {
		t.Fatalf("auth failure err = %v (class %s)", err, review.ErrorClassOf(err))
	}
	if backend.callCount() != 0 {
		t.Fatalf("auth failure executed backend %d times", backend.callCount())
	}

	attached := sampleContext()
	attached.Attachments = []review.Attachment{{Name: "image", MediaType: "image/png", Path: "/unused", SizeBytes: 10}}
	engine = mustEngine(t, Options{
		Registry:  reg,
		Discovery: okDiscovery(t),
		Source:    &fakeSource{context: attached},
		Backends:  map[string]review.Backend{"deepseek": backend},
		Profile:   &profile,
		ModelCapabilities: func(context.Context, provider.Selection, string) (ModelCapability, error) {
			return ModelCapability{Known: false}, nil
		},
	})
	if _, err := engine.Run(context.Background(), sampleRequest(), RunOptions{}, nil); err == nil ||
		(review.ErrorClassOf(err) != review.ClassUnsupported && review.ErrorClassOf(err) != review.ClassUnavailable) {
		t.Fatalf("capability failure err = %v (class %s)", err, review.ErrorClassOf(err))
	}
	if backend.callCount() != 0 {
		t.Fatalf("capability failure executed backend %d times", backend.callCount())
	}
}

func TestEngineProfilePromptLayeringAndSafePreview(t *testing.T) {
	reg := mustDefaultRegistry(t)
	profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
		Provider: "openrouter",
		Model:    "openrouter/deepseek/deepseek-v4.1-flash",
		Effort:   "high",
		FallbackList: []provider.FallbackEntry{
			{Provider: "deepseek", Model: "deepseek/deepseek-flash"},
		},
		Focus:                 "profile focus",
		Criteria:              "profile criteria",
		MaxAttempts:           2,
		AttemptTimeoutSeconds: 30,
		TotalBudgetSeconds:    600,
	})
	var captured prompt.Input
	openrouter := &fakeBackend{
		id: "opencode",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{}, quotaFailure()
		},
	}
	deepseek := &fakeBackend{id: "opencode"}
	engine := mustEngine(t, Options{
		Registry:    reg,
		Discovery:   okDiscovery(t),
		Source:      &fakeSource{context: sampleContext()},
		Backends:    map[string]review.Backend{"openrouter": openrouter, "deepseek": deepseek},
		Profile:     &profile,
		ProfileName: "security",
		Prompt:      PromptOptions{Focus: "cli focus"},
		ComposePrompt: func(input prompt.Input) (prompt.Composition, error) {
			captured = input
			return prompt.ComposeParts(input)
		},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{DryRun: true}, nil)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !strings.Contains(captured.Focus, "profile focus") || !strings.Contains(captured.Focus, "cli focus") ||
		captured.Criteria != "profile criteria" {
		t.Fatalf("layered prompt input focus=%q criteria=%q", captured.Focus, captured.Criteria)
	}
	if outcome.Preview == nil {
		t.Fatal("missing preview")
	}
	preview := outcome.Preview
	if preview.Profile != "security" ||
		preview.Limits.MaxAttempts != 2 || preview.Limits.AttemptTimeoutSeconds != 30 ||
		preview.Limits.TotalBudgetSeconds != 600 || preview.TimeoutSeconds <= 0 || preview.TimeoutSeconds > 30 {
		t.Fatalf("preview profile/limits = %+v limits=%+v", preview.Profile, preview.Limits)
	}
	if len(preview.Candidates) < 2 ||
		preview.Candidates[0].Provider != "openrouter" || preview.Candidates[0].Model != "openrouter/deepseek/deepseek-v4.1-flash" ||
		preview.Candidates[1].Provider != "deepseek" || preview.Candidates[1].Model != "deepseek/deepseek-flash" {
		t.Fatalf("preview candidates = %+v", preview.Candidates)
	}
	encoded, err := json.Marshal(preview)
	if err != nil {
		t.Fatalf("marshal preview: %v", err)
	}
	if strings.Contains(string(encoded), "profile focus") || strings.Contains(string(encoded), "profile criteria") ||
		strings.Contains(string(encoded), "cli focus") {
		t.Fatalf("preview leaked trusted prompt text: %s", encoded)
	}

	outcome, err = engine.Run(context.Background(), sampleRequest(), RunOptions{}, nil)
	if err != nil {
		t.Fatalf("profile run: %v", err)
	}
	if outcome.Result.Status != review.StatusCompleted || openrouter.callCount() != 1 || deepseek.callCount() != 1 {
		t.Fatalf("profile run calls openrouter=%d deepseek=%d result=%+v",
			openrouter.callCount(), deepseek.callCount(), outcome.Result)
	}
	req := deepseek.captured()[0]
	if req.Model.Provider != "deepseek" || req.Model.Effort != "high" || req.TimeoutSeconds != 30 {
		t.Fatalf("fallback request model=%+v timeout=%d", req.Model, req.TimeoutSeconds)
	}
	for _, want := range []string{"## Focus", "profile focus", "## Additional Review Criteria", "profile criteria", "## Output Contract"} {
		if !strings.Contains(req.Instructions, want) {
			t.Fatalf("profile prompt missing %q: %q", want, req.Instructions)
		}
	}
}

func TestEngineProfileTotalDeadlineAcrossAttempts(t *testing.T) {
	reg := mustDefaultRegistry(t)
	newProfile := func(t *testing.T, totalBudget int) provider.ResolvedProfile {
		t.Helper()
		return resolvedTestProfile(t, reg, provider.ReviewProfile{
			Provider: "openrouter",
			Model:    "openrouter/deepseek/deepseek-v4.1-flash",
			FallbackList: []provider.FallbackEntry{
				{Provider: "deepseek", Model: "deepseek/deepseek-flash"},
			},
			MaxAttempts:        2,
			TotalBudgetSeconds: totalBudget,
		})
	}

	t.Run("remaining deadline caps subsequent attempts", func(t *testing.T) {
		clock := newFakeClock()
		var timeouts []int
		openrouter := &fakeBackend{
			id: "opencode",
			execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				clock.Advance(80 * time.Second)
				return review.ExecutionResult{}, quotaFailure()
			},
		}
		deepseek := &fakeBackend{
			id: "opencode",
			execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
				timeouts = append(timeouts, request.TimeoutSeconds)
				return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "Review verdict: COMMENT"}, nil
			},
		}
		profile := newProfile(t, 100)
		engine := mustEngine(t, Options{
			Registry:  reg,
			Discovery: okDiscovery(t),
			Source:    &fakeSource{context: sampleContext()},
			Backends:  map[string]review.Backend{"openrouter": openrouter, "deepseek": deepseek},
			Profile:   &profile,
			Clock:     clock,
		})
		outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if outcome.Result.Status != review.StatusCompleted || len(timeouts) != 1 || timeouts[0] != 20 {
			t.Fatalf("fallback timeout=%v result=%+v", timeouts, outcome.Result)
		}
	})

	t.Run("expired deadline rejects completion and stops failover", func(t *testing.T) {
		clock := newFakeClock()
		first := &fakeBackend{
			id: "opencode",
			execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				clock.Advance(120 * time.Second)
				return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictPass, Markdown: "Review verdict: APPROVE"}, nil
			},
		}
		second := &fakeBackend{id: "opencode"}
		profile := newProfile(t, 100)
		engine := mustEngine(t, Options{
			Registry:  reg,
			Discovery: okDiscovery(t),
			Source:    &fakeSource{context: sampleContext()},
			Backends:  map[string]review.Backend{"openrouter": first, "deepseek": second},
			Profile:   &profile,
			Clock:     clock,
		})
		outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{}, nil)
		if err == nil || review.ErrorClassOf(err) != review.ClassTimeout {
			t.Fatalf("err = %v (class %s)", err, review.ErrorClassOf(err))
		}
		if outcome.ExitCode != ExitTimeout || outcome.Result.Status != review.StatusFailed || outcome.Result.Approved() {
			t.Fatalf("outcome = %+v", outcome)
		}
		if first.callCount() != 1 || second.callCount() != 0 {
			t.Fatalf("calls first=%d second=%d", first.callCount(), second.callCount())
		}
	})

	t.Run("step budget floor cannot extend run deadline", func(t *testing.T) {
		clock := newFakeClock()
		var timeouts []int
		first := &fakeBackend{
			id: "opencode",
			execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
				timeouts = append(timeouts, request.TimeoutSeconds)
				clock.Advance(550 * time.Second)
				return review.ExecutionResult{}, quotaFailure()
			},
		}
		second := &fakeBackend{
			id: "opencode",
			execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
				timeouts = append(timeouts, request.TimeoutSeconds)
				return review.ExecutionResult{}, timeoutFailure()
			},
		}
		profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
			Provider: "commandcode",
			Model:    "commandcode/deepseek/deepseek-v4.1-flash",
			FallbackList: []provider.FallbackEntry{
				{Provider: "deepseek", Model: "deepseek/deepseek-flash"},
			},
			MaxAttempts:        2,
			TotalBudgetSeconds: 600,
		})
		engine := mustEngine(t, Options{
			Registry:  orderedFallbackRegistry(t, "commandcode", "deepseek", "openrouter"),
			Discovery: commandcodeDeepseekDiscovery(t),
			Source:    &fakeSource{context: sampleContext()},
			Backends:  map[string]review.Backend{"commandcode": first, "deepseek": second},
			Profile:   &profile,
			Clock:     clock,
		})
		_, err := engine.Run(context.Background(), sampleRequest(), RunOptions{StepBudget: 600 * time.Second}, nil)
		if err == nil || review.ErrorClassOf(err) != review.ClassTimeout {
			t.Fatalf("err = %v (class %s)", err, review.ErrorClassOf(err))
		}
		if len(timeouts) != 2 || timeouts[0] != 480 || timeouts[1] > 50 || timeouts[1] <= 0 {
			t.Fatalf("timeouts = %v, want first 480 and second <=50", timeouts)
		}
	})

	t.Run("parent context deadline caps attempt timeout", func(t *testing.T) {
		var captured int
		backend := &fakeBackend{
			id: "opencode",
			execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
				captured = request.TimeoutSeconds
				return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "Review verdict: COMMENT"}, nil
			},
		}
		engine := mustEngine(t, Options{
			Registry:  reg,
			Discovery: commandcodeDeepseekDiscovery(t),
			Source:    &fakeSource{context: sampleContext()},
			Backends:  map[string]review.Backend{"commandcode": backend},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := engine.Run(ctx, sampleRequest(), RunOptions{
			ExplicitProvider: "commandcode",
			ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
			StepBudget:       3600 * time.Second,
		}, nil); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if captured <= 0 || captured > 5 {
			t.Fatalf("captured timeout = %d, want 1..5", captured)
		}
	})
}

func TestActionPrepareAndResumeShareEngineProfile(t *testing.T) {
	reg := mustDefaultRegistry(t)
	profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
		Provider:           "deepseek",
		Model:              "deepseek/deepseek-flash",
		Effort:             "high",
		Focus:              "action profile focus",
		Criteria:           "action profile criteria",
		TotalBudgetSeconds: 120,
	})
	var preparedRequest review.ExecutionRequest
	resumeCalls := 0
	bridge := &ActionBridge{
		Prepare: func(_ context.Context, request review.ExecutionRequest) (PreparedAction, error) {
			preparedRequest = request
			return &fakePrep{}, nil
		},
		Resume: func(context.Context, review.ExecutionRequest, PreparedAction, ActionCompletion) (review.ExecutionResult, error) {
			resumeCalls++
			return review.ExecutionResult{
				Status:   review.StatusCompleted,
				Verdict:  review.VerdictComment,
				Markdown: "Review verdict: COMMENT",
			}, nil
		},
	}
	clock := newFakeClock()
	engine := mustEngine(t, Options{
		Registry:    reg,
		Discovery:   okDiscovery(t),
		Source:      &fakeSource{context: sampleContext()},
		Backends:    map[string]review.Backend{"deepseek": &fakeBackend{id: "opencode"}},
		Action:      bridge,
		Profile:     &profile,
		ProfileName: "action-profile",
		Clock:       clock,
	})
	inv, err := engine.PrepareAction(context.Background(), sampleRequest(), RunOptions{}, nil)
	if err != nil {
		t.Fatalf("PrepareAction: %v", err)
	}
	if inv.Route.Selection.Provider != "deepseek" || inv.Route.Model.Effort != "high" {
		t.Fatalf("prepared route = %+v", inv.Route)
	}
	if inv.Execution.TimeoutSeconds <= 0 || inv.Execution.TimeoutSeconds > 120 {
		t.Fatalf("prepared timeout = %d", inv.Execution.TimeoutSeconds)
	}
	for _, want := range []string{"action profile focus", "action profile criteria", "## Output Contract"} {
		if !strings.Contains(preparedRequest.Instructions, want) {
			t.Fatalf("action instructions missing %q", want)
		}
	}
	outcome, err := engine.ResumeAction(context.Background(), inv, ActionCompletion{ExitCode: 0}, nil)
	if err != nil {
		t.Fatalf("ResumeAction: %v", err)
	}
	if outcome.Result.Status != review.StatusCompleted || resumeCalls != 1 {
		t.Fatalf("resume outcome=%+v calls=%d", outcome.Result, resumeCalls)
	}

	inv2, err := engine.PrepareAction(context.Background(), sampleRequest(), RunOptions{}, nil)
	if err != nil {
		t.Fatalf("PrepareAction second: %v", err)
	}
	clock.Advance(121 * time.Second)
	if _, err := engine.ResumeAction(context.Background(), inv2, ActionCompletion{ExitCode: 0}, nil); err == nil ||
		review.ErrorClassOf(err) != review.ClassTimeout {
		t.Fatalf("expired resume err = %v (class %s)", err, review.ErrorClassOf(err))
	}
	if resumeCalls != 1 {
		t.Fatalf("expired resume invoked bridge %d times", resumeCalls-1)
	}
	_ = inv2.Close()
}

func TestEnginePreviewProfileNameAndTimeoutRespectProfilePolicy(t *testing.T) {
	reg := mustDefaultRegistry(t)
	profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
		Provider:              "deepseek",
		Model:                 "deepseek/deepseek-flash",
		AttemptTimeoutSeconds: 30,
		TotalBudgetSeconds:    20,
	})
	engine := mustEngine(t, Options{
		Registry:    reg,
		Discovery:   okDiscovery(t),
		Source:      &fakeSource{context: sampleContext()},
		Backends:    map[string]review.Backend{"deepseek": &fakeBackend{id: "opencode"}},
		ProfileName: "stale-engine-name",
	})
	if defaults := engine.Defaults(); defaults.ProfileName != "" {
		t.Fatalf("ProfileName without Profile = %q, want empty", defaults.ProfileName)
	}
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		DryRun:  true,
		Profile: &profile,
	}, nil)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if outcome.Preview == nil {
		t.Fatal("missing preview")
	}
	if outcome.Preview.Profile != "" {
		t.Fatalf("preview profile = %q, want empty without matching engine profile", outcome.Preview.Profile)
	}
	if outcome.Preview.TimeoutSeconds != 20 || outcome.Preview.Limits.TimeoutSeconds != 20 {
		t.Fatalf("preview timeout=%d limits timeout=%d, want total budget cap 20",
			outcome.Preview.TimeoutSeconds, outcome.Preview.Limits.TimeoutSeconds)
	}
}

func TestActionResumeBoundsAttemptContextByRemainingBudget(t *testing.T) {
	reg := mustDefaultRegistry(t)
	profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
		Provider:           "deepseek",
		Model:              "deepseek/deepseek-flash",
		TotalBudgetSeconds: 1,
	})
	clock := newFakeClock()
	var deadlineRemaining time.Duration
	bridge := &ActionBridge{
		Prepare: func(context.Context, review.ExecutionRequest) (PreparedAction, error) {
			return &fakePrep{}, nil
		},
		Resume: func(ctx context.Context, _ review.ExecutionRequest, _ PreparedAction, _ ActionCompletion) (review.ExecutionResult, error) {
			if deadline, ok := ctx.Deadline(); ok {
				deadlineRemaining = time.Until(deadline)
			}
			<-ctx.Done()
			return review.ExecutionResult{}, nil
		},
	}
	engine := mustEngine(t, Options{
		Registry:  reg,
		Discovery: okDiscovery(t),
		Source:    &fakeSource{context: sampleContext()},
		Backends:  map[string]review.Backend{"deepseek": &fakeBackend{id: "opencode"}},
		Action:    bridge,
		Profile:   &profile,
		Clock:     clock,
	})
	inv, err := engine.PrepareAction(context.Background(), sampleRequest(), RunOptions{}, nil)
	if err != nil {
		t.Fatalf("PrepareAction: %v", err)
	}
	clock.Advance(850 * time.Millisecond)
	started := time.Now()
	_, err = engine.ResumeAction(context.Background(), inv, ActionCompletion{ExitCode: 0}, nil)
	elapsed := time.Since(started)
	if err == nil || review.ErrorClassOf(err) != review.ClassTimeout {
		t.Fatalf("resume err = %v (class %s)", err, review.ErrorClassOf(err))
	}
	if deadlineRemaining <= 0 || deadlineRemaining > 500*time.Millisecond {
		t.Fatalf("resume context deadline remaining = %v, want sub-second remaining budget", deadlineRemaining)
	}
	if elapsed >= 800*time.Millisecond {
		t.Fatalf("resume elapsed = %v, want bounded by remaining budget", elapsed)
	}
}

func TestEngineProfileFailoverDoesNotReuseActionCompletion(t *testing.T) {
	reg := mustDefaultRegistry(t)
	profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
		Provider: "commandcode",
		Model:    "commandcode/deepseek/deepseek-v4.1-flash",
		FallbackList: []provider.FallbackEntry{
			{Provider: "deepseek", Model: "deepseek/deepseek-flash"},
		},
		MaxAttempts: 2,
	})
	actionPrepared, actionResumed := 0, 0
	bridge := &ActionBridge{
		Prepare: func(context.Context, review.ExecutionRequest) (PreparedAction, error) {
			actionPrepared++
			return &fakePrep{}, nil
		},
		Resume: func(context.Context, review.ExecutionRequest, PreparedAction, ActionCompletion) (review.ExecutionResult, error) {
			actionResumed++
			return review.ExecutionResult{}, quotaFailure()
		},
	}
	fallback := &fakeBackend{id: "opencode"}
	engine := mustEngine(t, Options{
		Registry:  orderedFallbackRegistry(t, "commandcode", "deepseek"),
		Discovery: commandcodeDeepseekDiscovery(t),
		Source:    &fakeSource{context: sampleContext()},
		Backends:  map[string]review.Backend{"commandcode": &fakeBackend{id: "opencode"}, "deepseek": fallback},
		Action:    bridge,
		Profile:   &profile,
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ActionCompletion: &ActionCompletion{ExecutionFile: "/tmp/execution.json"},
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if outcome.Result.Status != review.StatusCompleted || fallback.callCount() != 1 || actionPrepared != 1 || actionResumed != 1 {
		t.Fatalf("outcome=%+v fallback=%d prepared=%d resumed=%d",
			outcome.Result, fallback.callCount(), actionPrepared, actionResumed)
	}
}

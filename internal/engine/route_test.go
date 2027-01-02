package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func orderedFallbackRegistry(t *testing.T, names ...string) *provider.Registry {
	t.Helper()
	reg := mustDefaultRegistry(t)
	entries := make([]provider.FallbackEntry, 0, len(names))
	for _, name := range names {
		p, ok := reg.Providers[name]
		if !ok {
			t.Fatalf("unknown provider %q", name)
		}
		entries = append(entries, provider.FallbackEntry{Provider: name, Model: p.Model})
	}
	reg.FallbackList = entries
	if err := reg.Validate(); err != nil {
		t.Fatalf("valid fallback order: %v", err)
	}
	return reg
}

func commandcodeDeepseekDiscovery(t *testing.T) *fakeDiscovery {
	t.Helper()
	d := &fakeDiscovery{
		env: map[string]bool{
			"COMMANDCODE_API_KEY": true,
			"DEEPSEEK_API_KEY":    true,
		},
		home:        t.TempDir(),
		exists:      map[string]bool{},
		profileAuth: map[string]bool{},
	}
	return d
}

func commandcodeDeepseekOpenrouterDiscovery(t *testing.T) *fakeDiscovery {
	t.Helper()
	d := commandcodeDeepseekDiscovery(t)
	d.env["OPENROUTER_API_KEY"] = true
	return d
}

func quotaFailure() error {
	return review.WrapError(review.ClassUnavailable, "fake.backend", errors.New("provider quota exhausted"))
}

func timeoutFailure() error {
	return review.WrapError(review.ClassTimeout, "fake.backend", context.DeadlineExceeded)
}

func TestFailoverOnQuotaAuthRateLimitAndTimeout(t *testing.T) {
	type failure struct {
		name   string
		behave func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error)
	}
	failures := []failure{
		{"quota error", func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{}, quotaFailure()
		}},
		{"plain quota error", func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{}, errors.New("plain quota exhausted")
		}},
		{"auth error", func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{}, review.WrapError(review.ClassUnavailable, "fake", errors.New("401 unauthorized: invalid key"))
		}},
		{"rate limit result", func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{Status: review.StatusFailed, Reason: "provider-failure: rate limit exceeded"}, nil
		}},
		{"timeout error", func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{}, timeoutFailure()
		}},
		{"timeout result", func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{Status: review.StatusFailed, Reason: "per-attempt timeout"}, nil
		}},
	}
	for _, tc := range failures {
		t.Run(tc.name, func(t *testing.T) {
			first := &fakeBackend{id: "opencode", execute: tc.behave}
			second := &fakeBackend{
				id: "opencode",
				execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
					return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "Review verdict: COMMENT"}, nil
				},
			}
			publisher := &fakePublisher{}
			observer := &observerRecorder{}
			engine := mustEngine(t, Options{
				Registry:  mustDefaultRegistry(t),
				Discovery: commandcodeDeepseekDiscovery(t),
				Source:    &fakeSource{context: sampleContext()},
				Backends:  map[string]review.Backend{"commandcode": first, "deepseek": second},
				Publisher: publisher,
			})
			outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
				ExplicitProvider: "commandcode",
				ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
				AuthorizePublish: true,
			}, observer)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if outcome.ExitCode != ExitSuccess || outcome.Result.Status != review.StatusCompleted || outcome.Result.Verdict != review.VerdictComment {
				t.Fatalf("outcome = %+v", outcome)
			}
			if len(outcome.Result.Attempts) != 2 {
				t.Fatalf("attempts = %+v", outcome.Result.Attempts)
			}
			if outcome.Result.Attempts[0].Status != review.StatusFailed || outcome.Result.Attempts[0].Verdict != "" {
				t.Fatalf("first attempt = %+v", outcome.Result.Attempts[0])
			}
			if outcome.Result.Attempts[1].Status != review.StatusCompleted || outcome.Result.Attempts[1].Verdict != review.VerdictComment {
				t.Fatalf("second attempt = %+v", outcome.Result.Attempts[1])
			}
			if first.callCount() != 1 || second.callCount() != 1 {
				t.Fatalf("calls first=%d second=%d", first.callCount(), second.callCount())
			}
			if first.captured()[0].Model.Provider != "commandcode" || second.captured()[0].Model.Provider != "deepseek" {
				t.Fatalf("models first=%+v second=%+v", first.captured()[0].Model, second.captured()[0].Model)
			}
			if publisher.callCount() != 1 || publisher.results[0].Status != review.StatusCompleted {
				t.Fatalf("publisher calls/result = %d %+v", publisher.callCount(), publisher.results)
			}
			sawFailover := false
			for _, event := range observer.snapshot() {
				if event.Stage == "failover" {
					sawFailover = true
				}
			}
			if !sawFailover {
				t.Fatal("missing failover observer event")
			}
		})
	}
}

func TestNoEligibleModelFailsClosedBeforeModelCall(t *testing.T) {
	backend := &fakeBackend{id: "opencode"}
	publisher := &fakePublisher{}
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: noAuthDiscovery(t),
		Source:    &fakeSource{context: sampleContext()},
		Backends:  map[string]review.Backend{"deepseek": backend},
		Publisher: publisher,
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		AuthorizePublish: true,
	}, nil)
	if err == nil || !errors.Is(err, ErrNoEligibleModel) || review.ErrorClassOf(err) != review.ClassUnavailable {
		t.Fatalf("fallback err = %v (class %s)", err, review.ErrorClassOf(err))
	}
	if outcome.ExitCode != ExitFailure || backend.callCount() != 0 || publisher.callCount() != 0 {
		t.Fatalf("outcome=%+v backend=%d publisher=%d", outcome, backend.callCount(), publisher.callCount())
	}

	// Explicit selection validates auth before any model call and does not
	// masquerade as fallback exhaustion.
	_, err = engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek",
		ExplicitModel:    "deepseek/deepseek-flash",
	}, nil)
	if err == nil || review.ErrorClassOf(err) != review.ClassUnavailable || errors.Is(err, ErrNoEligibleModel) {
		t.Fatalf("explicit auth err = %v (class %s)", err, review.ErrorClassOf(err))
	}
	if backend.callCount() != 0 {
		t.Fatalf("explicit auth failure called backend %d times", backend.callCount())
	}
}

func TestFallbackWithMissingBackendReportsRejectionsAndDoesNotRepeat(t *testing.T) {
	discovery := commandcodeDeepseekDiscovery(t)
	discovery.env = map[string]bool{"COMMANDCODE_API_KEY": true}
	other := &fakeBackend{id: "opencode"}
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: discovery,
		Source:    &fakeSource{context: sampleContext()},
		Backends:  map[string]review.Backend{"deepseek": other},
	})
	_, err := engine.Run(context.Background(), sampleRequest(), RunOptions{}, nil)
	if err == nil || !errors.Is(err, ErrNoEligibleModel) {
		t.Fatalf("err = %v", err)
	}
	var noEligible *NoEligibleModelError
	if !errors.As(err, &noEligible) {
		t.Fatalf("expected NoEligibleModelError, got %T", err)
	}
	if len(noEligible.Rejections) == 0 || noEligible.Rejections[0].Provider != "commandcode" {
		t.Fatalf("rejections = %+v", noEligible.Rejections)
	}
	if !strings.Contains(noEligible.Rejections[0].Reason, "no backend") {
		t.Fatalf("rejection reason = %q", noEligible.Rejections[0].Reason)
	}
	if other.callCount() != 0 {
		t.Fatalf("ineligible candidate reached backend: %d", other.callCount())
	}
}

func TestNextRouteHonorsExcludesAndNeverOffersAnthropic(t *testing.T) {
	discovery := commandcodeDeepseekDiscovery(t)
	discovery.env["CLAUDE_CODE_OAUTH_TOKEN"] = true
	command := &fakeBackend{id: "opencode"}
	deepseek := &fakeBackend{id: "opencode"}
	anthropic := &fakeBackend{id: "claude"}
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: discovery,
		Source:    &fakeSource{context: sampleContext()},
		Backends: map[string]review.Backend{
			"commandcode": command,
			"deepseek":    deepseek,
			"anthropic":   anthropic,
		},
	})
	route, err := engine.NextRoute(context.Background(), RouteInput{
		Excludes:    []string{"commandcode:commandcode/deepseek/deepseek-v4.1-flash"},
		RequireAuth: true,
	})
	if err != nil {
		t.Fatalf("NextRoute deepseek: %v", err)
	}
	if route.Selection.Provider != "deepseek" || route.Selection.Source != "fallback" {
		t.Fatalf("route = %+v", route.Selection)
	}
	_, err = engine.NextRoute(context.Background(), RouteInput{
		Excludes: []string{
			"commandcode:commandcode/deepseek/deepseek-v4.1-flash",
			"deepseek:deepseek/deepseek-flash",
		},
		RequireAuth: true,
	})
	if err == nil || !errors.Is(err, ErrNoEligibleModel) {
		t.Fatalf("exhausted NextRoute err = %v", err)
	}
	if strings.Contains(strings.ToLower(err.Error()), "anthropic") {
		t.Fatalf("manual-only anthropic offered: %v", err)
	}

	// Explicit manual-only selection remains allowed.
	explicit, err := engine.PlanRoute(context.Background(), RouteInput{
		ExplicitProvider: "anthropic",
		ExplicitModel:    "opus",
		RequireAuth:      true,
	})
	if err != nil {
		t.Fatalf("explicit anthropic: %v", err)
	}
	if explicit.Selection.Provider != "anthropic" || explicit.Resolved.HarnessName != "claude" || explicit.BackendID != "claude" {
		t.Fatalf("explicit anthropic route = %+v", explicit)
	}
}

func TestStepBudgetRefusalNarrowingLastAttemptAndCaps(t *testing.T) {
	t.Run("refuses budget below floor", func(t *testing.T) {
		backend := &fakeBackend{id: "opencode"}
		publisher := &fakePublisher{}
		engine := mustEngine(t, Options{
			Registry:  mustDefaultRegistry(t),
			Discovery: commandcodeDeepseekDiscovery(t),
			Source:    &fakeSource{context: sampleContext()},
			Backends:  map[string]review.Backend{"commandcode": backend},
			Publisher: publisher,
		})
		outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
			ExplicitProvider: "commandcode",
			ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
			StepBudget:       60 * time.Second,
			AuthorizePublish: true,
		}, nil)
		if err == nil || review.ErrorClassOf(err) != review.ClassUnavailable || !strings.Contains(err.Error(), "step budget leaves no room") {
			t.Fatalf("err = %v (class %s)", err, review.ErrorClassOf(err))
		}
		if outcome.ExitCode != ExitFailure || backend.callCount() != 0 || publisher.callCount() != 0 {
			t.Fatalf("outcome=%+v backend=%d publisher=%d", outcome, backend.callCount(), publisher.callCount())
		}
	})

	t.Run("tight budget narrows and stops after last attempt", func(t *testing.T) {
		clock := newFakeClock()
		observer := &observerRecorder{}
		var timeouts []int
		command := &fakeBackend{
			id: "opencode",
			execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
				timeouts = append(timeouts, request.TimeoutSeconds)
				clock.Advance(450 * time.Second)
				return review.ExecutionResult{}, timeoutFailure()
			},
		}
		deepseek := &fakeBackend{
			id: "opencode",
			execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
				timeouts = append(timeouts, request.TimeoutSeconds)
				return review.ExecutionResult{}, timeoutFailure()
			},
		}
		openrouter := &fakeBackend{
			id: "opencode",
			execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				t.Fatal("third candidate must not run after last-attempt budget boundary")
				return review.ExecutionResult{}, nil
			},
		}
		engine := mustEngine(t, Options{
			Registry:  orderedFallbackRegistry(t, "commandcode", "deepseek", "openrouter"),
			Discovery: commandcodeDeepseekOpenrouterDiscovery(t),
			Source:    &fakeSource{context: sampleContext()},
			Backends: map[string]review.Backend{
				"commandcode": command,
				"deepseek":    deepseek,
				"openrouter":  openrouter,
			},
			Clock: clock,
		})
		outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
			ExplicitProvider: "commandcode",
			ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
			StepBudget:       600 * time.Second,
		}, observer)
		if err == nil || review.ErrorClassOf(err) != review.ClassTimeout {
			t.Fatalf("err = %v (class %s)", err, review.ErrorClassOf(err))
		}
		if outcome.ExitCode != ExitTimeout {
			t.Fatalf("exit = %d, want %d", outcome.ExitCode, ExitTimeout)
		}
		if len(timeouts) != 2 || timeouts[0] != 480 || timeouts[1] != 60 {
			t.Fatalf("attempt timeouts = %v, want [480 60]", timeouts)
		}
		if command.callCount() != 1 || deepseek.callCount() != 1 {
			t.Fatalf("calls command=%d deepseek=%d", command.callCount(), deepseek.callCount())
		}
		if len(outcome.Result.Attempts) != 2 {
			t.Fatalf("attempts = %+v", outcome.Result.Attempts)
		}
		events := observer.snapshot()
		var joined []string
		for _, event := range events {
			joined = append(joined, event.Message)
		}
		text := strings.Join(joined, "\n")
		if !strings.Contains(text, "narrowing 'commandcode:commandcode/deepseek/deepseek-v4.1-flash' to 480s to stay inside the 600s step budget") {
			t.Fatalf("missing first narrowing diagnostic: %s", text)
		}
		if !strings.Contains(text, "only 30s of the 600s step budget remains; this is the last attempt") {
			t.Fatalf("missing last-attempt warning: %s", text)
		}
		if !strings.Contains(text, "narrowing 'deepseek:deepseek/deepseek-flash' to 60s to stay inside the 600s step budget") {
			t.Fatalf("missing second narrowing diagnostic: %s", text)
		}
	})

	t.Run("roomy budget never widens past harness cap", func(t *testing.T) {
		observer := &observerRecorder{}
		var timeout int
		backend := &fakeBackend{
			id: "opencode",
			execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
				timeout = request.TimeoutSeconds
				return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "Review verdict: COMMENT"}, nil
			},
		}
		engine := mustEngine(t, Options{
			Registry:  mustDefaultRegistry(t),
			Discovery: commandcodeDeepseekDiscovery(t),
			Source:    &fakeSource{context: sampleContext()},
			Backends:  map[string]review.Backend{"commandcode": backend},
			Clock:     newFakeClock(),
		})
		outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
			ExplicitProvider: "commandcode",
			ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
			StepBudget:       3600 * time.Second,
		}, observer)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if outcome.ExitCode != ExitSuccess || timeout != 1200 {
			t.Fatalf("exit=%d timeout=%d, want 0/1200", outcome.ExitCode, timeout)
		}
		for _, event := range observer.snapshot() {
			if strings.Contains(event.Message, "narrowing") {
				t.Fatalf("roomy budget narrowed attempt: %+v", event)
			}
		}
	})

	t.Run("max attempts prevents repeated candidates", func(t *testing.T) {
		makeTimeout := func() *fakeBackend {
			return &fakeBackend{
				id: "opencode",
				execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
					return review.ExecutionResult{Status: review.StatusFailed, Reason: "provider-failure: quota"}, nil
				},
			}
		}
		command, deepseek, openrouter := makeTimeout(), makeTimeout(), makeTimeout()
		engine := mustEngine(t, Options{
			Registry:  orderedFallbackRegistry(t, "commandcode", "deepseek", "openrouter"),
			Discovery: commandcodeDeepseekOpenrouterDiscovery(t),
			Source:    &fakeSource{context: sampleContext()},
			Backends: map[string]review.Backend{
				"commandcode": command,
				"deepseek":    deepseek,
				"openrouter":  openrouter,
			},
		})
		outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
			ExplicitProvider: "commandcode",
			ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
			MaxAttempts:      2,
		}, nil)
		if err == nil || review.ErrorClassOf(err) != review.ClassUnavailable {
			t.Fatalf("err = %v (class %s)", err, review.ErrorClassOf(err))
		}
		if command.callCount() != 1 || deepseek.callCount() != 1 || openrouter.callCount() != 0 {
			t.Fatalf("calls command=%d deepseek=%d openrouter=%d", command.callCount(), deepseek.callCount(), openrouter.callCount())
		}
		if len(outcome.Result.Attempts) != 2 || outcome.ExitCode != ExitFailure {
			t.Fatalf("outcome = %+v", outcome)
		}
	})
}

func TestUntouchedWorktreeChecksBlockOrAllowFailover(t *testing.T) {
	success := func() *fakeBackend {
		return &fakeBackend{
			id: "opencode",
			execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "Review verdict: COMMENT"}, nil
			},
		}
	}
	material := sampleContext()
	material.Workspace = "/review/worktree"
	newSource := func() *fakeSource { return &fakeSource{context: material} }

	t.Run("dirty checkout blocks handoff", func(t *testing.T) {
		first := &fakeBackend{
			id: "opencode",
			execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				return review.ExecutionResult{}, quotaFailure()
			},
		}
		second := success()
		checker := &fakeWorktree{state: WorktreeState{Clean: false, Reason: "review checkout was modified during the attempt"}}
		engine := mustEngine(t, Options{
			Registry: mustDefaultRegistry(t), Discovery: commandcodeDeepseekDiscovery(t),
			Source: newSource(), Backends: map[string]review.Backend{"commandcode": first, "deepseek": second},
			Worktree: checker,
		})
		outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
			ExplicitProvider: "commandcode",
			ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "failover blocked") || !strings.Contains(err.Error(), "modified") {
			t.Fatalf("err = %v", err)
		}
		if first.callCount() != 1 || second.callCount() != 0 || outcome.Result.Status != review.StatusFailed {
			t.Fatalf("calls first=%d second=%d result=%+v", first.callCount(), second.callCount(), outcome.Result)
		}
		if checker.calls != 1 || checker.dirs[0] != "/review/worktree" || checker.expected[0] != testHeadSHA {
			t.Fatalf("checker calls=%d dirs=%v expected=%v", checker.calls, checker.dirs, checker.expected)
		}
	})

	t.Run("checker failure blocks handoff", func(t *testing.T) {
		first := &fakeBackend{
			id: "opencode",
			execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				return review.ExecutionResult{}, quotaFailure()
			},
		}
		second := success()
		checker := &fakeWorktree{err: errors.New("git status failed")}
		engine := mustEngine(t, Options{
			Registry: mustDefaultRegistry(t), Discovery: commandcodeDeepseekDiscovery(t),
			Source: newSource(), Backends: map[string]review.Backend{"commandcode": first, "deepseek": second},
			Worktree: checker,
		})
		_, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
			ExplicitProvider: "commandcode",
			ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "workspace could not be verified") {
			t.Fatalf("err = %v", err)
		}
		if second.callCount() != 0 {
			t.Fatalf("second backend ran after verification failure")
		}
	})

	t.Run("clean checkout allows handoff", func(t *testing.T) {
		first := &fakeBackend{
			id: "opencode",
			execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				return review.ExecutionResult{}, quotaFailure()
			},
		}
		second := success()
		checker := &fakeWorktree{state: WorktreeState{Clean: true}}
		engine := mustEngine(t, Options{
			Registry: mustDefaultRegistry(t), Discovery: commandcodeDeepseekDiscovery(t),
			Source: newSource(), Backends: map[string]review.Backend{"commandcode": first, "deepseek": second},
			Worktree: checker,
		})
		outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
			ExplicitProvider: "commandcode",
			ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if outcome.Result.Status != review.StatusCompleted || second.callCount() != 1 {
			t.Fatalf("outcome=%+v second=%d", outcome.Result, second.callCount())
		}
	})
}

func TestTerminalCancellationStopsWithoutFailoverOrPublication(t *testing.T) {
	t.Run("cancellation during attempt", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		first := &fakeBackend{
			id: "opencode",
			execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
				cancel()
				return review.ExecutionResult{}, context.Canceled
			},
		}
		second := &fakeBackend{id: "opencode"}
		publisher := &fakePublisher{}
		engine := mustEngine(t, Options{
			Registry:  mustDefaultRegistry(t),
			Discovery: commandcodeDeepseekDiscovery(t),
			Source:    &fakeSource{context: sampleContext()},
			Backends:  map[string]review.Backend{"commandcode": first, "deepseek": second},
			Publisher: publisher,
		})
		outcome, err := engine.Run(ctx, sampleRequest(), RunOptions{
			ExplicitProvider: "commandcode",
			ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
			AuthorizePublish: true,
		}, nil)
		if err == nil || review.ErrorClassOf(err) != review.ClassCanceled || !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v (class %s)", err, review.ErrorClassOf(err))
		}
		if outcome.ExitCode != ExitCanceled {
			t.Fatalf("exit = %d, want %d", outcome.ExitCode, ExitCanceled)
		}
		if first.callCount() != 1 || second.callCount() != 0 || publisher.callCount() != 0 {
			t.Fatalf("calls first=%d second=%d publisher=%d", first.callCount(), second.callCount(), publisher.callCount())
		}
		if outcome.Result.Status != review.StatusFailed || len(outcome.Result.Attempts) != 1 ||
			!strings.Contains(outcome.Result.Attempts[0].Reason, "canceled") {
			t.Fatalf("unexpected canceled result: %+v", outcome.Result)
		}
	})

	t.Run("already canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		source := &fakeSource{context: sampleContext()}
		backend := &fakeBackend{id: "opencode"}
		engine := mustEngine(t, Options{
			Registry:  mustDefaultRegistry(t),
			Discovery: commandcodeDeepseekDiscovery(t),
			Source:    source,
			Backends:  map[string]review.Backend{"commandcode": backend},
		})
		outcome, err := engine.Run(ctx, sampleRequest(), RunOptions{
			ExplicitProvider: "commandcode",
			ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
		}, nil)
		if err == nil || review.ErrorClassOf(err) != review.ClassCanceled || outcome.ExitCode != ExitCanceled {
			t.Fatalf("err=%v outcome=%+v", err, outcome)
		}
		if source.calls != 0 || backend.callCount() != 0 {
			t.Fatalf("side effects after cancellation: source=%d backend=%d", source.calls, backend.callCount())
		}
	})
}

func TestOfferHandoffAndExitCodeMapping(t *testing.T) {
	first := &fakeBackend{
		id: "opencode",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return review.ExecutionResult{}, quotaFailure()
		},
	}
	second := &fakeBackend{id: "opencode"}
	publisher := &fakePublisher{}
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: commandcodeDeepseekDiscovery(t),
		Source:    &fakeSource{context: sampleContext()},
		Backends:  map[string]review.Backend{"commandcode": first, "deepseek": second},
		Publisher: publisher,
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "commandcode",
		ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
		OfferHandoff:     true,
		AuthorizePublish: true,
	}, nil)
	if err == nil || !errors.Is(err, ErrHandoff) {
		t.Fatalf("err = %v", err)
	}
	if outcome.ExitCode != ExitHandoff || !outcome.Handoff || outcome.Result.Status != review.StatusFailed {
		t.Fatalf("outcome = %+v", outcome)
	}
	if first.callCount() != 1 || second.callCount() != 0 || publisher.callCount() != 0 {
		t.Fatalf("calls first=%d second=%d publisher=%d", first.callCount(), second.callCount(), publisher.callCount())
	}

	cases := []struct {
		err  error
		want int
	}{
		{nil, ExitSuccess},
		{review.WrapError(review.ClassInvalidRequest, "x", errors.New("bad")), ExitUsage},
		{review.WrapError(review.ClassUnsupported, "x", errors.New("nope")), ExitUsage},
		{review.WrapError(review.ClassTimeout, "x", context.DeadlineExceeded), ExitTimeout},
		{review.WrapError(review.ClassCanceled, "x", context.Canceled), ExitCanceled},
		{review.WrapError(review.ClassIncomplete, "x", errors.New("incomplete")), ExitFailure},
		{review.WrapError(review.ClassUnavailable, "x", errors.New("unavailable")), ExitFailure},
		{review.WrapError(review.ClassPublish, "x", errors.New("publish")), ExitFailure},
		{ErrHandoff, ExitHandoff},
	}
	for _, tc := range cases {
		if got := ExitCodeFor(tc.err); got != tc.want {
			t.Errorf("ExitCodeFor(%v) = %d, want %d", tc.err, got, tc.want)
		}
	}
}

func TestFallbackSkipsIneligibleCapabilityCandidate(t *testing.T) {
	contextData := sampleContext()
	contextData.Attachments = []review.Attachment{{
		Name: "screen.png", MediaType: "image/png", Path: "/unused/screen.png", SizeBytes: 100,
	}}
	command := &fakeBackend{id: "opencode"}
	deepseek := &fakeBackend{id: "opencode"}
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: commandcodeDeepseekDiscovery(t),
		Source:    &fakeSource{context: contextData},
		Backends:  map[string]review.Backend{"commandcode": command, "deepseek": deepseek},
		ModelCapabilities: func(_ context.Context, selection provider.Selection, _ string) (ModelCapability, error) {
			if selection.Provider == "commandcode" {
				return ModelCapability{Known: true, Capabilities: review.Capabilities{
					ReadOnly: true, NetworkAccess: true, MaxInputBytes: 1 << 20,
					MaxTimeoutSeconds: 1200, SupportedMediaTypes: []string{"image/jpeg"},
				}}, nil
			}
			return ModelCapability{Known: true, Capabilities: review.Capabilities{
				ReadOnly: true, NetworkAccess: true, MaxInputBytes: 1 << 20,
				MaxTimeoutSeconds: 1200, SupportedMediaTypes: []string{"image/png"},
			}}, nil
		},
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if outcome.Result.Status != review.StatusCompleted || command.callCount() != 0 || deepseek.callCount() != 1 {
		t.Fatalf("calls command=%d deepseek=%d result=%+v", command.callCount(), deepseek.callCount(), outcome.Result)
	}
	captured := deepseek.captured()[0]
	if len(captured.Context.Attachments) != 1 || captured.Context.Attachments[0].MediaType != "image/png" {
		t.Fatalf("attachment not preserved for eligible candidate: %+v", captured.Context.Attachments)
	}
}

func TestTimeoutOverrideNarrowsAndNeverWidens(t *testing.T) {
	newEngine := func(backend *fakeBackend) *Engine {
		return mustEngine(t, Options{
			Registry:  mustDefaultRegistry(t),
			Discovery: commandcodeDeepseekDiscovery(t),
			Source:    &fakeSource{context: sampleContext()},
			Backends:  map[string]review.Backend{"commandcode": backend},
		})
	}
	for _, tc := range []struct {
		name     string
		override time.Duration
		want     int
	}{
		{"narrows", 30 * time.Second, 30},
		{"never widens", 2 * time.Hour, 1200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var captured int
			backend := &fakeBackend{
				id: "opencode",
				execute: func(_ context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
					captured = request.TimeoutSeconds
					return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "Review verdict: COMMENT"}, nil
				},
			}
			engine := newEngine(backend)
			if _, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
				ExplicitProvider: "commandcode",
				ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
				TimeoutOverride:  tc.override,
			}, nil); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if captured != tc.want {
				t.Fatalf("captured timeout = %d, want %d", captured, tc.want)
			}
		})
	}

	backend := &fakeBackend{id: "opencode"}
	engine := newEngine(backend)
	_, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "commandcode",
		ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
		TimeoutOverride:  500 * time.Millisecond,
	}, nil)
	if err == nil || review.ErrorClassOf(err) != review.ClassInvalidRequest || backend.callCount() != 0 {
		t.Fatalf("sub-second override err=%v calls=%d", err, backend.callCount())
	}
}

func TestModelCapabilitySourceNarrowsVisionBeforeExecute(t *testing.T) {
	contextData := sampleContext()
	contextData.Attachments = []review.Attachment{{
		Name: "screen.png", MediaType: "image/png", Path: "/unused/screen.png", SizeBytes: 10,
	}}
	backend := &modelCapableFakeBackend{
		fakeBackend: &fakeBackend{id: "opencode"},
		modelCapabilities: func(review.Model) (review.Capabilities, error) {
			return review.Capabilities{
				ReadOnly: true, NetworkAccess: true, MaxInputBytes: 1 << 20,
				MaxTimeoutSeconds: 1200, SupportedMediaTypes: []string{"image/jpeg"},
			}, nil
		},
	}
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: commandcodeDeepseekDiscovery(t),
		Source:    &fakeSource{context: contextData},
		Backends:  map[string]review.Backend{"commandcode": backend},
	})
	_, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "commandcode",
		ExplicitModel:    "commandcode/deepseek/deepseek-v4.1-flash",
	}, nil)
	if err == nil || review.ErrorClassOf(err) != review.ClassUnsupported {
		t.Fatalf("err = %v (class %s)", err, review.ErrorClassOf(err))
	}
	if backend.callCount() != 0 {
		t.Fatalf("backend calls = %d", backend.callCount())
	}
}

func TestAllowsVendorNamespacedModelOnGatewayProvider(t *testing.T) {
	reg := mustDefaultRegistry(t)
	sel := provider.Selection{
		Provider: "vercel-token-pass",
		Model:    "deepseek/deepseek-v4.1-flash",
		Effort:   "default",
	}
	if err := validateSelectionCompatibility(reg, sel); err != nil {
		t.Fatalf("validateSelectionCompatibility(%+v) = %v, want nil", sel, err)
	}
}

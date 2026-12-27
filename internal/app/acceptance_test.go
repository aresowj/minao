package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/aresowj/minao/internal/backend"
	"github.com/aresowj/minao/internal/engine"
	"github.com/aresowj/minao/internal/input/material"
	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

// TestExtensionAcceptanceComposesAdditionalBackendAndTarget catalogs proves a
// second backend and a non-GitHub forge target fit through explicit catalogs,
// trusted profiles, and central result rendering without engine changes.
func TestExtensionAcceptanceComposesAdditionalBackendAndTarget(t *testing.T) {
	t.Run("non-GitHub change target with profile and explicit publication", func(t *testing.T) {
		reg := acceptanceRegistry(t)
		profile := acceptanceProfile(t, reg)
		stub := &acceptanceBackend{}
		var factoryCalls int
		var factoryProvider provider.ResolvedProvider
		backendCatalog, err := backend.NewCatalog(backend.Definition{
			ID:          "acceptance-harness",
			InvokeModes: []string{"acceptance-run"},
			Factory: func(rp provider.ResolvedProvider, _ backend.BuildOptions) (review.Backend, error) {
				factoryCalls++
				factoryProvider = rp
				return stub, nil
			},
		})
		if err != nil {
			t.Fatalf("NewCatalog: %v", err)
		}
		publisher := &acceptancePublisher{}
		targetCatalog, err := NewTargetCatalog(TargetDefinition{
			IntegrationID: "gitlab",
			Kind:          TargetKindChange,
			Preparer: &acceptanceChangePreparer{
				source: review.ReviewContext{Text: []review.LabeledText{{
					Label: "merge_request/MR-17.diff",
					Text:  "diff --git a/app.go b/app.go\n+return validated\n",
				}}},
				publisher: publisher,
			},
		})
		if err != nil {
			t.Fatalf("NewTargetCatalog: %v", err)
		}
		spec := TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{
			IntegrationID: "gitlab",
			Host:          "gitlab.example.test",
			Project:       "group/sub/project",
			ChangeID:      "MR-17",
		}}
		ctx := context.Background()

		// Publication needs both explicit target intent and explicit engine
		// authorization; neither side opts in by default.
		unpublished, err := targetCatalog.Prepare(ctx, spec, PrepareOptions{RequestID: "acceptance-change-1"})
		if err != nil {
			t.Fatalf("Prepare(no publish): %v", err)
		}
		defer unpublished.Close()
		if unpublished.Publisher != nil {
			t.Fatal("change target supplied a publisher without explicit opt-in")
		}
		unpublishedOutcome, err := acceptanceRun(t, reg, profile, backendCatalog, unpublished, true)
		if err != nil {
			t.Fatalf("Run(no target publish opt-in): %v", err)
		}
		if unpublishedOutcome.Published || publisher.callCount() != 0 {
			t.Fatalf("unexpected publication without target opt-in: published=%v calls=%d",
				unpublishedOutcome.Published, publisher.callCount())
		}

		optedIn, err := targetCatalog.Prepare(ctx, spec, PrepareOptions{RequestID: "acceptance-change-2", Publish: true})
		if err != nil {
			t.Fatalf("Prepare(publish): %v", err)
		}
		defer optedIn.Close()
		if optedIn.Publisher == nil {
			t.Fatal("change target omitted its explicitly opted-in publisher")
		}
		unauthorizedOutcome, err := acceptanceRun(t, reg, profile, backendCatalog, optedIn, false)
		if err != nil {
			t.Fatalf("Run(no engine publish authorization): %v", err)
		}
		if unauthorizedOutcome.Published || publisher.callCount() != 0 {
			t.Fatalf("unexpected publication without engine authorization: published=%v calls=%d",
				unauthorizedOutcome.Published, publisher.callCount())
		}

		prepared, err := targetCatalog.Prepare(ctx, spec, PrepareOptions{RequestID: "acceptance-change-3", Publish: true})
		if err != nil {
			t.Fatalf("Prepare(authorized publish): %v", err)
		}
		defer prepared.Close()
		if prepared.Request.Repository != "group/sub/project" ||
			prepared.Request.Subject != "merge_request/MR-17" ||
			prepared.Request.Metadata["input_mode"] != "change" ||
			prepared.Request.Metadata["integration"] != "gitlab" {
			t.Fatalf("prepared request = %+v", prepared.Request)
		}

		outcome, err := acceptanceRun(t, reg, profile, backendCatalog, prepared, true)
		if err != nil {
			t.Fatalf("Run(change target): %v", err)
		}
		if outcome.ExitCode != engine.ExitSuccess || !outcome.Published {
			t.Fatalf("outcome exit=%d published=%v", outcome.ExitCode, outcome.Published)
		}
		if publisher.callCount() != 1 {
			t.Fatalf("publisher calls = %d, want 1", publisher.callCount())
		}
		if got := publisher.lastResult(); got.Status != review.StatusCompleted ||
			got.Verdict != review.VerdictPass || !got.Approved() {
			t.Fatalf("published result was not normalized: %+v", got)
		}
		if factoryCalls != 3 {
			t.Fatalf("backend catalog factory calls = %d, want 3", factoryCalls)
		}
		if factoryProvider.Name != "acceptance" || factoryProvider.HarnessName != "acceptance-harness" {
			t.Fatalf("backend factory resolved provider = %+v", factoryProvider)
		}
		if calls := len(stub.captured()); calls != 3 {
			t.Fatalf("backend execute calls = %d, want 3", calls)
		}
		captured := stub.captured()[2]
		assertAcceptanceProfileRequest(t, captured)

		renderedJSON, err := output.RenderJSON(outcome.Result, output.RenderOptions{})
		if err != nil {
			t.Fatalf("RenderJSON: %v", err)
		}
		var rendered review.ReviewResult
		if err := json.Unmarshal(renderedJSON, &rendered); err != nil {
			t.Fatalf("decode rendered JSON: %v", err)
		}
		if rendered.Status != review.StatusCompleted || rendered.Verdict != review.VerdictPass ||
			!rendered.Approved() || rendered.Summary != "Acceptance backend completed the review." {
			t.Fatalf("rendered result = %+v", rendered)
		}
		if len(rendered.Attempts) != 1 || rendered.Attempts[0].Backend != "acceptance-backend" ||
			rendered.Attempts[0].Model.Provider != "acceptance" ||
			rendered.Attempts[0].Model.ID != "acceptance/model" ||
			rendered.Attempts[0].Model.Effort != "high" {
			t.Fatalf("rendered attempts = %+v", rendered.Attempts)
		}
		renderedMarkdown, err := output.RenderMarkdown(outcome.Result, output.RenderOptions{})
		if err != nil {
			t.Fatalf("RenderMarkdown: %v", err)
		}
		if !strings.Contains(renderedMarkdown, "# Minao Review") ||
			!strings.Contains(renderedMarkdown, "- **Status:** completed") ||
			!strings.Contains(renderedMarkdown, "Acceptance backend completed the review.") {
			t.Fatalf("rendered markdown = %q", renderedMarkdown)
		}
	})

	t.Run("no-repository material target through local catalog entry", func(t *testing.T) {
		reg := acceptanceRegistry(t)
		profile := acceptanceProfile(t, reg)
		stub := &acceptanceBackend{}
		backendCatalog, err := backend.NewCatalog(backend.Definition{
			ID:          "acceptance-harness",
			InvokeModes: []string{"acceptance-run"},
			Factory: func(provider.ResolvedProvider, backend.BuildOptions) (review.Backend, error) {
				return stub, nil
			},
		})
		if err != nil {
			t.Fatalf("NewCatalog: %v", err)
		}
		targetCatalog, err := NewTargetCatalog(TargetDefinition{
			IntegrationID: LocalIntegrationID,
			Kind:          TargetKindMaterial,
			Preparer:      &acceptanceMaterialPreparer{},
		})
		if err != nil {
			t.Fatalf("NewTargetCatalog: %v", err)
		}
		spec := TargetSpec{Kind: TargetKindMaterial, Material: &MaterialTarget{
			Inputs:     []string{"-"},
			Stdin:      strings.NewReader("package sample\n\nfunc Value() int { return 41 }\n"),
			StdinLabel: "stdin",
		}}
		prepared, err := targetCatalog.Prepare(context.Background(), spec, PrepareOptions{RequestID: "acceptance-material-1"})
		if err != nil {
			t.Fatalf("Prepare(material): %v", err)
		}
		defer prepared.Close()
		if prepared.Publisher != nil || prepared.Snapshot != nil || prepared.FixEnabled() {
			t.Fatalf("material target exposed side effects: publisher=%v snapshot=%v fix=%v",
				prepared.Publisher != nil, prepared.Snapshot != nil, prepared.FixEnabled())
		}
		if prepared.Request.Repository != "" ||
			prepared.Request.Subject != "supplied review material" ||
			prepared.Request.Metadata["input_mode"] != "material" {
			t.Fatalf("prepared material request = %+v", prepared.Request)
		}

		outcome, err := acceptanceRun(t, reg, profile, backendCatalog, prepared, false)
		if err != nil {
			t.Fatalf("Run(material): %v", err)
		}
		if outcome.ExitCode != engine.ExitSuccess || outcome.Published {
			t.Fatalf("material outcome exit=%d published=%v", outcome.ExitCode, outcome.Published)
		}
		if got := outcome.Result; got.Status != review.StatusCompleted || got.Verdict != review.VerdictPass || !got.Approved() {
			t.Fatalf("material result = %+v", got)
		}
		captured := stub.captured()
		if len(captured) != 1 {
			t.Fatalf("material backend calls = %d, want 1", len(captured))
		}
		assertAcceptanceProfileRequest(t, captured[0])
		if len(captured[0].Context.Text) != 1 ||
			captured[0].Context.Text[0].Label != "stdin" ||
			!strings.Contains(captured[0].Context.Text[0].Text, "func Value() int") {
			t.Fatalf("material context = %+v", captured[0].Context)
		}
		rendered, err := output.RenderMarkdown(outcome.Result, output.RenderOptions{})
		if err != nil {
			t.Fatalf("RenderMarkdown(material): %v", err)
		}
		if !strings.Contains(rendered, "# Minao Review") || !strings.Contains(rendered, "Acceptance backend completed the review.") {
			t.Fatalf("rendered material markdown = %q", rendered)
		}
	})
}

func acceptanceRun(t *testing.T, reg *provider.Registry, profile provider.ResolvedProfile, backendCatalog *backend.Catalog, prepared *PreparedTarget, authorizePublish bool) (engine.RunOutcome, error) {
	t.Helper()
	eng, err := engine.New(engine.Options{
		Registry:  reg,
		Discovery: acceptanceDiscovery{},
		Source:    prepared.Source,
		BackendFor: func(rp provider.ResolvedProvider, model string) (review.Backend, error) {
			return backendCatalog.Build(rp, backend.BuildOptions{
				Registry:         reg,
				ProviderOverride: rp.Name,
				ModelOverride:    model,
				LookupEnv: func(name string) (string, bool) {
					if name == "ACCEPTANCE_API_KEY" {
						return "acceptance-secret", true
					}
					return "", false
				},
				SourceEnv:  []string{},
				Home:       "/home/acceptance",
				PathEnv:    "/usr/bin",
				TempParent: t.TempDir(),
			})
		},
		Publisher:   prepared.Publisher,
		Profile:     &profile,
		ProfileName: "acceptance",
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	return eng.Run(context.Background(), prepared.Request, engine.RunOptions{
		AuthorizePublish: authorizePublish,
	}, nil)
}

func assertAcceptanceProfileRequest(t *testing.T, request review.ExecutionRequest) {
	t.Helper()
	if request.Model.Provider != "acceptance" || request.Model.ID != "acceptance/model" || request.Model.Effort != "high" {
		t.Fatalf("profile model = %+v", request.Model)
	}
	if request.TimeoutSeconds != 30 {
		t.Fatalf("profile attempt timeout = %d, want 30", request.TimeoutSeconds)
	}
	for _, want := range []string{"## Focus", "acceptance profile focus", "## Additional Review Criteria", "acceptance profile criteria"} {
		if !strings.Contains(request.Instructions, want) {
			t.Fatalf("profile instructions missing %q: %s", want, request.Instructions)
		}
	}
	if strings.Contains(request.Instructions, "diff --git") || strings.Contains(request.Instructions, "func Value() int") {
		t.Fatalf("untrusted material leaked into trusted instructions: %s", request.Instructions)
	}
}

func acceptanceRegistry(t *testing.T) *provider.Registry {
	t.Helper()
	reg, err := provider.DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry: %v", err)
	}
	reg.Harnesses["acceptance-harness"] = provider.Harness{
		DisplayName:    "Acceptance Harness",
		Kind:           "cli",
		Binary:         "acceptance",
		InvokeMode:     "acceptance-run",
		TimeoutSeconds: 60,
		Capabilities: review.Capabilities{
			ReadOnly:          true,
			NetworkAccess:     false,
			MaxInputBytes:     1 << 20,
			MaxTimeoutSeconds: 120,
		},
	}
	reg.Providers["acceptance"] = provider.Provider{
		DisplayName:      "Acceptance",
		Harness:          "acceptance-harness",
		Model:            "acceptance/model",
		Effort:           "default",
		AuthEnvVars:      []string{"ACCEPTANCE_API_KEY"},
		CandidateEnvVars: []string{"ACCEPTANCE_API_KEY"},
	}
	if err := reg.Validate(); err != nil {
		t.Fatalf("registry Validate: %v", err)
	}
	return reg
}

func acceptanceProfile(t *testing.T, reg *provider.Registry) provider.ResolvedProfile {
	t.Helper()
	profile, err := provider.ResolveProfile(reg, provider.ReviewProfile{
		Provider:              "acceptance",
		Model:                 "acceptance/model",
		Effort:                "high",
		FallbackList:          []provider.FallbackEntry{},
		Focus:                 "acceptance profile focus",
		Criteria:              "acceptance profile criteria",
		MaxAttempts:           1,
		AttemptTimeoutSeconds: 30,
		TotalBudgetSeconds:    120,
	})
	if err != nil {
		t.Fatalf("ResolveProfile: %v", err)
	}
	return profile
}

type acceptanceDiscovery struct{}

func (acceptanceDiscovery) HasEnv(name string) bool { return name == "ACCEPTANCE_API_KEY" }
func (acceptanceDiscovery) HomeDir() (string, error) {
	return "/home/acceptance", nil
}
func (acceptanceDiscovery) Exists(string) bool                 { return false }
func (acceptanceDiscovery) ProfileHasAuth(string, string) bool { return false }
func (acceptanceDiscovery) Probe(context.Context, provider.ProbeRequest) provider.ProbeResult {
	return provider.ProbeResult{OK: true, Reason: "synthetic acceptance"}
}

type acceptanceBackend struct {
	mu       sync.Mutex
	requests []review.ExecutionRequest
}

func (b *acceptanceBackend) ID() string { return "acceptance-backend" }
func (b *acceptanceBackend) Capabilities() review.Capabilities {
	return review.Capabilities{
		ReadOnly:          true,
		NetworkAccess:     false,
		MaxInputBytes:     1 << 20,
		MaxTimeoutSeconds: 120,
	}
}
func (b *acceptanceBackend) Doctor(context.Context, review.Model) error { return nil }
func (b *acceptanceBackend) Execute(ctx context.Context, request review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
	if err := ctx.Err(); err != nil {
		return review.ExecutionResult{}, err
	}
	b.mu.Lock()
	b.requests = append(b.requests, request)
	b.mu.Unlock()
	return review.ExecutionResult{
		Status:         review.StatusCompleted,
		ResponseFormat: review.ResponseFormatStructured,
		Verdict:        review.VerdictPass,
		Summary:        "Acceptance backend completed the review.",
	}, nil
}
func (b *acceptanceBackend) captured() []review.ExecutionRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]review.ExecutionRequest(nil), b.requests...)
}

type acceptancePublisher struct {
	mu      sync.Mutex
	results []review.ReviewResult
}

func (p *acceptancePublisher) Publish(ctx context.Context, _ review.ReviewRequest, result review.ReviewResult) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.results = append(p.results, result)
	return nil
}
func (p *acceptancePublisher) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.results)
}
func (p *acceptancePublisher) lastResult() review.ReviewResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.results) == 0 {
		return review.ReviewResult{}
	}
	return p.results[len(p.results)-1]
}

type acceptanceSource struct {
	context review.ReviewContext
}

func (s acceptanceSource) Collect(ctx context.Context, _ review.ReviewRequest) (review.ReviewContext, error) {
	if err := ctx.Err(); err != nil {
		return review.ReviewContext{}, err
	}
	out := s.context
	out.Text = append([]review.LabeledText(nil), s.context.Text...)
	out.Attachments = append([]review.Attachment(nil), s.context.Attachments...)
	out.Limitations = append([]string(nil), s.context.Limitations...)
	return out, nil
}

type acceptanceChangePreparer struct {
	source    review.ReviewContext
	publisher review.Publisher
}

func (p *acceptanceChangePreparer) Prepare(ctx context.Context, target TargetSpec, opts PrepareOptions) (*PreparedTarget, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if target.Kind != TargetKindChange || target.Change == nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "acceptance.change", errors.New("change target is required"))
	}
	request, err := BuildReviewRequest(
		opts,
		target.Change.Project,
		"Acceptance merge request",
		"merge_request/"+target.Change.ChangeID,
		map[string]string{
			"input_mode":  "change",
			"integration": target.Change.IntegrationID,
		},
		"Review the change for correctness and report only actionable findings.",
	)
	if err != nil {
		return nil, err
	}
	prepared := &PreparedTarget{
		Request: request,
		Source:  acceptanceSource{context: p.source},
	}
	if opts.Publish {
		prepared.Publisher = p.publisher
	}
	return prepared, nil
}

type acceptanceMaterialPreparer struct{}

func (*acceptanceMaterialPreparer) Prepare(ctx context.Context, target TargetSpec, opts PrepareOptions) (*PreparedTarget, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if target.Kind != TargetKindMaterial || target.Material == nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "acceptance.material", errors.New("material target is required"))
	}
	if opts.Publish {
		return nil, review.WrapError(review.ClassUnsupported, "acceptance.material", errors.New("material target has no publisher"))
	}
	request, err := BuildReviewRequest(
		opts,
		"",
		"",
		"supplied review material",
		map[string]string{"input_mode": "material"},
		"Review the supplied material for correctness and report only actionable findings.",
	)
	if err != nil {
		return nil, err
	}
	return &PreparedTarget{
		Request: request,
		Source: material.New(material.Options{
			Inputs:      target.Material.Inputs,
			Attachments: target.Material.Attachments,
			Stdin:       target.Material.Stdin,
			StdinLabel:  target.Material.StdinLabel,
			Limits:      material.DefaultLimits(),
		}),
	}, nil
}

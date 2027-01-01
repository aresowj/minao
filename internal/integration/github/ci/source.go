package ci

import (
	"context"
	"errors"
	"fmt"
	"strings"

	gitinput "github.com/aresowj/minao/internal/input/git"
	"github.com/aresowj/minao/internal/input/privacy"
	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/workspace"
)

func (r *Runner) backendResolver(cfg provider.Config, reg *provider.Registry, state *PhaseState, fix *FixAuthorization) func(provider.ResolvedProvider, string) (review.Backend, error) {
	_ = state
	return func(rp provider.ResolvedProvider, model string) (review.Backend, error) {
		if r.opts.BackendFor == nil {
			return nil, review.WrapError(review.ClassUnavailable, "ci.backend", errors.New("backend factory is not configured"))
		}
		model = strings.TrimSpace(model)
		if model == "" {
			model = rp.Provider.Model
		}
		auth := FixAuthorization{}
		if fix != nil {
			auth = *fix
		}
		backend, err := r.opts.BackendFor(cfg, reg, rp, model, auth)
		if err != nil {
			return nil, err
		}
		if backend == nil {
			return nil, review.WrapError(review.ClassUnavailable, "ci.backend", fmt.Errorf("no backend configured for provider %q", rp.Name))
		}
		return backend, nil
	}
}

func (r *Runner) buildPhaseSource(ctx context.Context, stateDir string, state *PhaseState, client *intake.Client, cfg provider.Config) (*workspace.Snapshot, *ciScopeSource, error) {
	snapshot, err := r.newSnapshot(ctx, stateDir, state.Workspace, state.HeadSHA, state.BaseSHA)
	if err != nil {
		return nil, nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = snapshot.Close()
		}
	}()
	event := gitinput.EventManual
	if state.Trigger == intake.TriggerSynchronize {
		event = gitinput.EventSynchronize
	}
	resolver, err := gitinput.NewScopeResolver(snapshot.Dir(), gitinput.DiffOptions{
		TrustedExclusions: cfg.InputExclusions(),
	})
	if err != nil {
		return nil, nil, err
	}
	scope, err := resolver.Resolve(ctx, gitinput.ScopeRequest{
		HeadSHA:         state.HeadSHA,
		BaseSHA:         state.BaseSHA,
		BaseName:        state.BaseRef,
		Event:           event,
		LastReviewedSHA: state.Scope.LastReviewedSHA,
	})
	if err != nil {
		return nil, nil, err
	}
	if string(scope.Mode) != state.Scope.Mode || scope.BaseSHA != state.Scope.BaseSHA || scope.HeadSHA != state.Scope.HeadSHA || scope.Skip != state.Scope.Skip {
		return nil, nil, review.WrapError(review.ClassUnavailable, "ci.scope", errors.New("review scope no longer matches prepared phase state"))
	}
	source := &ciScopeSource{scope: scope, title: state.Title, titleRedacted: state.TitleRedacted, workspace: snapshot.Dir()}
	if scope.Mode == gitinput.ScopeIncremental {
		body, truncated, fetchErr := intake.PriorAIReviewBody(ctx, client, state.Repository, state.PRNumber, scope.LastReviewedSHA)
		switch {
		case fetchErr != nil:
			source.previousReview = "Previous review unavailable. Findings could not be verified."
			source.previousReviewLimitation = "The previous AI review body could not be fetched from GitHub; previous findings could not be verified."
		case strings.TrimSpace(body) == "":
			source.previousReview = "Previous review unavailable. Findings could not be verified."
			source.previousReviewLimitation = "No previous AI review body matched the last reviewed commit; previous findings could not be verified."
		default:
			source.previousReview = body
			if truncated {
				source.previousReviewLimitation = fmt.Sprintf("The previous AI review exceeded the %d-byte context limit and was truncated; later findings may be missing.", intake.MaxPriorReviewBodyBytes)
			}
		}
	}
	ok = true
	return snapshot, source, nil
}

type ciScopeSource struct {
	previousReview           string
	previousReviewLimitation string
	title                    string
	titleRedacted            bool
	scope                    gitinput.ScopeResult
	workspace                string
}

func (s *ciScopeSource) Collect(ctx context.Context, _ review.ReviewRequest) (review.ReviewContext, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return review.ReviewContext{}, wrapContext("ci.source", err)
		}
	}
	files := "(no reviewable changes)"
	if len(s.scope.Changes.Files) > 0 {
		files = strings.Join(s.scope.Changes.Files, "\n")
	}
	reviewChanges, changeLimitations := s.scope.Changes.ReviewChanges()
	collected := review.ReviewContext{
		Workspace:   s.workspace,
		Changes:     reviewChanges,
		Limitations: changeLimitations,
		Git: &review.GitScope{
			BaseSHA: s.scope.BaseSHA,
			HeadSHA: s.scope.HeadSHA,
		},
		Units: append([]review.ReviewUnit(nil), s.scope.Changes.Units...),
	}
	if s.scope.Changes.Coverage != nil {
		coverage := *s.scope.Changes.Coverage
		collected.Coverage = &coverage
	}
	collected.Text = append(collected.Text, review.LabeledText{Label: "git:changed-files", Text: files})
	if s.scope.Changes.Stat != "" {
		collected.Text = append(collected.Text, review.LabeledText{Label: "git:stat", Text: s.scope.Changes.Stat})
	}
	if s.scope.Changes.Diff != "" {
		collected.Text = append(collected.Text, review.LabeledText{Label: "git:diff", Text: s.scope.Changes.Diff})
	}
	if s.scope.Mode == gitinput.ScopeIncremental {
		previousReview, redacted := privacy.RedactContent(s.previousReview)
		if redacted {
			collected.Limitations = append(collected.Limitations, "redacted sensitive content in the previous AI review body")
		}
		collected.Text = append(collected.Text, review.LabeledText{
			Label: "pr:previous-review", Text: "Last reviewed commit: " + s.scope.LastReviewedSHA + "\n" + previousReview,
		})
		if s.previousReviewLimitation != "" {
			collected.Limitations = append(collected.Limitations, s.previousReviewLimitation)
		}
	}
	// Keep the title in context for backends that receive only text blocks.
	if strings.TrimSpace(s.title) != "" {
		title, redacted := privacy.RedactContent(s.title)
		if redacted || s.titleRedacted {
			collected.Limitations = append(collected.Limitations, "redacted sensitive content in pull request title")
		}
		collected.Text = append(collected.Text, review.LabeledText{Label: "pr:title", Text: title})
	}
	if err := collected.Validate(); err != nil {
		return review.ReviewContext{}, err
	}
	return collected, nil
}

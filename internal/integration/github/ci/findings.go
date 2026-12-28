package ci

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	gitinput "github.com/aresowj/minao/internal/input/git"
	"github.com/aresowj/minao/internal/reconcile"
	"github.com/aresowj/minao/internal/review"
	rt "github.com/aresowj/minao/internal/runtime"
)

type ciFindings struct {
	mu sync.Mutex

	scope            reconcile.Scope
	store            *reconcile.Store
	prior            reconcile.State
	priorExists      bool
	target           string
	incremental      bool
	scopeIncremental bool
	guidanceActive   bool
	includePrior     bool
	storageOK        bool
	loadErr          string
	redactor         *rt.Redactor
	nowTime          func() time.Time
	reconciled       bool
	lastResult       review.ReviewResult
	lastOutcome      *reconcile.Outcome
}

func (r *Runner) prepareFindings(state *PhaseState, source *ciScopeSource) (*ciFindings, error) {
	scope := reconcile.Scope{
		Repository: state.Repository,
		Kind:       reconcile.ScopeKindPR,
		Name:       strconv.Itoa(state.PRNumber),
	}
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	findings := &ciFindings{
		scope:            scope,
		target:           state.HeadSHA,
		incremental:      source != nil && source.scope.Mode == gitinput.ScopeIncremental,
		scopeIncremental: source != nil && source.scope.Mode == gitinput.ScopeIncremental,
		redactor:         rt.NewRedactor(r.secretValues()...),
		nowTime:          r.opts.Now,
	}
	if source != nil && source.findingsCheckpointErr != "" {
		findings.loadErr = source.findingsCheckpointErr
	}
	useCheckpoint := func() {
		findings.prior = reconcile.NewState(scope)
		if source != nil && source.findingsCheckpoint != nil {
			findings.prior = *source.findingsCheckpoint
			findings.priorExists = true
		}
		findings.guidanceActive = findings.incremental || len(findings.prior.Records) > 0
		findings.includePrior = len(findings.prior.Records) > 0
	}
	root, err := reconcile.RootFromEnv(r.opts.Environ, r.opts.Home)
	if err != nil {
		useCheckpoint()
		if findings.loadErr == "" {
			findings.loadErr = "Finding state directory is unavailable: " + err.Error()
		}
		return findings, nil
	}
	store, err := reconcile.NewStore(root, scope)
	if err != nil {
		return nil, err
	}
	findings.store = store
	prior, exists, loadErr := store.Load()
	if loadErr != nil {
		useCheckpoint()
		if findings.loadErr == "" {
			findings.loadErr = "Finding state could not be read and will not be overwritten: " + loadErr.Error()
		}
		return findings, nil
	}
	findings.prior = prior
	findings.priorExists = exists
	findings.storageOK = true
	if !exists && source != nil && source.findingsCheckpoint != nil {
		findings.prior = *source.findingsCheckpoint
		findings.priorExists = true
	}
	findings.guidanceActive = findings.incremental || len(findings.prior.Records) > 0
	findings.includePrior = len(findings.prior.Records) > 0
	return findings, nil
}

func (f *ciFindings) wrapSource(base review.InputSource) review.InputSource {
	if f == nil || base == nil || !f.includePrior || len(f.prior.Records) == 0 {
		return base
	}
	return reconcile.Source{Base: base, Prior: f.prior}
}

func (f *ciFindings) guidance() string {
	if f == nil || !f.guidanceActive {
		return ""
	}
	return reconcile.Guidance(f.incremental)
}

func (f *ciFindings) apply(result review.ReviewResult) (review.ReviewResult, error) {
	if f == nil {
		return result, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reconciled {
		return f.lastResult, nil
	}
	if result.Status != review.StatusCompleted {
		f.lastResult = result
		f.reconciled = true
		return result, nil
	}
	now := f.nowTime
	if now == nil {
		now = time.Now
	}
	obs := reconcile.Observation{
		Result:      result,
		Target:      f.target,
		Incremental: f.scopeIncremental,
	}
	outcome, err := (reconcile.Reconciler{Now: now}).Reconcile(f.prior, f.scope, obs)
	if err != nil {
		return result, err
	}
	if f.loadErr != "" {
		outcome.Result.Limitations = ciAppendLimitation(outcome.Result.Limitations, f.loadErr, f.redactor)
		outcome.Report.Limitations = ciAppendLimitation(outcome.Report.Limitations, f.loadErr, f.redactor)
	}
	hadStructured := result.StructuredFindings || len(result.Findings) > 0 || len(result.FindingUpdates) > 0
	if f.storageOK && f.store != nil && (len(outcome.State.Records) > 0 || f.priorExists || hadStructured) {
		if saveErr := f.store.Save(outcome.State); saveErr != nil {
			message := "Finding state could not be saved: " + saveErr.Error()
			outcome.Result.Limitations = ciAppendLimitation(outcome.Result.Limitations, message, f.redactor)
			outcome.Report.Limitations = ciAppendLimitation(outcome.Report.Limitations, message, f.redactor)
		}
	}
	if reconcile.RenderingNeed(outcome.Report) && strings.TrimSpace(outcome.Result.Markdown) != "" {
		appendix := reconcile.ReconciliationAppendix(outcome.Report)
		if appendix != "" {
			outcome.Result.Markdown = strings.TrimRight(outcome.Result.Markdown, "\n") + "\n\n" + appendix + "\n"
		}
	}
	f.lastOutcome = &outcome
	f.lastResult = outcome.Result
	f.reconciled = true
	return f.lastResult, nil
}

func (f *ciFindings) publicationCopy(result review.ReviewResult) review.ReviewResult {
	if f == nil {
		return result
	}
	if f.lastOutcome == nil || len(f.lastOutcome.State.Records) == 0 {
		return reconcile.SanitizePublication(result)
	}
	embedded, err := reconcile.EmbedCheckpoint(f.scope, f.lastOutcome.State, result)
	if err != nil {
		return reconcile.SanitizePublication(result)
	}
	return embedded
}

func ciAppendLimitation(values []string, value string, redactor *rt.Redactor) []string {
	value = strings.TrimSpace(value)
	if redactor != nil {
		value = redactor.Redact(value)
	}
	if len(value) > 512 {
		value = value[:512]
		for len(value) > 0 && value[len(value)-1]&0xC0 == 0x80 {
			value = value[:len(value)-1]
		}
	}
	if value == "" {
		return values
	}
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

type ciFindingsPublisher struct {
	inner    review.Publisher
	findings *ciFindings
}

func (p *ciFindingsPublisher) Publish(ctx context.Context, request review.ReviewRequest, result review.ReviewResult) error {
	if p == nil || p.inner == nil {
		return review.WrapError(review.ClassPublish, "ci.findings", errors.New("publisher is not configured"))
	}
	if p.findings != nil && result.Status == review.StatusCompleted {
		reconciled, err := p.findings.apply(result)
		if err != nil {
			return review.WrapError(review.ClassPublish, "ci.findings", err)
		}
		result = p.findings.publicationCopy(reconciled)
	}
	return p.inner.Publish(ctx, request, result)
}

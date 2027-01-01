package ci

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/integration/github/publish"
	"github.com/aresowj/minao/internal/review"
)

// Gate evaluates the trigger decision from event data. It performs no network
// I/O unless ResolveHead is requested.
func (r *Runner) Gate(ctx context.Context, req GateRequest) (GateResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return GateResult{}, wrapContext("ci.gate", err)
	}
	eventName := strings.TrimSpace(req.EventName)
	if eventName == "" {
		eventName = r.env("GITHUB_EVENT_NAME")
	}
	if eventName == "" {
		return GateResult{}, invalid("ci.gate", "event name is required")
	}
	payload, err := r.eventPayload(req.EventPath, req.EventData)
	if err != nil {
		return GateResult{}, err
	}
	event, err := intake.ParseWebhook(eventName, payload)
	if err != nil {
		return GateResult{}, invalid("ci.gate", "%v", err)
	}
	if repo := strings.TrimSpace(firstNonEmpty(req.Repository, event.Repository, r.env("GITHUB_REPOSITORY"))); repo != "" {
		if _, err := intake.RepositoryPath(repo); err != nil {
			return GateResult{}, invalid("ci.gate", "repository: %v", err)
		}
		event.Repository = repo
	}
	if runID := strings.TrimSpace(firstNonEmpty(req.RunID, r.env("GITHUB_RUN_ID"))); runID != "" {
		event.RunID = runID
	}
	if req.PRNumber > 0 {
		event.IssueNumber = 0
		event.PRNumber = req.PRNumber
	}
	decision := intake.EvaluateGate(event)
	result := GateResult{
		ShouldRun:        decision.ShouldRun,
		ConcurrencyGroup: decision.ConcurrencyGroup,
		Trigger:          decision.Trigger,
		PRNumber:         decision.PRNumber,
		CancelInFlight:   decision.CancelInFlight,
	}
	if !req.ResolveHead {
		return result, nil
	}
	client, err := r.githubClient()
	if err != nil {
		return result, wrapClass(err, review.ClassInvalidRequest, "ci.gate")
	}
	resolved, err := intake.ResolveHead(ctx, client, event.Repository, event)
	if err != nil {
		return result, review.WrapError(review.ClassUnavailable, "ci.gate.head", err)
	}
	result.HeadSHA = resolved.SHA
	result.HeadRepository = resolved.Repository
	result.Fork = resolved.Fork
	result.Trusted = resolved.Trusted
	result.CheckoutRef = resolved.CheckoutRef
	return result, nil
}

// Debounce evaluates the same-head synchronize debounce rule. API lookup
// failures never skip a review.
func (r *Runner) Debounce(ctx context.Context, req DebounceRequest) (DebounceResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	eventName := strings.TrimSpace(req.EventName)
	if eventName == "" {
		eventName = r.env("GITHUB_EVENT_NAME")
	}
	event, err := r.parseEvent(eventName, req.EventPath, req.EventData)
	if err != nil {
		return DebounceResult{}, err
	}
	repo := strings.TrimSpace(firstNonEmpty(req.Repository, event.Repository, r.env("GITHUB_REPOSITORY")))
	if _, err := intake.RepositoryPath(repo); err != nil {
		return DebounceResult{}, invalid("ci.debounce", "repository: %v", err)
	}
	prNumber := req.PRNumber
	if prNumber <= 0 {
		prNumber = event.Number()
	}
	if prNumber <= 0 {
		return DebounceResult{}, invalid("ci.debounce", "PR number is required")
	}
	headSHA := strings.TrimSpace(firstNonEmpty(req.HeadSHA, event.HeadSHA, r.env("PR_REVIEW_HEAD_SHA")))
	runID := strings.TrimSpace(firstNonEmpty(req.RunID, r.env("GITHUB_RUN_ID")))
	client, err := r.githubClient()
	if err != nil {
		return DebounceResult{}, wrapClass(err, review.ClassInvalidRequest, "ci.debounce")
	}
	window := intake.DefaultDebounceWindow
	if req.WindowMinutes > 0 {
		window = time.Duration(req.WindowMinutes) * time.Minute
	}
	decision := intake.Debounce(ctx, client, intake.ActiveRunQuery{
		Repository:   repo,
		PRNumber:     prNumber,
		SelfRunID:    runID,
		WorkflowPath: req.WorkflowPath,
		Window:       window,
		HeadSHA:      headSHA,
		Now:          r.opts.Now().UTC(),
	})
	return DebounceResult(decision), nil
}

func (r *Runner) eventPayload(path string, data []byte) ([]byte, error) {
	if data != nil {
		if len(data) > MaxEventBytes {
			return nil, invalid("ci.event", "event payload exceeds size limit")
		}
		return append([]byte(nil), data...), nil
	}
	if strings.TrimSpace(path) == "" {
		path = r.env("GITHUB_EVENT_PATH")
	}
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, invalid("ci.event", "read event payload: %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, invalid("ci.event", "event payload must be a regular file")
	}
	if info.Size() > MaxEventBytes {
		return nil, invalid("ci.event", "event payload exceeds size limit")
	}
	data, err = os.ReadFile(path)
	if err != nil {
		return nil, invalid("ci.event", "read event payload: %v", err)
	}
	if len(data) > MaxEventBytes {
		return nil, invalid("ci.event", "event payload exceeds size limit")
	}
	return data, nil
}

func (r *Runner) parseEvent(eventName, path string, data []byte) (intake.Event, error) {
	if eventName == "" {
		eventName = r.env("GITHUB_EVENT_NAME")
	}
	if eventName == "" {
		return intake.Event{}, invalid("ci.event", "event name is required")
	}
	payload, err := r.eventPayload(path, data)
	if err != nil {
		return intake.Event{}, err
	}
	event, err := intake.ParseWebhook(eventName, payload)
	if err != nil {
		return intake.Event{}, invalid("ci.event", "%v", err)
	}
	if event.Repository == "" {
		event.Repository = r.env("GITHUB_REPOSITORY")
	}
	return event, nil
}

func parseDispatchApprovalPolicy(eventName string, payload []byte) (string, error) {
	if eventName != intake.EventWorkflowDispatch || len(payload) == 0 {
		return "", nil
	}
	var raw struct {
		Inputs map[string]json.RawMessage `json:"inputs"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return "", fmt.Errorf("decode dispatch inputs: %w", err)
	}
	value, ok := raw.Inputs["approval_policy"]
	if !ok {
		return "", nil
	}
	var text string
	if err := json.Unmarshal(value, &text); err != nil || strings.ContainsAny(text, "\x00\r\n") {
		return "", fmt.Errorf("invalid approval_policy input")
	}
	if strings.TrimSpace(text) == "" {
		return "", nil
	}
	policy, err := publish.NormalizeApprovalPolicy(text)
	if err != nil {
		return "", fmt.Errorf("invalid approval_policy input: %w", err)
	}
	return string(policy), nil
}

func parseDispatchReviewers(eventName string, payload []byte) ([]string, error) {
	if eventName != intake.EventWorkflowDispatch || len(payload) == 0 {
		return nil, nil
	}
	var raw struct {
		Inputs map[string]json.RawMessage `json:"inputs"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, fmt.Errorf("decode dispatch inputs: %w", err)
	}
	value, ok := raw.Inputs["reviewers"]
	if !ok {
		return nil, nil
	}
	var rawValue any
	if err := json.Unmarshal(value, &rawValue); err != nil {
		return nil, fmt.Errorf("invalid reviewers input")
	}
	var items []string
	switch typed := rawValue.(type) {
	case nil:
		return nil, nil
	case string:
		for _, part := range strings.FieldsFunc(typed, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				items = append(items, trimmed)
			}
		}
	case []any:
		for _, item := range typed {
			text, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("invalid reviewers input")
			}
			if trimmed := strings.TrimSpace(text); trimmed != "" {
				items = append(items, trimmed)
			}
		}
	default:
		return nil, fmt.Errorf("invalid reviewers input")
	}
	if len(items) == 0 {
		return nil, nil
	}
	if _, err := publish.ParseReviewers(items); err != nil {
		return nil, fmt.Errorf("invalid reviewers input: %w", err)
	}
	return items, nil
}

func (r *Runner) eventIdentity() (string, int) {
	repo := strings.TrimSpace(r.env("GITHUB_REPOSITORY"))
	prNumber, _ := strconv.Atoi(strings.TrimSpace(r.env("MINAO_CI_PR_NUMBER")))
	eventName := r.env("GITHUB_EVENT_NAME")
	if eventName != "" {
		if event, err := r.parseEvent(eventName, "", nil); err == nil {
			if event.Repository != "" {
				repo = event.Repository
			}
			if event.Number() > 0 {
				prNumber = event.Number()
			}
		}
	}
	if _, err := intake.RepositoryPath(repo); err != nil {
		return "", 0
	}
	return repo, prNumber
}

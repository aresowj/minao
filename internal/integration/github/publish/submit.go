package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/review"
)

// ReviewEvent is the GitHub pull-request review event.
type ReviewEvent string

const (
	EventApprove        ReviewEvent = "APPROVE"
	EventComment        ReviewEvent = "COMMENT"
	EventRequestChanges ReviewEvent = "REQUEST_CHANGES"
)

// Valid reports whether e is a known GitHub review event.
func (e ReviewEvent) Valid() bool {
	switch e {
	case EventApprove, EventComment, EventRequestChanges:
		return true
	default:
		return false
	}
}

// NormalizeReviewEvent canonicalizes a review event string.
func NormalizeReviewEvent(value string) (ReviewEvent, error) {
	event := ReviewEvent(strings.ToUpper(strings.TrimSpace(value)))
	if !event.Valid() {
		return "", invalidError("NormalizeReviewEvent", "unsupported review event %q", value)
	}
	return event, nil
}

// EventForVerdict maps a review verdict to its GitHub review event. Unknown
// verdicts and non-blocking comments map to COMMENT, never approval.
func EventForVerdict(verdict review.Verdict) ReviewEvent {
	switch verdict {
	case review.VerdictPass:
		return EventApprove
	case review.VerdictChangesRequested:
		return EventRequestChanges
	default:
		return EventComment
	}
}

// SubmitRequest is one PR review submission bound to the exact reviewed SHA.
type SubmitRequest struct {
	Repository string      `json:"repository"`
	PRNumber   int         `json:"pr_number"`
	HeadSHA    string      `json:"head_sha"`
	Body       string      `json:"body"`
	Event      ReviewEvent `json:"event"`
	MaxBytes   int         `json:"max_bytes,omitempty"`
	// Comments attaches validated structured findings to changed lines of the
	// exact reviewed commit. The review body still carries the summary fallback.
	Comments []InlineComment `json:"comments,omitempty"`
	// Redactor masks caller-known private details before posting. Built-in
	// credential masking always runs.
	Redactor Redactor `json:"-"`
}

// SubmitOutcome describes what GitHub accepted for a submission.
type SubmitOutcome struct {
	ReviewID       int64       `json:"review_id,omitempty"`
	Author         string      `json:"author,omitempty"`
	RequestedEvent ReviewEvent `json:"requested_event"`
	SubmittedEvent ReviewEvent `json:"submitted_event,omitempty"`
	Fallback       bool        `json:"fallback,omitempty"`
	InlineFallback bool        `json:"inline_fallback,omitempty"`
	Truncated      bool        `json:"truncated,omitempty"`
}

type reviewResponse struct {
	ID   int64 `json:"id"`
	User *struct {
		Login string `json:"login"`
	} `json:"user"`
}

func parseReviewResponse(body []byte) (int64, string) {
	var parsed reviewResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return 0, ""
	}
	author := ""
	if parsed.User != nil {
		author = strings.TrimSpace(parsed.User.Login)
	}
	return parsed.ID, author
}

func isEventRejection(err error) bool {
	var httpErr *intake.HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	return httpErr.StatusCode == http.StatusBadRequest || httpErr.StatusCode == http.StatusUnprocessableEntity
}

func isAmbiguousError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var httpErr *intake.HTTPError
	if !errors.As(err, &httpErr) {
		return true
	}
	switch httpErr.StatusCode {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooEarly, http.StatusTooManyRequests:
		return true
	}
	return httpErr.StatusCode >= 500
}

type reviewPayload struct {
	Body     string          `json:"body"`
	Event    ReviewEvent     `json:"event"`
	CommitID string          `json:"commit_id"`
	Comments []InlineComment `json:"comments,omitempty"`
}

func marshalReviewPayload(body string, event ReviewEvent, commitID string, comments []InlineComment) ([]byte, error) {
	return marshalJSON(reviewPayload{
		Body:     body,
		Event:    event,
		CommitID: commitID,
		Comments: comments,
	})
}

// SubmitReview verifies that the PR still points at req.HeadSHA, pins every
// review POST (including rejection and summary-only fallbacks) to that exact
// commit_id, truncates the body and redacted inline comment bodies, and
// submits the review. A definitive rejection of a non-COMMENT event is retried
// once as COMMENT; a definitive rejection with inline comments is retried once
// without inline comments so summary fallback remains available; ambiguous
// POSTs are never replayed. The review stamp is not part of the review body,
// and the Minao ownership marker is always its first line.
func SubmitReview(ctx context.Context, client *intake.Client, req SubmitRequest) (SubmitOutcome, error) {
	event, err := NormalizeReviewEvent(string(req.Event))
	if err != nil {
		return SubmitOutcome{}, err
	}
	outcome := SubmitOutcome{RequestedEvent: event}
	if client == nil {
		return outcome, invalidError("SubmitReview", "client is required")
	}
	if req.PRNumber <= 0 {
		return outcome, invalidError("SubmitReview", "PR number must be positive")
	}
	prefix, err := intake.RepositoryPath(strings.TrimSpace(req.Repository))
	if err != nil {
		return outcome, invalidError("SubmitReview", "repository: %v", err)
	}
	if !intake.ValidCommitSHA(req.HeadSHA) {
		return outcome, invalidError("SubmitReview", "head SHA must be a 40- or 64-character lowercase commit id")
	}
	maxBytes := req.MaxBytes
	if maxBytes == 0 {
		maxBytes = MaxReviewBytes
	}
	if maxBytes < 1 {
		return outcome, invalidError("SubmitReview", "max bytes must be positive")
	}
	if err := validateInlineComments(req.Comments); err != nil {
		return outcome, err
	}

	pr, err := intake.FetchPullRequest(ctx, client, req.Repository, req.PRNumber)
	if err != nil {
		return outcome, publishError("verify PR head", err)
	}
	if pr.HeadSHA != req.HeadSHA {
		return outcome, publishError("verify PR head", fmt.Errorf("%w: expected %s, PR now has %s", ErrHeadMoved, req.HeadSHA, pr.HeadSHA))
	}

	comments := make([]InlineComment, 0, len(req.Comments))
	for _, comment := range req.Comments {
		comment.Body = redactText(comment.Body, req.Redactor)
		comment.Body, _ = truncateBody(comment.Body, MaxInlineCommentBytes, TruncatedInlineCommentNotice)
		comments = append(comments, comment)
	}
	markedBody := withOwnershipMarker(redactText(req.Body, req.Redactor))
	body, truncated := truncateReviewBody(markedBody, maxBytes, TruncatedReviewNotice)
	outcome.Truncated = truncated
	path := fmt.Sprintf("%s/pulls/%d/reviews", prefix, req.PRNumber)

	submit := func(bodyText string, ev ReviewEvent, includeComments bool) (intake.Response, error) {
		var payloadComments []InlineComment
		if includeComments {
			payloadComments = comments
		}
		payload, err := marshalReviewPayload(stripReviewBodySentinel(bodyText), ev, req.HeadSHA, payloadComments)
		if err != nil {
			return intake.Response{}, err
		}
		return client.Do(ctx, intake.Request{
			Method:      http.MethodPost,
			Path:        path,
			Body:        payload,
			MaxAttempts: 1,
		})
	}
	finish := func(resp intake.Response, ev ReviewEvent) (SubmitOutcome, error) {
		outcome.SubmittedEvent = ev
		outcome.ReviewID, outcome.Author = parseReviewResponse(resp.Body)
		return outcome, nil
	}

	resp, err := submit(body, event, len(comments) > 0)
	if err == nil {
		return finish(resp, event)
	}
	outcome.SubmittedEvent = event
	if !isEventRejection(err) {
		if isAmbiguousError(err) {
			err = fmt.Errorf("%w: %w", ErrAmbiguousSubmission, err)
		}
		return outcome, publishError("submit review", err)
	}

	// A definitive rejection with inline comments may be caused by the comment
	// payload. Retry the same event once without inline comments so the
	// structured summary fallback body can still be published.
	rejectCause := err
	if len(comments) > 0 {
		summaryResp, summaryErr := submit(body, event, false)
		if summaryErr == nil {
			outcome.InlineFallback = true
			return finish(summaryResp, event)
		}
		if isAmbiguousError(summaryErr) {
			summaryErr = fmt.Errorf("%w: %w", ErrAmbiguousSubmission, summaryErr)
			rejectErr := fmt.Errorf("%w: %s rejected: %w", ErrReviewRejected, event, rejectCause)
			return outcome, publishError("submit review", errors.Join(rejectErr, summaryErr))
		}
		if !isEventRejection(summaryErr) {
			return outcome, publishError("submit review", errors.Join(
				fmt.Errorf("%w: %s rejected: %w", ErrReviewRejected, event, rejectCause), summaryErr))
		}
		rejectCause = summaryErr
		outcome.InlineFallback = true
	}
	if event != EventComment {
		fallbackBody := renderFallbackReviewBody(body, event, EventComment)
		var fallbackTruncated bool
		fallbackBody, fallbackTruncated = truncateReviewBody(fallbackBody, maxBytes, TruncatedReviewNotice)
		if fallbackTruncated {
			outcome.Truncated = true
		}
		fallbackResp, fallbackErr := submit(fallbackBody, EventComment, false)
		outcome.SubmittedEvent = EventComment
		if fallbackErr != nil {
			rejectErr := fmt.Errorf("%w: %s rejected: %w", ErrReviewRejected, event, rejectCause)
			if isAmbiguousError(fallbackErr) {
				fallbackErr = fmt.Errorf("%w: %w", ErrAmbiguousSubmission, fallbackErr)
			}
			return outcome, publishError("submit review", errors.Join(rejectErr, fallbackErr))
		}
		outcome.Fallback = true
		outcome.SubmittedEvent = EventComment
		return finish(fallbackResp, EventComment)
	}
	rejectErr := fmt.Errorf("%w: %s rejected: %w", ErrReviewRejected, event, rejectCause)
	return outcome, publishError("submit review", rejectErr)
}

// DismissOutcome reports which stale reviews were dismissed.
type DismissOutcome struct {
	Dismissed int     `json:"dismissed"`
	ReviewIDs []int64 `json:"review_ids,omitempty"`
}

// DismissOptions supplies the explicit verified resolution context required
// before any prior blocker can be retired.
type DismissOptions struct {
	// ApprovingReviewID is the exact Minao review submitted for this verified
	// resolution. Only earlier reviews in the PR review list are eligible.
	ApprovingReviewID int64
	// HeadSHA is the reviewed head commit. Dismissal fails closed if the PR
	// head no longer matches it.
	HeadSHA string
}

const dismissalMessage = "Superseded by a verified Minao review resolution."

type listedReview struct {
	ID       int64
	Login    string
	State    string
	Body     string
	CommitID string
}

// DismissSuperseded retires earlier CHANGES_REQUESTED reviews that are both
// authored by the automated review bot and explicitly Minao-owned (carrying
// the ownership marker on their first line). It requires explicit options
// naming the approving review and reviewed head: dismissal fails closed if
// that context is missing, the PR head moved, the approving review cannot be
// located in review order, its ownership/commit is uncertain, or an eligible
// blocker lacks trustworthy commit context. Reviews from other workflows using
// the shared bot identity, human reviews, approved reviews, newer reviews, and
// same-head blockers are never dismissed.
func DismissSuperseded(ctx context.Context, client *intake.Client, repository string, prNumber int, reviewer string, options ...DismissOptions) (DismissOutcome, error) {
	var outcome DismissOutcome
	reviewer = strings.TrimSpace(reviewer)
	if !strings.EqualFold(reviewer, intake.ReviewBotLogin) {
		return outcome, publishError("dismiss superseded", fmt.Errorf("%w: %q", ErrUntrustedReviewer, reviewer))
	}
	if client == nil {
		return outcome, invalidError("DismissSuperseded", "client is required")
	}
	if prNumber <= 0 {
		return outcome, invalidError("DismissSuperseded", "PR number must be positive")
	}
	repository = strings.TrimSpace(repository)
	prefix, err := intake.RepositoryPath(repository)
	if err != nil {
		return outcome, invalidError("DismissSuperseded", "repository: %v", err)
	}
	if len(options) != 1 {
		return outcome, publishError("dismiss superseded", fmt.Errorf("%w: explicit approving review context is required", ErrUncertainReviewContext))
	}
	opts := options[0]
	if opts.ApprovingReviewID <= 0 || !intake.ValidCommitSHA(opts.HeadSHA) {
		return outcome, publishError("dismiss superseded", fmt.Errorf("%w: approving review id and reviewed head are required", ErrUncertainReviewContext))
	}
	pr, err := intake.FetchPullRequest(ctx, client, repository, prNumber)
	if err != nil {
		return outcome, publishError("verify PR head", err)
	}
	if pr.HeadSHA != opts.HeadSHA {
		return outcome, publishError("verify PR head", fmt.Errorf("%w: expected %s, PR now has %s", ErrHeadMoved, opts.HeadSHA, pr.HeadSHA))
	}

	var reviews []listedReview
	err = client.GetPages(ctx, fmt.Sprintf("%s/pulls/%d/reviews", prefix, prNumber), func(resp intake.Response) error {
		var page []struct {
			ID   int64 `json:"id"`
			User *struct {
				Login string `json:"login"`
			} `json:"user"`
			State    string `json:"state"`
			Body     string `json:"body"`
			CommitID string `json:"commit_id"`
		}
		if err := json.Unmarshal(resp.Body, &page); err != nil {
			return fmt.Errorf("decode PR reviews: %w", err)
		}
		for _, item := range page {
			login := ""
			if item.User != nil {
				login = strings.TrimSpace(item.User.Login)
			}
			reviews = append(reviews, listedReview{
				ID:       item.ID,
				Login:    login,
				State:    item.State,
				Body:     item.Body,
				CommitID: item.CommitID,
			})
		}
		return nil
	})
	if err != nil {
		return outcome, publishError("list PR reviews", err)
	}
	verifyHead := func() error {
		pr, err := intake.FetchPullRequest(ctx, client, repository, prNumber)
		if err != nil {
			return publishError("verify PR head", err)
		}
		if pr.HeadSHA != opts.HeadSHA {
			return publishError("verify PR head", fmt.Errorf("%w: expected %s, PR now has %s", ErrHeadMoved, opts.HeadSHA, pr.HeadSHA))
		}
		return nil
	}
	if err := verifyHead(); err != nil {
		return outcome, err
	}
	currentIndex := -1
	for i, item := range reviews {
		if item.ID != opts.ApprovingReviewID {
			continue
		}
		if currentIndex >= 0 {
			return outcome, publishError("dismiss superseded", fmt.Errorf("%w: approving review %d appears more than once", ErrUncertainReviewContext, opts.ApprovingReviewID))
		}
		currentIndex = i
	}
	if currentIndex < 0 {
		return outcome, publishError("dismiss superseded", fmt.Errorf("%w: approving review %d is missing from the PR review list", ErrUncertainReviewContext, opts.ApprovingReviewID))
	}
	current := reviews[currentIndex]
	if !strings.EqualFold(current.Login, intake.ReviewBotLogin) {
		return outcome, publishError("dismiss superseded", fmt.Errorf("%w: approving review %d is not authored by the automated reviewer", ErrUncertainReviewContext, opts.ApprovingReviewID))
	}
	if current.State != "APPROVED" {
		return outcome, publishError("dismiss superseded", fmt.Errorf("%w: approving review %d is not in an approved state", ErrUncertainReviewContext, opts.ApprovingReviewID))
	}
	if !intake.ValidCommitSHA(current.CommitID) || current.CommitID != opts.HeadSHA {
		return outcome, publishError("dismiss superseded", fmt.Errorf("%w: approving review %d is not pinned to the reviewed head", ErrUncertainReviewContext, opts.ApprovingReviewID))
	}

	var stale []int64
	for _, item := range reviews[:currentIndex] {
		if item.ID <= 0 || !strings.EqualFold(item.Login, intake.ReviewBotLogin) {
			continue
		}
		if item.State != "CHANGES_REQUESTED" || !IsMinaoOwnedReviewBody(item.Body) {
			continue
		}
		if !intake.ValidCommitSHA(item.CommitID) {
			return outcome, publishError("dismiss superseded", fmt.Errorf("%w: Minao blocker review %d has no trusted commit context", ErrUncertainReviewContext, item.ID))
		}
		if item.CommitID == opts.HeadSHA {
			// A blocker on the reviewed head itself is not superseded by this approval.
			continue
		}
		stale = append(stale, item.ID)
	}
	payload, err := marshalJSON(struct {
		Message string `json:"message"`
		Event   string `json:"event"`
	}{Message: dismissalMessage, Event: "DISMISS"})
	if err != nil {
		return outcome, publishError("encode dismissal", err)
	}
	for i, id := range stale {
		if i > 0 {
			if err := verifyHead(); err != nil {
				return outcome, err
			}
		}
		path := fmt.Sprintf("%s/pulls/%d/reviews/%d/dismissals", prefix, prNumber, id)
		if _, err := client.Do(ctx, intake.Request{
			Method: http.MethodPut,
			Path:   path,
			Body:   payload,
		}); err != nil {
			return outcome, publishError("dismiss superseded", fmt.Errorf("review %d: %w", id, err))
		}
		outcome.Dismissed++
		outcome.ReviewIDs = append(outcome.ReviewIDs, id)
	}
	return outcome, nil
}

// PublisherOptions configures the review publisher. ExpectedHeadSHA is
// mandatory because publication re-checks the exact reviewed commit.
type PublisherOptions struct {
	Client          *intake.Client
	Repository      string
	PRNumber        int
	ExpectedHeadSHA string
	Metadata        RunMetadata
	StatusHandle    StatusHandle
	MaxStatusBytes  int
	MaxReviewBytes  int
	// ApprovalPolicy defaults to advisory (pass -> COMMENT and never retire
	// blockers). ApprovalPolicyApprove is required before submitting APPROVE.
	ApprovalPolicy ApprovalPolicy
	// Reviewers are explicit --reviewer specs (@login or @org/team). They are
	// only requested when publication is already authorized and never on sync.
	Reviewers []string
	Trigger   string
	Actor     string
	// Redactor masks caller-known private details before posting review bodies
	// and status comments and in recorded Failure.Message values. Built-in
	// credential masking always runs.
	Redactor Redactor
}

// PublishOutcome separates the AI review result from optional human reviewer
// request details so a human-request failure cannot discard AI results.
type PublishOutcome struct {
	ReviewResult    review.ReviewResult `json:"review_result"`
	ReviewSubmitted bool                `json:"review_submitted"`
	ReviewID        int64               `json:"review_id,omitempty"`
	Author          string              `json:"author,omitempty"`
	RequestedEvent  ReviewEvent         `json:"requested_event,omitempty"`
	SubmittedEvent  ReviewEvent         `json:"submitted_event,omitempty"`
	Fallback        bool                `json:"fallback,omitempty"`
	InlineFallback  bool                `json:"inline_fallback,omitempty"`
	Truncated       bool                `json:"truncated,omitempty"`
	Dismissed       int                 `json:"dismissed,omitempty"`
	DismissalFailed bool                `json:"dismissal_failed,omitempty"`
	StatusUpdated   bool                `json:"status_updated"`
	Humans          *ReviewerOutcome    `json:"humans,omitempty"`
}

// Publisher maintains one status comment and submits a review result.
type Publisher struct {
	client          *intake.Client
	repository      string
	prNumber        int
	expectedHeadSHA string
	metadata        RunMetadata
	status          *StatusWriter
	maxReviewBytes  int
	approvalPolicy  ApprovalPolicy
	reviewers       []string
	trigger         string
	actor           string
	requester       *ReviewerRequester
	redactor        Redactor
}

// NewPublisher validates core publication options.
func NewPublisher(opts PublisherOptions) (*Publisher, error) {
	if opts.Client == nil {
		return nil, invalidError("NewPublisher", "client is required")
	}
	if _, err := intake.RepositoryPath(strings.TrimSpace(opts.Repository)); err != nil {
		return nil, invalidError("NewPublisher", "repository: %v", err)
	}
	if opts.PRNumber <= 0 {
		return nil, invalidError("NewPublisher", "PR number must be positive")
	}
	if !intake.ValidCommitSHA(opts.ExpectedHeadSHA) {
		return nil, invalidError("NewPublisher", "expected head SHA must be a 40- or 64-character lowercase commit id")
	}
	maxReviewBytes := opts.MaxReviewBytes
	if maxReviewBytes == 0 {
		maxReviewBytes = MaxReviewBytes
	}
	if maxReviewBytes < 1 {
		return nil, invalidError("NewPublisher", "max review bytes must be positive")
	}
	approvalPolicy, err := normalizeApprovalPolicy(opts.ApprovalPolicy)
	if err != nil {
		return nil, err
	}
	status, err := NewStatusWriter(StatusWriterOptions{
		Client:     opts.Client,
		Repository: opts.Repository,
		PRNumber:   opts.PRNumber,
		Handle:     opts.StatusHandle,
		Metadata:   opts.Metadata,
		MaxBytes:   opts.MaxStatusBytes,
		Redactor:   opts.Redactor,
	})
	if err != nil {
		return nil, err
	}
	requester, err := NewReviewerRequester(ReviewerRequesterOptions{
		Client:     opts.Client,
		Repository: opts.Repository,
		PRNumber:   opts.PRNumber,
		Actor:      opts.Actor,
		Redactor:   opts.Redactor,
	})
	if err != nil {
		return nil, err
	}
	return &Publisher{
		client:          opts.Client,
		repository:      strings.TrimSpace(opts.Repository),
		prNumber:        opts.PRNumber,
		expectedHeadSHA: opts.ExpectedHeadSHA,
		metadata:        opts.Metadata,
		status:          status,
		maxReviewBytes:  maxReviewBytes,
		approvalPolicy:  approvalPolicy,
		reviewers:       append([]string(nil), opts.Reviewers...),
		trigger:         opts.Trigger,
		actor:           opts.Actor,
		requester:       requester,
		redactor:        opts.Redactor,
	}, nil
}

// Handle returns the durable status-comment handle.
func (p *Publisher) Handle() StatusHandle {
	if p == nil || p.status == nil {
		return StatusHandle{}
	}
	return p.status.Handle()
}

// SetMetadata changes the active attempt metadata for later status updates.
func (p *Publisher) SetMetadata(meta RunMetadata) {
	if p == nil || p.status == nil {
		return
	}
	p.metadata = mergeRunMetadata(p.metadata, meta)
	p.status.SetMetadata(meta)
}

func (p *Publisher) effectiveMetadata(meta RunMetadata) RunMetadata {
	return mergeRunMetadata(p.metadata, meta)
}

// Start posts the in-progress status, or updates the tracked status comment.
func (p *Publisher) Start(ctx context.Context) error {
	if p == nil || p.status == nil {
		return invalidError("Publisher.Start", "publisher is not initialized")
	}
	return p.status.Finalize(ctx, StatusReport{
		Kind:     StatusInProgress,
		Metadata: p.metadata,
	}, "")
}

// Finalize writes a terminal status report without adding a review stamp.
func (p *Publisher) Finalize(ctx context.Context, report StatusReport, stampSHA string) error {
	if p == nil || p.status == nil {
		return invalidError("Publisher.Finalize", "publisher is not initialized")
	}
	report.Metadata = p.effectiveMetadata(report.Metadata)
	return p.status.Finalize(ctx, report, stampSHA)
}

// Fail finalizes the status comment as failed.
func (p *Publisher) Fail(ctx context.Context, exitCode int, reason string) error {
	return p.Finalize(ctx, StatusReport{
		Kind:     StatusFailed,
		ExitCode: exitCode,
		Reason:   reason,
	}, "")
}

// Cancel finalizes the status comment as cancelled.
func (p *Publisher) Cancel(ctx context.Context) error {
	return p.Finalize(ctx, StatusReport{Kind: StatusCancelled}, "")
}

// Publish implements review.Publisher. Detailed sub-results are available via
// PublishWithOutcome.
func (p *Publisher) Publish(ctx context.Context, request review.ReviewRequest, result review.ReviewResult) error {
	_, err := p.PublishWithOutcome(ctx, request, result)
	return err
}

// PublishWithOutcome submits a completed result as a PR review and finalizes
// the status comment, or records a failed/skipped result in the status comment
// without approving. Publication is advisory by default: only an explicit
// trusted approval policy may submit APPROVE, and only a successful pinned
// approved review may retire explicitly Minao-owned earlier blockers. Optional
// human reviewer failures are returned separately after the AI result is
// published and stamped.
func (p *Publisher) PublishWithOutcome(ctx context.Context, request review.ReviewRequest, result review.ReviewResult) (PublishOutcome, error) {
	var outcome PublishOutcome
	if p == nil || p.client == nil || p.status == nil {
		return outcome, invalidError("Publisher.Publish", "publisher is not initialized")
	}
	if err := request.Validate(); err != nil {
		return outcome, newPartialError(StageValidate, err)
	}
	normalized := result.Normalize()
	if err := normalized.Validate(); err != nil {
		return outcome, newPartialError(StageValidate, err)
	}
	outcome.ReviewResult = normalized
	limitations := publicationLimitations(result, normalized, p.approvalPolicy)

	if normalized.Status != review.StatusCompleted {
		kind := StatusFailed
		if normalized.Status == review.StatusSkipped {
			kind = StatusSkipped
		}
		reason := strings.TrimSpace(normalized.Summary)
		if reason == "" {
			reason = "review did not complete"
		}
		if err := p.Finalize(ctx, StatusReport{Kind: kind, Reason: reason, Limitations: limitations}, ""); err != nil {
			return outcome, newPartialError(StageStatus, err)
		}
		outcome.StatusUpdated = true
		return outcome, nil
	}

	event := EventForVerdictWithPolicy(normalized.Verdict, p.approvalPolicy)
	outcome.RequestedEvent = event
	body := renderReviewBody(normalized, event, limitations)
	comments, planErr := PlanInlineComments(ctx, p.client, p.repository, p.prNumber, p.expectedHeadSHA, normalized.Findings)
	if planErr != nil {
		if errors.Is(planErr, ErrHeadMoved) {
			return p.finishSubmissionFailure(ctx, &outcome, SubmitOutcome{RequestedEvent: event}, event, planErr, limitations)
		}
		// Inline comments are best-effort; the structured findings summary in
		// the review body remains the fallback when changed-line context fails.
		comments = nil
	}
	submitted, err := SubmitReview(ctx, p.client, SubmitRequest{
		Repository: p.repository,
		PRNumber:   p.prNumber,
		HeadSHA:    p.expectedHeadSHA,
		Body:       body,
		Event:      event,
		Comments:   comments,
		MaxBytes:   p.maxReviewBytes,
		Redactor:   p.redactor,
	})
	if err != nil {
		return p.finishSubmissionFailure(ctx, &outcome, submitted, event, err, limitations)
	}
	outcome.RequestedEvent = submitted.RequestedEvent
	outcome.SubmittedEvent = submitted.SubmittedEvent
	outcome.ReviewID = submitted.ReviewID
	outcome.Author = submitted.Author
	outcome.Fallback = submitted.Fallback
	outcome.InlineFallback = submitted.InlineFallback
	outcome.Truncated = submitted.Truncated
	outcome.ReviewSubmitted = true
	if submitted.InlineFallback {
		limitations = appendUniqueLimitation(limitations, "Inline comments were rejected by GitHub; findings remain in the review summary.")
	}
	if submitted.Fallback {
		limitations = appendUniqueLimitation(limitations, fallbackEventLimitation(event, submitted.SubmittedEvent))
	}

	var dismissalErr error
	// Only an explicitly enabled approval policy, a normalized Approved result,
	// and a successful non-fallback APPROVE submission to the pinned commit may
	// retire earlier Minao-owned blockers. COMMENT, fallback, and incomplete
	// evidence never clear prior blockers.
	if !submitted.Fallback &&
		submitted.SubmittedEvent == EventApprove &&
		event == EventApprove &&
		p.approvalPolicy == ApprovalPolicyApprove &&
		normalized.Approved() {
		if outcome.ReviewID <= 0 || !strings.EqualFold(strings.TrimSpace(outcome.Author), intake.ReviewBotLogin) {
			dismissalErr = publishError("dismiss superseded", fmt.Errorf("%w: approving review identity is missing or not the automated reviewer", ErrUncertainReviewContext))
			outcome.DismissalFailed = true
		} else {
			dismissed, derr := DismissSuperseded(ctx, p.client, p.repository, p.prNumber, intake.ReviewBotLogin, DismissOptions{
				ApprovingReviewID: outcome.ReviewID,
				HeadSHA:           p.expectedHeadSHA,
			})
			outcome.Dismissed = dismissed.Dismissed
			if derr != nil {
				dismissalErr = derr
				outcome.DismissalFailed = true
			}
		}
	}

	verdictLabel := string(outcome.RequestedEvent)
	submittedLabel := string(outcome.SubmittedEvent)
	if submittedLabel == "" {
		submittedLabel = verdictLabel
	}
	statusErr := p.Finalize(ctx, StatusReport{
		Kind:            StatusCompleted,
		Verdict:         verdictLabel,
		SubmittedEvent:  submittedLabel,
		Limitations:     limitations,
		Dismissed:       outcome.Dismissed,
		DismissalFailed: outcome.DismissalFailed,
	}, p.expectedHeadSHA)
	if statusErr != nil {
		failures := []Failure{newFailureWithRedactor(p.redactor, "status", "finalize completed status", statusErr)}
		if dismissalErr != nil {
			failures = append(failures, newFailureWithRedactor(p.redactor, "reviews", "dismiss superseded", dismissalErr))
		}
		return outcome, newPartialError(StageStatus, statusErr, failures...)
	}
	outcome.StatusUpdated = true

	var failures []Failure
	var primary error
	if dismissalErr != nil {
		primary = dismissalErr
		failures = append(failures, newFailureWithRedactor(p.redactor, "reviews", "dismiss superseded", dismissalErr))
	}
	if len(p.reviewers) > 0 {
		human, herr := p.requester.Request(ctx, ReviewerRequest{
			Repository: p.repository,
			PRNumber:   p.prNumber,
			HeadSHA:    p.expectedHeadSHA,
			Reviewers:  p.reviewers,
			Publish:    true,
			Trigger:    p.trigger,
			Actor:      p.actor,
		})
		outcome.Humans = &human
		if herr != nil {
			failures = append(failures, human.Failures...)
			if len(human.Failures) == 0 {
				failures = append(failures, newFailureWithRedactor(p.redactor, "human_reviewers", "request human reviewers", herr))
			}
			if primary == nil {
				primary = herr
			} else {
				primary = errors.Join(primary, herr)
			}
		}
	}
	if primary != nil {
		if dismissalErr == nil && outcome.Humans != nil {
			if partial, ok := primary.(*PartialError); ok && partial.Stage == StageHumanReviewers {
				return outcome, partial
			}
		}
		stage := StageDismissal
		if dismissalErr == nil {
			stage = StageHumanReviewers
		} else if len(p.reviewers) > 0 && outcome.Humans != nil && len(outcome.Humans.Failures) > 0 {
			stage = StagePartial
		}
		return outcome, newPartialError(stage, primary, failures...)
	}
	return outcome, nil
}

func (p *Publisher) finishSubmissionFailure(ctx context.Context, outcome *PublishOutcome, submitted SubmitOutcome, event ReviewEvent, submitErr error, limitations []string) (PublishOutcome, error) {
	if submitted.RequestedEvent == "" {
		submitted.RequestedEvent = event
	}
	outcome.RequestedEvent = submitted.RequestedEvent
	outcome.SubmittedEvent = submitted.SubmittedEvent
	outcome.ReviewID = submitted.ReviewID
	outcome.Author = submitted.Author
	outcome.Fallback = submitted.Fallback
	outcome.InlineFallback = submitted.InlineFallback
	outcome.Truncated = submitted.Truncated
	verdictLabel := string(outcome.RequestedEvent)
	submittedLabel := string(outcome.SubmittedEvent)
	if submittedLabel == "" {
		submittedLabel = verdictLabel
	}
	reason := ""
	if errors.Is(submitErr, ErrHeadMoved) {
		reason = "PR head moved from the reviewed commit; review was not submitted."
	}
	statusErr := p.Finalize(ctx, StatusReport{
		Kind:           StatusSubmitFailed,
		Verdict:        verdictLabel,
		SubmittedEvent: submittedLabel,
		Reason:         reason,
		Limitations:    limitations,
	}, "")
	outcome.StatusUpdated = statusErr == nil
	var failures []Failure
	if statusErr != nil {
		failures = append(failures, newFailureWithRedactor(p.redactor, "status", "finalize submit failure", statusErr))
	}
	return *outcome, newPartialError(StageReview, submitErr, failures...)
}

// Package publish implements GitHub PR review publication and explicit human
// reviewer requests for the standalone reviewer. All writes go through the
// intake API transport, are opt-in, and avoid replaying ambiguous POSTs.
package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/review"
)

const (
	// MaxStatusBytes leaves room under GitHub's 65536-byte comment limit for
	// the truncation notice and the review stamp.
	MaxStatusBytes = 60000
	// MaxReviewBytes matches the legacy review body cap.
	MaxReviewBytes = 60000
	// TruncatedStatusNotice is appended after a truncated status comment body.
	TruncatedStatusNotice = "\n\n_(Review output truncated to fit GitHub comment size limit.)_\n"
	// TruncatedReviewNotice is appended after a truncated PR review body.
	TruncatedReviewNotice = "\n\n_(Review output truncated to fit GitHub review size limit.)_\n"
)

// Sentinel errors returned (wrapped) by publication operations.
var (
	ErrInvalidRequest         = errors.New("github publish: invalid request")
	ErrHeadMoved              = errors.New("github publish: PR head did not match the reviewed commit")
	ErrReviewRejected         = errors.New("github publish: review event rejected")
	ErrAmbiguousSubmission    = errors.New("github publish: ambiguous write was not replayed")
	ErrUntrustedReviewer      = errors.New("github publish: stale dismissal restricted to the automated review bot")
	ErrUncertainReviewContext = errors.New("github publish: review ownership, order, or head context is uncertain")
	ErrStatusCreateBlocked    = errors.New("github publish: status comment creation failed earlier and will not be replayed")
	ErrSelfReview             = errors.New("github publish: cannot request review from self")
	ErrInvalidOrganization    = errors.New("github publish: team is outside the repository organization")
	ErrSynchronizeAutoRequest = errors.New("github publish: reviewer requests are not made on synchronize")
	ErrRequestReviewers       = errors.New("github publish: failed to request human reviewers")
)

// Failure stages carried by PartialError.
const (
	StageValidate       = "validate"
	StageStatus         = "status"
	StageReview         = "review"
	StageDismissal      = "dismissal"
	StageHumanReviewers = "human_reviewers"
	StagePartial        = "partial"
)

// Failure describes one independently failed item without embedding secrets.
type Failure struct {
	Target  string `json:"target,omitempty"`
	Op      string `json:"op,omitempty"`
	Message string `json:"message"`
	Err     error  `json:"-"`
}

func newFailure(target, op string, err error) Failure {
	return newFailureWithRedactor(nil, target, op, err)
}

func newFailureWithRedactor(redactor Redactor, target, op string, err error) Failure {
	msg := ""
	if err != nil {
		msg = redactText(err.Error(), redactor)
		if len(msg) > 512 {
			msg = msg[:512]
		}
	}
	return Failure{Target: target, Op: op, Message: msg, Err: err}
}

// PartialError reports a failure at one publication stage while preserving
// any earlier successful effects and per-target details.
type PartialError struct {
	Stage    string    `json:"stage"`
	Failures []Failure `json:"failures,omitempty"`
	Err      error     `json:"-"`
}

func (e *PartialError) Error() string {
	if e == nil {
		return "<nil>"
	}
	msg := ""
	if e.Err != nil {
		msg = e.Err.Error()
	} else if len(e.Failures) > 0 {
		msg = e.Failures[0].Message
	}
	if msg == "" {
		msg = "partial failure"
	}
	if len(e.Failures) > 1 {
		msg = fmt.Sprintf("%s (%d failures)", msg, len(e.Failures))
	}
	if e.Stage == "" {
		return "github publish: " + msg
	}
	return fmt.Sprintf("github publish: %s: %s", e.Stage, msg)
}

// Unwrap exposes the primary cause and every per-item cause for errors.Is/As.
func (e *PartialError) Unwrap() []error {
	if e == nil {
		return nil
	}
	errs := make([]error, 0, len(e.Failures)+1)
	if e.Err != nil {
		errs = append(errs, e.Err)
	}
	for _, failure := range e.Failures {
		if failure.Err != nil {
			errs = append(errs, failure.Err)
		}
	}
	return errs
}

func newPartialError(stage string, err error, failures ...Failure) *PartialError {
	filtered := make([]Failure, 0, len(failures))
	for _, failure := range failures {
		if failure.Target != "" || failure.Op != "" || failure.Message != "" || failure.Err != nil {
			filtered = append(filtered, failure)
		}
	}
	return &PartialError{Stage: stage, Failures: filtered, Err: err}
}

func invalidError(op, format string, args ...any) error {
	detail := fmt.Errorf(format, args...)
	return review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("%w: %w", ErrInvalidRequest, detail))
}

func publishError(op string, err error) error {
	if err == nil {
		return nil
	}
	return review.WrapError(review.ClassPublish, op, err)
}

func marshalJSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func truncateUTF8Prefix(value string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(value) <= maxBytes {
		return value
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

func truncateBody(body string, maxBytes int, notice string) (string, bool) {
	if maxBytes <= 0 || len(body) <= maxBytes {
		return body, false
	}
	return truncateUTF8Prefix(body, maxBytes) + notice, true
}

// TruncateStatusBody caps a status comment body and reports whether it was cut.
func TruncateStatusBody(body string) (string, bool) {
	return truncateBody(body, MaxStatusBytes, TruncatedStatusNotice)
}

// TruncateReviewBody caps a review body and reports whether it was cut.
func TruncateReviewBody(body string) (string, bool) {
	return truncateBody(body, MaxReviewBytes, TruncatedReviewNotice)
}

// RunMetadata identifies the attempt that owns a status comment.
type RunMetadata struct {
	Provider       string `json:"provider,omitempty"`
	Harness        string `json:"harness,omitempty"`
	Model          string `json:"model,omitempty"`
	Effort         string `json:"effort,omitempty"`
	WorkflowRunURL string `json:"workflow_run_url,omitempty"`
}

func (m RunMetadata) emptyIdentity() bool {
	return m.Provider == "" && m.Harness == "" && m.Model == "" && m.Effort == ""
}

func mergeRunMetadata(base, overlay RunMetadata) RunMetadata {
	out := base
	if overlay.Provider != "" {
		out.Provider = overlay.Provider
	}
	if overlay.Harness != "" {
		out.Harness = overlay.Harness
	}
	if overlay.Model != "" {
		out.Model = overlay.Model
	}
	if overlay.Effort != "" {
		out.Effort = overlay.Effort
	}
	if overlay.WorkflowRunURL != "" {
		out.WorkflowRunURL = overlay.WorkflowRunURL
	}
	return out
}

// StatusHandle is the durable identity of one PR status comment together with
// the active attempt metadata.
type StatusHandle struct {
	CommentID int64  `json:"comment_id"`
	Provider  string `json:"provider,omitempty"`
	Harness   string `json:"harness,omitempty"`
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
}

// StatusKind selects the exact status-comment lifecycle heading.
type StatusKind string

const (
	StatusInProgress   StatusKind = "in_progress"
	StatusCompleted    StatusKind = "completed"
	StatusSubmitFailed StatusKind = "submit_failed"
	StatusFailed       StatusKind = "failed"
	StatusTimedOut     StatusKind = "failed_or_timed_out"
	StatusInterrupted  StatusKind = "interrupted"
	StatusCancelled    StatusKind = "cancelled"
	StatusHandedOff    StatusKind = "handed_off"
	StatusSkipped      StatusKind = "skipped"
)

// StatusReport is the structured input for a status comment update.
type StatusReport struct {
	Kind            StatusKind  `json:"kind"`
	Metadata        RunMetadata `json:"metadata,omitempty"`
	Verdict         string      `json:"verdict,omitempty"`
	SubmittedEvent  string      `json:"submitted_event,omitempty"`
	Dismissed       int         `json:"dismissed,omitempty"`
	DismissalFailed bool        `json:"dismissal_failed,omitempty"`
	ExitCode        int         `json:"exit_code,omitempty"`
	Reason          string      `json:"reason,omitempty"`
	Limitations     []string    `json:"limitations,omitempty"`
	Notes           []string    `json:"notes,omitempty"`
}

func writeMetadataLine(b *bytes.Buffer, meta RunMetadata) {
	if meta.emptyIdentity() {
		return
	}
	fmt.Fprintf(b, "- **Provider / Harness / Model / Effort:** `%s` / `%s` / `%s` / `%s`\n",
		meta.Provider, meta.Harness, meta.Model, meta.Effort)
}

func writeWorkflowRunLine(b *bytes.Buffer, meta RunMetadata) {
	if meta.WorkflowRunURL != "" {
		fmt.Fprintf(b, "- **Workflow Run:** %s\n", meta.WorkflowRunURL)
	}
}

func writeLimitations(b *bytes.Buffer, limitations []string) {
	written := false
	for _, limitation := range limitations {
		trimmed := sanitizeCanonicalField(limitation)
		if trimmed == "" {
			continue
		}
		if !written {
			b.WriteString("- **Limitations:**\n")
			written = true
		}
		fmt.Fprintf(b, "  - %s\n", trimmed)
	}
}

func writeNotes(b *bytes.Buffer, notes []string) {
	for _, note := range notes {
		note = strings.TrimSpace(note)
		if note == "" {
			continue
		}
		if strings.HasPrefix(note, "- ") {
			b.WriteString(note + "\n")
		} else {
			b.WriteString("- " + note + "\n")
		}
	}
}

func metadataSummary(meta RunMetadata) string {
	if meta.emptyIdentity() {
		return ""
	}
	return fmt.Sprintf("`%s` / `%s` / `%s` (`%s`)", meta.Provider, meta.Harness, meta.Model, meta.Effort)
}

// RenderStatus renders a status comment body for the report kind. The verdict
// line is always retained even when a submission fell back or failed.
func RenderStatus(report StatusReport) (string, error) {
	var b bytes.Buffer
	meta := report.Metadata
	switch report.Kind {
	case StatusInProgress:
		b.WriteString("🤖 **AI PR Review in progress...**\n")
		writeMetadataLine(&b, meta)
		writeWorkflowRunLine(&b, meta)
		writeNotes(&b, report.Notes)
		b.WriteString("\n_This comment tracks run status; completed findings will be submitted as a PR review._\n")
	case StatusCompleted:
		b.WriteString("✅ **AI PR Review Completed**")
		if summary := metadataSummary(meta); summary != "" {
			b.WriteString(" · " + summary)
		}
		b.WriteString("\n")
		writeWorkflowRunLine(&b, meta)
		if report.Verdict != "" {
			fmt.Fprintf(&b, "- **Review verdict:** %s\n", report.Verdict)
		}
		if report.SubmittedEvent != "" && report.SubmittedEvent != report.Verdict {
			fmt.Fprintf(&b, "- **Submitted review event:** %s (GitHub did not accept %s).\n", report.SubmittedEvent, report.Verdict)
		}
		if report.DismissalFailed {
			b.WriteString("- **Previous AI verdict:** Could not clear stale changes-requested reviews; manual dismissal may be required.\n")
		} else if report.Dismissed > 0 {
			fmt.Fprintf(&b, "- **Previous AI verdict:** Cleared %d stale changes-requested review(s).\n", report.Dismissed)
		}
		writeLimitations(&b, report.Limitations)
		writeNotes(&b, report.Notes)
	case StatusSubmitFailed:
		b.WriteString("❌ **AI PR Review Failed to Submit**\n")
		b.WriteString("- The review ran successfully, but GitHub did not accept the PR review.\n")
		if report.Verdict != "" {
			fmt.Fprintf(&b, "- **Review verdict:** %s\n", report.Verdict)
		}
		event := report.SubmittedEvent
		if event == "" {
			event = report.Verdict
		}
		if event != "" {
			fmt.Fprintf(&b, "- **Submitted review event:** %s (submission failed)\n", event)
		}
		if report.Reason != "" {
			fmt.Fprintf(&b, "- **Reason:** %s\n", report.Reason)
		}
		writeLimitations(&b, report.Limitations)
		writeWorkflowRunLine(&b, meta)
		writeNotes(&b, report.Notes)
	case StatusFailed:
		b.WriteString("❌ **AI PR Review Failed**")
		if report.ExitCode != 0 {
			fmt.Fprintf(&b, " (exit code `%d`)", report.ExitCode)
		}
		b.WriteString("\n")
		writeMetadataLine(&b, meta)
		if report.Reason != "" {
			fmt.Fprintf(&b, "- **Reason:** %s\n", report.Reason)
		}
		writeLimitations(&b, report.Limitations)
		writeWorkflowRunLine(&b, meta)
		writeNotes(&b, report.Notes)
	case StatusTimedOut:
		b.WriteString("❌ **AI PR Review Failed or Timed Out**\n")
		writeMetadataLine(&b, meta)
		if report.Reason != "" {
			fmt.Fprintf(&b, "- **Reason:** %s\n", report.Reason)
		}
		writeWorkflowRunLine(&b, meta)
		writeNotes(&b, report.Notes)
	case StatusInterrupted:
		b.WriteString("❌ **AI PR Review Interrupted**")
		if report.ExitCode != 0 {
			fmt.Fprintf(&b, " (exit code `%d`)", report.ExitCode)
		}
		b.WriteString("\n")
		writeMetadataLine(&b, meta)
		if report.Reason != "" {
			fmt.Fprintf(&b, "- **Reason:** %s\n", report.Reason)
		}
		writeWorkflowRunLine(&b, meta)
		writeNotes(&b, report.Notes)
	case StatusCancelled:
		b.WriteString("🚫 **AI PR Review Cancelled**\n")
		writeMetadataLine(&b, meta)
		if report.Reason != "" {
			fmt.Fprintf(&b, "- **Reason:** %s\n", report.Reason)
		}
		writeWorkflowRunLine(&b, meta)
		writeNotes(&b, report.Notes)
	case StatusHandedOff:
		b.WriteString("↪️ **AI PR Review handed off** · Claude could not complete (quota, rate limit, auth error, or its step timeout).\n")
		b.WriteString("- The review was completed by the next provider; see its status comment.\n")
		writeNotes(&b, report.Notes)
	case StatusSkipped:
		b.WriteString("⚪ **AI PR Review skipped**\n")
		if report.Reason != "" {
			fmt.Fprintf(&b, "- %s\n", report.Reason)
		}
		writeLimitations(&b, report.Limitations)
		writeNotes(&b, report.Notes)
	default:
		return "", invalidError("RenderStatus", "unknown status kind %q", report.Kind)
	}
	return redactText(b.String(), nil), nil
}

// StatusWriterOptions configures one durable status-comment handle.
type StatusWriterOptions struct {
	Client     *intake.Client
	Repository string
	PRNumber   int
	Handle     StatusHandle
	Metadata   RunMetadata
	MaxBytes   int
	// Redactor masks caller-known private details in status comment bodies
	// before writing them to GitHub. Built-in credential masking always runs.
	Redactor Redactor
}

// StatusWriter posts one status comment once and patches that same comment on
// every later update, including retries, failures and cancellation. Initial
// creation posts once (MaxAttempts=1) and is never blindly replayed.
type StatusWriter struct {
	client        *intake.Client
	repository    string
	prefix        string
	prNumber      int
	handle        StatusHandle
	metadata      RunMetadata
	maxBytes      int
	createBlocked bool
	redactor      Redactor
}

// NewStatusWriter validates options and reuses Handle when present.
func NewStatusWriter(opts StatusWriterOptions) (*StatusWriter, error) {
	if opts.Client == nil {
		return nil, invalidError("NewStatusWriter", "client is required")
	}
	prefix, err := intake.RepositoryPath(strings.TrimSpace(opts.Repository))
	if err != nil {
		return nil, invalidError("NewStatusWriter", "repository: %v", err)
	}
	if opts.PRNumber <= 0 {
		return nil, invalidError("NewStatusWriter", "PR number must be positive")
	}
	if opts.Handle.CommentID < 0 {
		return nil, invalidError("NewStatusWriter", "comment id must not be negative")
	}
	maxBytes := opts.MaxBytes
	if maxBytes == 0 {
		maxBytes = MaxStatusBytes
	}
	if maxBytes < 1 {
		return nil, invalidError("NewStatusWriter", "max bytes must be positive")
	}
	handle := opts.Handle
	baseMeta := RunMetadata{
		Provider: handle.Provider,
		Harness:  handle.Harness,
		Model:    handle.Model,
		Effort:   handle.Effort,
	}
	merged := mergeRunMetadata(baseMeta, opts.Metadata)
	handle.Provider = merged.Provider
	handle.Harness = merged.Harness
	handle.Model = merged.Model
	handle.Effort = merged.Effort
	return &StatusWriter{
		client:     opts.Client,
		repository: strings.TrimSpace(opts.Repository),
		prefix:     prefix,
		prNumber:   opts.PRNumber,
		handle:     handle,
		metadata:   merged,
		maxBytes:   maxBytes,
		redactor:   opts.Redactor,
	}, nil
}

// Handle returns the current durable status handle.
func (w *StatusWriter) Handle() StatusHandle {
	if w == nil {
		return StatusHandle{}
	}
	return w.handle
}

// SetMetadata updates metadata written on the next successful status update.
func (w *StatusWriter) SetMetadata(meta RunMetadata) {
	if w == nil {
		return
	}
	w.metadata = mergeRunMetadata(w.metadata, meta)
}

func (w *StatusWriter) refreshHandleMetadata() {
	w.handle.Provider = w.metadata.Provider
	w.handle.Harness = w.metadata.Harness
	w.handle.Model = w.metadata.Model
	w.handle.Effort = w.metadata.Effort
}

// Update truncates body and writes it to the single tracked status comment.
func (w *StatusWriter) Update(ctx context.Context, body string) error {
	if w == nil || w.client == nil {
		return invalidError("StatusWriter.Update", "writer is not initialized")
	}
	body = redactText(body, w.redactor)
	truncated, _ := truncateBody(body, w.maxBytes, TruncatedStatusNotice)
	return w.send(ctx, truncated)
}

// Finalize renders report, truncates it, then appends the review stamp only
// when stampSHA is non-empty (i.e. after a successful review submission).
func (w *StatusWriter) Finalize(ctx context.Context, report StatusReport, stampSHA string) error {
	if w == nil || w.client == nil {
		return invalidError("StatusWriter.Finalize", "writer is not initialized")
	}
	if stampSHA != "" && !intake.ValidCommitSHA(stampSHA) {
		return invalidError("StatusWriter.Finalize", "stamp SHA must be a 40- or 64-character lowercase commit id")
	}
	report.Metadata = mergeRunMetadata(w.metadata, report.Metadata)
	body, err := RenderStatus(report)
	if err != nil {
		return err
	}
	body = redactText(body, w.redactor)
	truncated, _ := truncateBody(body, w.maxBytes, TruncatedStatusNotice)
	if stampSHA != "" {
		truncated = intake.AppendReviewStamp(truncated, stampSHA)
	}
	return w.send(ctx, truncated)
}

func (w *StatusWriter) send(ctx context.Context, body string) error {
	payload, err := marshalJSON(struct {
		Body string `json:"body"`
	}{Body: body})
	if err != nil {
		return publishError("encode status comment", err)
	}
	if w.handle.CommentID > 0 {
		path := fmt.Sprintf("%s/issues/comments/%d", w.prefix, w.handle.CommentID)
		if _, err := w.client.Do(ctx, intake.Request{
			Method: http.MethodPatch,
			Path:   path,
			Body:   payload,
		}); err != nil {
			return publishError("update status comment", err)
		}
		w.refreshHandleMetadata()
		return nil
	}
	if w.createBlocked {
		return publishError("create status comment", ErrStatusCreateBlocked)
	}
	w.createBlocked = true
	path := fmt.Sprintf("%s/issues/%d/comments", w.prefix, w.prNumber)
	resp, err := w.client.Do(ctx, intake.Request{
		Method:      http.MethodPost,
		Path:        path,
		Body:        payload,
		MaxAttempts: 1,
	})
	if err != nil {
		return publishError("create status comment", err)
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(resp.Body, &created); err != nil || created.ID <= 0 {
		return publishError("create status comment", fmt.Errorf("%w: response did not include a comment id", ErrAmbiguousSubmission))
	}
	w.handle.CommentID = created.ID
	w.refreshHandleMetadata()
	return nil
}

// LoadStatusHandle reads a persisted status handle from path.
func LoadStatusHandle(path string) (StatusHandle, error) {
	if strings.TrimSpace(path) == "" {
		return StatusHandle{}, invalidError("LoadStatusHandle", "path is required")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return StatusHandle{}, err
	}
	var handle StatusHandle
	if err := json.Unmarshal(data, &handle); err != nil {
		return StatusHandle{}, invalidError("LoadStatusHandle", "decode handle: %v", err)
	}
	if handle.CommentID <= 0 {
		return StatusHandle{}, invalidError("LoadStatusHandle", "comment_id must be positive")
	}
	return handle, nil
}

// SaveStatusHandle atomically writes a status handle with owner-only perms.
func SaveStatusHandle(path string, handle StatusHandle) error {
	if strings.TrimSpace(path) == "" {
		return invalidError("SaveStatusHandle", "path is required")
	}
	if handle.CommentID <= 0 {
		return invalidError("SaveStatusHandle", "comment_id must be positive")
	}
	data, err := json.Marshal(handle)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".minao-status-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

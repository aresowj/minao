// Package review defines the shared contracts between minao review
// components. Concrete input sources, backends, publishers, and orchestration
// live outside this package and depend only on these types and ports.
package review

import (
	"errors"
	"fmt"
	"strings"

	// Register WebP decoding with image.Decode for attachment validation.
	_ "golang.org/x/image/webp"
)

// Status describes whether a review or attempt completed, was skipped, or
// failed. An unknown status is never treated as completed.
type Status string

const (
	StatusCompleted Status = "completed"
	StatusSkipped   Status = "skipped"
	StatusFailed    Status = "failed"
)

// Valid reports whether s is a known status.
func (s Status) Valid() bool {
	switch s {
	case StatusCompleted, StatusSkipped, StatusFailed:
		return true
	default:
		return false
	}
}

// Verdict is the outcome a review recommends to the publisher.
type Verdict string

const (
	VerdictPass             Verdict = "pass"
	VerdictComment          Verdict = "comment"
	VerdictChangesRequested Verdict = "changes_requested"
)

// Valid reports whether v is a known verdict.
func (v Verdict) Valid() bool {
	switch v {
	case VerdictPass, VerdictComment, VerdictChangesRequested:
		return true
	default:
		return false
	}
}

// Severity classifies a finding's impact.
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityHigh     Severity = "high"
	SeverityMedium   Severity = "medium"
	SeverityLow      Severity = "low"
)

// Valid reports whether s is a known severity.
func (s Severity) Valid() bool {
	switch s {
	case SeverityCritical, SeverityHigh, SeverityMedium, SeverityLow:
		return true
	default:
		return false
	}
}

// ReviewRequest identifies a review subject and states the subject-specific
// review intent. Instructions are trusted operator-provided text; material
// collected from the target is untrusted review context.
type ReviewRequest struct {
	ID           string            `json:"id"`
	Repository   string            `json:"repository,omitempty"`
	Subject      string            `json:"subject"`
	Title        string            `json:"title,omitempty"`
	Instructions string            `json:"instructions"`
	Metadata     map[string]string `json:"metadata,omitempty"`
}

// Validate checks that the request identifies a subject and states intent.
func (r ReviewRequest) Validate() error {
	const op = "ReviewRequest.Validate"
	if strings.TrimSpace(r.ID) == "" {
		return invalid(op, "id is required")
	}
	if strings.TrimSpace(r.Subject) == "" {
		return invalid(op, "subject is required")
	}
	if strings.TrimSpace(r.Instructions) == "" {
		return invalid(op, "instructions are required")
	}
	return nil
}

// LabeledText is a named block of untrusted review material.
type LabeledText struct {
	Label string `json:"label"`
	Text  string `json:"text"`
}

// ReviewUnit is one bounded, independently batchable piece of review evidence.
// A file may be represented by several hunk units; units of the same file share
// Path and remain ordered by Index. Text is untrusted target material.
type ReviewUnit struct {
	ID          string `json:"id,omitempty"`
	Label       string `json:"label"`
	SourceLabel string `json:"source_label,omitempty"`
	Path        string `json:"path,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Text        string `json:"text"`
	Index       int    `json:"index,omitempty"`
	Count       int    `json:"count,omitempty"`
	Truncated   bool   `json:"truncated,omitempty"`
}

// Validate checks one unit before it is sent to a backend.
func (u ReviewUnit) Validate() error {
	const op = "ReviewUnit.Validate"
	if strings.TrimSpace(u.Label) == "" {
		return invalid(op, "label is required")
	}
	if strings.TrimSpace(u.Text) == "" {
		return invalid(op, "text is required")
	}
	if u.Index < 0 || u.Count < 0 {
		return invalid(op, "index and count must not be negative")
	}
	return nil
}

// Coverage accounts for selected review items across a run. Selected counts
// in-scope items chosen for review; Reviewed counts selected items whose
// evidence was fully reviewed; Excluded counts deliberate policy exclusions
// that are not coverage gaps; Failed and Truncated count in-scope items with
// missing evidence.
type Coverage struct {
	Selected  int `json:"selected"`
	Reviewed  int `json:"reviewed"`
	Excluded  int `json:"excluded"`
	Failed    int `json:"failed"`
	Truncated int `json:"truncated"`
}

// Validate checks that coverage counters are non-negative.
func (c Coverage) Validate() error {
	const op = "Coverage.Validate"
	if c.Selected < 0 || c.Reviewed < 0 || c.Excluded < 0 || c.Failed < 0 || c.Truncated < 0 {
		return invalid(op, "coverage counters must not be negative")
	}
	return nil
}

// Complete reports whether all selected in-scope items were fully reviewed
// with no failed or truncated evidence. Excluded items are deliberate policy
// exclusions and do not make coverage incomplete.
func (c Coverage) Complete() bool {
	return c.Failed == 0 && c.Truncated == 0 && c.Reviewed >= c.Selected
}

// HasGaps reports whether in-scope evidence is missing.
func (c Coverage) HasGaps() bool {
	return c.Failed > 0 || c.Truncated > 0 || c.Reviewed < c.Selected
}

// BudgetReport exposes the effective batch request, input-byte, and time
// bounds alongside what a run actually consumed.
type BudgetReport struct {
	Batches             int   `json:"batches,omitempty"`
	Requests            int   `json:"requests,omitempty"`
	MaxRequests         int   `json:"max_requests,omitempty"`
	InputBytes          int64 `json:"input_bytes,omitempty"`
	MaxRequestBytes     int64 `json:"max_request_bytes,omitempty"`
	MaxTotalInputBytes  int64 `json:"max_total_input_bytes,omitempty"`
	ElapsedMilliseconds int64 `json:"elapsed_ms,omitempty"`
	TotalBudgetSeconds  int   `json:"total_budget_seconds,omitempty"`
	StepBudgetSeconds   int   `json:"step_budget_seconds,omitempty"`
}

// Usage records optional provider-reported usage or cost information.
type Usage struct {
	InputTokens       int64   `json:"input_tokens,omitempty"`
	OutputTokens      int64   `json:"output_tokens,omitempty"`
	CachedInputTokens int64   `json:"cached_input_tokens,omitempty"`
	CostUSD           float64 `json:"cost_usd,omitempty"`
}

// Add accumulates another usage record.
func (u *Usage) Add(other Usage) {
	if u == nil {
		return
	}
	u.InputTokens += other.InputTokens
	u.OutputTokens += other.OutputTokens
	u.CachedInputTokens += other.CachedInputTokens
	u.CostUSD += other.CostUSD
}

// Empty reports whether no usage or cost was reported.
func (u Usage) Empty() bool {
	return u.InputTokens == 0 && u.OutputTokens == 0 && u.CachedInputTokens == 0 && u.CostUSD == 0
}

// Attachment references a file in the review workspace without embedding its
// bytes in the contract.
type Attachment struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
}

// GitScope pins a review to immutable commit object IDs. Ref names are not
// accepted here because the scope must not move while a review runs.
type GitScope struct {
	BaseSHA   string `json:"base_sha"`
	HeadSHA   string `json:"head_sha"`
	MergeBase string `json:"merge_base,omitempty"`
}

// Validate checks that all supplied revisions are full commit IDs.
func (g GitScope) Validate() error {
	const op = "GitScope.Validate"
	if !validCommitSHA(g.BaseSHA) {
		return invalid(op, "base_sha must be a full commit ID")
	}
	if !validCommitSHA(g.HeadSHA) {
		return invalid(op, "head_sha must be a full commit ID")
	}
	if g.MergeBase != "" && !validCommitSHA(g.MergeBase) {
		return invalid(op, "merge_base must be a full commit ID")
	}
	return nil
}

// ReviewContext is the material gathered for a review. Text, attachments, and
// findings are untrusted target data; limitations record anything that could
// not be collected or inspected.
type ReviewContext struct {
	Text        []LabeledText `json:"text,omitempty"`
	Attachments []Attachment  `json:"attachments,omitempty"`
	Units       []ReviewUnit  `json:"units,omitempty"`
	Coverage    *Coverage     `json:"coverage,omitempty"`
	Workspace   string        `json:"workspace,omitempty"`
	Git         *GitScope     `json:"git,omitempty"`
	Limitations []string      `json:"limitations,omitempty"`
}

// Validate checks the collected material before it is sent to a backend.
func (c ReviewContext) Validate() error {
	const op = "ReviewContext.Validate"
	if len(c.Text) == 0 && len(c.Attachments) == 0 && len(c.Units) == 0 {
		return invalid(op, "at least one text block, unit, or attachment is required")
	}
	for i, block := range c.Text {
		if strings.TrimSpace(block.Label) == "" {
			return invalid(op, "text[%d].label is required", i)
		}
		if strings.TrimSpace(block.Text) == "" {
			return invalid(op, "text[%d].text is required", i)
		}
	}
	for i, unit := range c.Units {
		if err := unit.Validate(); err != nil {
			return fmt.Errorf("units[%d]: %w", i, err)
		}
	}
	if c.Coverage != nil {
		if err := c.Coverage.Validate(); err != nil {
			return err
		}
	}
	for i, attachment := range c.Attachments {
		if strings.TrimSpace(attachment.Name) == "" {
			return invalid(op, "attachments[%d].name is required", i)
		}
		if strings.TrimSpace(attachment.MediaType) == "" {
			return invalid(op, "attachments[%d].media_type is required", i)
		}
		if strings.TrimSpace(attachment.Path) == "" {
			return invalid(op, "attachments[%d].path is required", i)
		}
		if attachment.SizeBytes < 0 {
			return invalid(op, "attachments[%d].size_bytes must not be negative", i)
		}
	}
	if c.Git != nil {
		if err := c.Git.Validate(); err != nil {
			return err
		}
	}
	for i, limitation := range c.Limitations {
		if strings.TrimSpace(limitation) == "" {
			return invalid(op, "limitations[%d] must not be empty", i)
		}
	}
	return nil
}

// Model identifies a model and optional effort setting for an execution.
type Model struct {
	Provider string `json:"provider,omitempty"`
	ID       string `json:"id"`
	Effort   string `json:"effort,omitempty"`
}

// String returns a stable provider-qualified model name.
func (m Model) String() string {
	id := strings.TrimSpace(m.ID)
	provider := strings.TrimSpace(m.Provider)
	if provider == "" || id == "" || strings.HasPrefix(id, provider+"/") {
		if id != "" {
			return id
		}
		return provider
	}
	return provider + "/" + id
}

// Validate checks that the model has an identifier.
func (m Model) Validate() error {
	const op = "Model.Validate"
	if strings.TrimSpace(m.ID) == "" {
		return invalid(op, "id is required")
	}
	return nil
}

// Capabilities describes the technical constraints and limits of a backend.
type Capabilities struct {
	ReadOnly            bool     `json:"read_only"`
	NetworkAccess       bool     `json:"network_access"`
	MaxInputBytes       int64    `json:"max_input_bytes,omitempty"`
	MaxTimeoutSeconds   int      `json:"max_timeout_seconds,omitempty"`
	SupportedMediaTypes []string `json:"supported_media_types,omitempty"`
}

// Validate rejects nonsensical limits. The zero value is valid and declares
// no numeric bounds.
func (c Capabilities) Validate() error {
	const op = "Capabilities.Validate"
	if c.MaxInputBytes < 0 {
		return invalid(op, "max_input_bytes must not be negative")
	}
	if c.MaxTimeoutSeconds < 0 {
		return invalid(op, "max_timeout_seconds must not be negative")
	}
	return nil
}

// ExecutionRequest is a single backend execution over collected context.
type ExecutionRequest struct {
	RequestID      string        `json:"request_id"`
	Model          Model         `json:"model"`
	Instructions   string        `json:"instructions"`
	Context        ReviewContext `json:"context"`
	TimeoutSeconds int           `json:"timeout_seconds,omitempty"`
}

// Validate checks the request before invoking a backend.
func (r ExecutionRequest) Validate() error {
	const op = "ExecutionRequest.Validate"
	if strings.TrimSpace(r.RequestID) == "" {
		return invalid(op, "request_id is required")
	}
	if err := r.Model.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(r.Instructions) == "" {
		return invalid(op, "instructions are required")
	}
	if err := r.Context.Validate(); err != nil {
		return err
	}
	if r.TimeoutSeconds < 0 {
		return invalid(op, "timeout_seconds must not be negative")
	}
	return nil
}

// ResponseFormat identifies how a backend supplied its execution result. The
// zero value preserves the raw Markdown contract; structured results populate
// Verdict, Summary, Findings, and Limitations directly.
type ResponseFormat string

const (
	// ResponseFormatMarkdown is the zero-value raw Markdown contract. Markdown
	// carries the response and is parsed into review fields.
	ResponseFormatMarkdown ResponseFormat = ""
	// ResponseFormatStructured declares that Verdict, Summary, Findings, and
	// Limitations are authoritative and Markdown is presentation-only.
	ResponseFormatStructured ResponseFormat = "structured"
)

// Valid reports whether f is a known response format.
func (f ResponseFormat) Valid() bool {
	return f == ResponseFormatMarkdown || f == ResponseFormatStructured
}

// ExecutionResult is one backend's raw outcome before aggregation.
type ExecutionResult struct {
	Status           Status            `json:"status"`
	ResponseFormat   ResponseFormat    `json:"response_format,omitempty"`
	Verdict          Verdict           `json:"verdict,omitempty"`
	Summary          string            `json:"summary,omitempty"`
	Findings         []Finding         `json:"findings,omitempty"`
	PreviousFindings []PreviousFinding `json:"previous_findings,omitempty"`
	Limitations      []string          `json:"limitations,omitempty"`
	Markdown         string            `json:"markdown,omitempty"`
	Reason           string            `json:"reason,omitempty"`
	Usage            *Usage            `json:"usage,omitempty"`
}

// Location points at a file and optional line range in the reviewed material.
type Location struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
}

// String formats a location as path or path:start[-end].
func (l Location) String() string {
	path := strings.TrimSpace(l.Path)
	if path == "" {
		return ""
	}
	if l.StartLine <= 0 {
		return path
	}
	if l.EndLine > l.StartLine {
		return fmt.Sprintf("%s:%d-%d", path, l.StartLine, l.EndLine)
	}
	return fmt.Sprintf("%s:%d", path, l.StartLine)
}

// PreviousFindingStatus classifies an incremental review's verification of a
// finding reported by the previous review.
type PreviousFindingStatus string

const (
	PreviousFindingAddressed    PreviousFindingStatus = "addressed"
	PreviousFindingNotAddressed PreviousFindingStatus = "not_addressed"
	PreviousFindingUnclear      PreviousFindingStatus = "unclear"
)

// Valid reports whether s is a known previous-finding status.
func (s PreviousFindingStatus) Valid() bool {
	switch s {
	case PreviousFindingAddressed, PreviousFindingNotAddressed, PreviousFindingUnclear:
		return true
	default:
		return false
	}
}

// PreviousFinding records one finding from the previous review and its
// verification status against the current head. Its location is anchored to
// the previous review context rather than the current diff scope.
type PreviousFinding struct {
	Severity       Severity              `json:"severity"`
	Location       Location              `json:"location"`
	Description    string                `json:"description"`
	Recommendation string                `json:"recommendation,omitempty"`
	Status         PreviousFindingStatus `json:"status"`
	Evidence       string                `json:"evidence,omitempty"`
}

// Validate checks that a previous finding has a severity, location,
// description, and valid verification status.
func (p PreviousFinding) Validate() error {
	const op = "PreviousFinding.Validate"
	if !p.Severity.Valid() {
		return invalid(op, "severity is missing or invalid")
	}
	if strings.TrimSpace(p.Location.Path) == "" {
		return invalid(op, "location.path is required")
	}
	if p.Location.StartLine < 0 || p.Location.EndLine < 0 {
		return invalid(op, "location lines must not be negative")
	}
	if p.Location.EndLine > 0 && p.Location.StartLine == 0 {
		return invalid(op, "location.end_line requires start_line")
	}
	if p.Location.EndLine > 0 && p.Location.EndLine < p.Location.StartLine {
		return invalid(op, "location.end_line must not precede start_line")
	}
	if strings.TrimSpace(p.Description) == "" {
		return invalid(op, "description is required")
	}
	if !p.Status.Valid() {
		return invalid(op, "status must be addressed, not_addressed, or unclear")
	}
	return nil
}

// Finding is one actionable review observation.
type Finding struct {
	Severity       Severity `json:"severity"`
	Location       Location `json:"location"`
	Description    string   `json:"description"`
	Recommendation string   `json:"recommendation,omitempty"`
}

// Validate checks that a finding has a severity, location, and description.
func (f Finding) Validate() error {
	const op = "Finding.Validate"
	if !f.Severity.Valid() {
		return invalid(op, "severity is missing or invalid")
	}
	if strings.TrimSpace(f.Location.Path) == "" {
		return invalid(op, "location.path is required")
	}
	if f.Location.StartLine < 0 || f.Location.EndLine < 0 {
		return invalid(op, "location lines must not be negative")
	}
	if f.Location.EndLine > 0 && f.Location.StartLine == 0 {
		return invalid(op, "location.end_line requires start_line")
	}
	if f.Location.EndLine > 0 && f.Location.EndLine < f.Location.StartLine {
		return invalid(op, "location.end_line must not precede start_line")
	}
	if strings.TrimSpace(f.Description) == "" {
		return invalid(op, "description is required")
	}
	return nil
}

// Attempt records one backend try, including skipped and failed attempts.
type Attempt struct {
	Backend              string  `json:"backend,omitempty"`
	Model                Model   `json:"model,omitempty"`
	Status               Status  `json:"status"`
	Verdict              Verdict `json:"verdict,omitempty"`
	Reason               string  `json:"reason,omitempty"`
	DurationMilliseconds int64   `json:"duration_ms,omitempty"`
	Batch                int     `json:"batch,omitempty"`
	BatchCount           int     `json:"batch_count,omitempty"`
	Usage                *Usage  `json:"usage,omitempty"`
}

// ReviewResult is the aggregate outcome of a review pipeline.
type ReviewResult struct {
	Status           Status            `json:"status"`
	Verdict          Verdict           `json:"verdict,omitempty"`
	Summary          string            `json:"summary,omitempty"`
	Findings         []Finding         `json:"findings,omitempty"`
	PreviousFindings []PreviousFinding `json:"previous_findings,omitempty"`
	Limitations      []string          `json:"limitations,omitempty"`
	Attempts         []Attempt         `json:"attempts,omitempty"`
	Markdown         string            `json:"markdown,omitempty"`
	Coverage         *Coverage         `json:"coverage,omitempty"`
	Budget           *BudgetReport     `json:"budget,omitempty"`
	Usage            *Usage            `json:"usage,omitempty"`
}

// Approved reports whether the result is a complete, unqualified pass. A
// zero result, failed or skipped status, missing verdict, findings,
// limitations, or lack of a completed attempt never approves.
func (r ReviewResult) Approved() bool {
	if r.Status != StatusCompleted || r.Verdict != VerdictPass {
		return false
	}
	if len(r.Findings) > 0 || len(r.Limitations) > 0 || len(r.Attempts) == 0 {
		return false
	}
	if r.Coverage != nil && !r.Coverage.Complete() {
		return false
	}
	for _, previous := range r.PreviousFindings {
		if previous.Status != PreviousFindingAddressed {
			return false
		}
	}
	completed := false
	for _, attempt := range r.Attempts {
		if !attempt.Status.Valid() {
			return false
		}
		if attempt.Status == StatusCompleted {
			completed = true
		}
	}
	return completed
}

// Normalize returns a safe copy of the result: unknown statuses become failed,
// non-completed results lose verdicts, missing verdicts become comment, and a
// pass that is not fully approved is downgraded to comment. The receiver is
// not modified.
func (r ReviewResult) Normalize() ReviewResult {
	n := r
	n.Findings = append([]Finding(nil), r.Findings...)
	n.PreviousFindings = append([]PreviousFinding(nil), r.PreviousFindings...)
	n.Limitations = append([]string(nil), r.Limitations...)
	n.Attempts = make([]Attempt, len(r.Attempts))
	copy(n.Attempts, r.Attempts)
	if r.Coverage != nil {
		coverage := *r.Coverage
		n.Coverage = &coverage
	}
	if r.Budget != nil {
		budget := *r.Budget
		n.Budget = &budget
	}
	if r.Usage != nil {
		usage := *r.Usage
		n.Usage = &usage
	}
	for i := range n.Attempts {
		if r.Attempts[i].Usage != nil {
			usage := *r.Attempts[i].Usage
			n.Attempts[i].Usage = &usage
		}
	}

	for i := range n.Attempts {
		attempt := &n.Attempts[i]
		if !attempt.Status.Valid() {
			attempt.Status = StatusFailed
			attempt.Verdict = ""
			if attempt.Reason == "" {
				attempt.Reason = "attempt status missing or invalid"
			}
			continue
		}
		if attempt.Status != StatusCompleted {
			attempt.Verdict = ""
			continue
		}
		if !attempt.Verdict.Valid() {
			attempt.Verdict = VerdictComment
		}
	}

	if !n.Status.Valid() {
		n.Status = StatusFailed
		n.Verdict = ""
		return n
	}
	if n.Status != StatusCompleted {
		n.Verdict = ""
		return n
	}
	if !n.Verdict.Valid() {
		n.Verdict = VerdictComment
	}
	if n.Verdict == VerdictPass && !n.Approved() {
		n.Verdict = VerdictComment
	}
	return n
}

// Validate checks the result's structure and refuses a pass verdict that is
// not backed by a complete review.
func (r ReviewResult) Validate() error {
	const op = "ReviewResult.Validate"
	if !r.Status.Valid() {
		return invalid(op, "status is missing or invalid")
	}
	for i, finding := range r.Findings {
		if err := finding.Validate(); err != nil {
			return fmt.Errorf("findings[%d]: %w", i, err)
		}
	}
	for i, previous := range r.PreviousFindings {
		if err := previous.Validate(); err != nil {
			return fmt.Errorf("previous_findings[%d]: %w", i, err)
		}
	}
	if r.Status != StatusCompleted {
		if r.Verdict != "" {
			return invalid(op, "verdict must be empty when status is %s", r.Status)
		}
	} else if !r.Verdict.Valid() {
		return invalid(op, "verdict is missing or invalid")
	}
	for i, attempt := range r.Attempts {
		if !attempt.Status.Valid() {
			return invalid(op, "attempts[%d].status is missing or invalid", i)
		}
		if attempt.Verdict != "" {
			if !attempt.Verdict.Valid() {
				return invalid(op, "attempts[%d].verdict is invalid", i)
			}
			if attempt.Status != StatusCompleted {
				return invalid(op, "attempts[%d].verdict must be empty when status is %s", i, attempt.Status)
			}
		}
	}
	if r.Coverage != nil {
		if err := r.Coverage.Validate(); err != nil {
			return err
		}
	}
	if r.Budget != nil {
		if r.Budget.Batches < 0 || r.Budget.Requests < 0 || r.Budget.MaxRequests < 0 ||
			r.Budget.InputBytes < 0 || r.Budget.MaxRequestBytes < 0 || r.Budget.MaxTotalInputBytes < 0 ||
			r.Budget.ElapsedMilliseconds < 0 || r.Budget.TotalBudgetSeconds < 0 || r.Budget.StepBudgetSeconds < 0 {
			return invalid(op, "budget counters must not be negative")
		}
	}
	if r.Verdict == VerdictPass && !r.Approved() {
		return &Error{
			Class: ClassIncomplete,
			Op:    op,
			Err:   errors.New("pass verdict requires completed attempts and no findings or limitations"),
		}
	}
	return nil
}

func invalid(op, format string, args ...any) error {
	return &Error{
		Class: ClassInvalidRequest,
		Op:    op,
		Err:   fmt.Errorf(format, args...),
	}
}

// ValidPinnedCommit requires a full lowercase SHA-1 or SHA-256 object ID.
func ValidPinnedCommit(value string) bool {
	return validCommitSHA(value) && strings.ToLower(value) == value
}

func validCommitSHA(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, c := range value {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

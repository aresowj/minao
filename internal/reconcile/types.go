// Package reconcile implements stable per-finding identities and durable
// finding reconciliation for local reviews and incremental pull request
// reviews. State files are private, bounded, checksummed, and keyed by a
// digest of the repository and review scope; target content and model prose
// are never trusted to alter lifecycle state on their own.
package reconcile

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/review"
)

const (
	// StateVersion is the strict schema version of durable finding state.
	StateVersion = "minao.findings/v1"
	// CheckpointVersion prefixes the bounded structured marker embedded in
	// published review bodies for portable incremental PR state.
	CheckpointVersion = "minao-findings-state:v1"

	// MaxStateBytes bounds one durable finding state document.
	MaxStateBytes = 512 << 10
	// MaxCheckpointBytes bounds the portable structured checkpoint marker.
	MaxCheckpointBytes = 8192
	// MaxRecords bounds retained findings per repository and scope.
	MaxRecords = 200
	// MaxFindingDescription and MaxFindingRecommendation bound stored text.
	MaxFindingDescription    = 2000
	MaxFindingRecommendation = 1000
	// MaxFeedbackNote bounds an explicit human disposition note.
	MaxFeedbackNote = 1000
	// MaxTransferRecords bounds one explicit local-to-PR transfer.
	MaxTransferRecords = 100
	// MaxPriorContextBytes bounds prior-findings prompt context.
	MaxPriorContextBytes = 16000
)

// Scope identifies one isolated durable finding ledger: a repository together
// with one review scope (for example local:changes or pr:42).
type Scope struct {
	Repository string `json:"repository"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}

const (
	ScopeKindLocal = "local"
	ScopeKindPR    = "pr"
)

// Validate checks scope identity bounds before hashing it into a state path.
func (s Scope) Validate() error {
	if strings.TrimSpace(s.Repository) == "" || len(s.Repository) > 1024 || strings.ContainsAny(s.Repository, "\x00\r\n") {
		return invalid("scope.repository is required and must be a bounded single-line value")
	}
	if s.Kind != ScopeKindLocal && s.Kind != ScopeKindPR {
		return invalid("scope.kind must be local or pr")
	}
	if strings.TrimSpace(s.Name) == "" || len(s.Name) > 512 || strings.ContainsAny(s.Name, "\x00\r\n") {
		return invalid("scope.name is required and must be a bounded single-line value")
	}
	return nil
}

// RepositoryDigest returns the stable privacy-preserving directory key.
func (s Scope) RepositoryDigest() string {
	sum := sha256.Sum256([]byte(s.Repository))
	return hex.EncodeToString(sum[:16])
}

// ScopeDigest returns the stable privacy-preserving state file key.
func (s Scope) ScopeDigest() string {
	sum := sha256.Sum256([]byte(s.Repository + "\x00" + s.Kind + "\x00" + s.Name))
	return hex.EncodeToString(sum[:16])
}

// Key returns a concise label for diagnostics and listings.
func (s Scope) Key() string {
	return s.Kind + ":" + s.Name
}

// Status is one finding lifecycle state.
type Status string

const (
	StatusNew       Status = review.FindingStateNew
	StatusConfirmed Status = review.FindingStateConfirmed
	StatusAddressed Status = review.FindingStateAddressed
	StatusVerified  Status = review.FindingStateVerified
	StatusReopened  Status = review.FindingStateReopened
)

// Valid reports whether s is a known lifecycle state.
func (s Status) Valid() bool {
	switch s {
	case StatusNew, StatusConfirmed, StatusAddressed, StatusVerified, StatusReopened:
		return true
	default:
		return false
	}
}

// Active reports whether a finding is still an open observation.
func (s Status) Active() bool {
	return s == StatusNew || s == StatusConfirmed || s == StatusReopened
}

// FeedbackKind is an explicit human disposition.
type FeedbackKind string

const (
	FeedbackAcceptedRisk  FeedbackKind = review.FindingFeedbackAcceptedRisk
	FeedbackFalsePositive FeedbackKind = review.FindingFeedbackFalsePositive
)

// Valid reports whether k is a known feedback kind.
func (k FeedbackKind) Valid() bool {
	return k == FeedbackAcceptedRisk || k == FeedbackFalsePositive
}

// Feedback records an explicit human accepted-risk or false-positive decision.
// It is only set by an explicit local command, never from model or target text.
type Feedback struct {
	Kind      FeedbackKind `json:"kind"`
	Note      string       `json:"note,omitempty"`
	UpdatedAt string       `json:"updated_at,omitempty"`
}

// Record is one durable finding identity and its lifecycle state.
type Record struct {
	ID         string         `json:"id"`
	Finding    review.Finding `json:"finding"`
	Status     Status         `json:"status"`
	Origin     string         `json:"origin,omitempty"`
	FirstSeen  string         `json:"first_seen,omitempty"`
	LastSeen   string         `json:"last_seen,omitempty"`
	UpdatedAt  string         `json:"updated_at,omitempty"`
	LastTarget string         `json:"last_target,omitempty"`
	Absences   int            `json:"absences,omitempty"`
	Feedback   *Feedback      `json:"feedback,omitempty"`
}

// Suppressed reports whether explicit human feedback suppresses blocking.
func (r Record) Suppressed() bool {
	return r.Feedback != nil && r.Feedback.Kind.Valid()
}

// State is the durable document for one repository and scope.
type State struct {
	Version          string   `json:"version"`
	RepositoryDigest string   `json:"repository_digest"`
	ScopeDigest      string   `json:"scope_digest"`
	Kind             string   `json:"kind"`
	Name             string   `json:"name"`
	Target           string   `json:"target,omitempty"`
	LastVerdict      string   `json:"last_verdict,omitempty"`
	UpdatedAt        string   `json:"updated_at,omitempty"`
	Records          []Record `json:"records,omitempty"`
	Integrity        string   `json:"integrity,omitempty"`
}

// NewState returns an empty sealed state bound to scope.
func NewState(scope Scope) State {
	state := State{
		Version:          StateVersion,
		RepositoryDigest: scope.RepositoryDigest(),
		ScopeDigest:      scope.ScopeDigest(),
		Kind:             scope.Kind,
		Name:             scope.Name,
	}
	_ = state.Seal()
	return state
}

// Seal recomputes the state integrity checksum.
func (s *State) Seal() error {
	if s == nil {
		return invalid("state is nil")
	}
	sum, err := s.checksum()
	if err != nil {
		return err
	}
	s.Integrity = sum
	return nil
}

// Verify checks version, scope binding, and integrity checksum.
func (s State) Verify(scope Scope) error {
	if err := scope.Validate(); err != nil {
		return err
	}
	if s.Version != StateVersion {
		return corrupt("unsupported state version %q", s.Version)
	}
	if s.RepositoryDigest != scope.RepositoryDigest() || s.ScopeDigest != scope.ScopeDigest() || s.Kind != scope.Kind || s.Name != scope.Name {
		return corrupt("state scope does not match requested repository and scope")
	}
	expected, err := s.checksum()
	if err != nil {
		return corrupt("compute integrity: %v", err)
	}
	if len(s.Integrity) != len(expected) || subtle.ConstantTimeCompare([]byte(s.Integrity), []byte(expected)) != 1 {
		return corrupt("state integrity check failed")
	}
	return nil
}

func (s State) checksum() (string, error) {
	copied := s
	copied.Integrity = ""
	data, err := json.Marshal(copied)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// Observation is one completed review observation supplied by a trusted
// caller. Result findings are only authoritative when StructuredFindings is
// true; plain Markdown prose never proves a finding fixed or new.
type Observation struct {
	Result       review.ReviewResult
	Target       string
	Incremental  bool
	FixAttempted bool
}

// Counts summarizes lifecycle state for machine-readable consumers.
type Counts struct {
	Total      int `json:"total"`
	New        int `json:"new"`
	Confirmed  int `json:"confirmed"`
	Addressed  int `json:"addressed"`
	Verified   int `json:"verified"`
	Reopened   int `json:"reopened"`
	Active     int `json:"active"`
	Suppressed int `json:"suppressed"`
	Blockers   int `json:"blockers"`
	Unresolved int `json:"unresolved"`
}

// FindingReport is the machine-readable view of one reconciled finding.
type FindingReport struct {
	ID             string          `json:"id"`
	State          Status          `json:"state"`
	PreviousState  Status          `json:"previous_state,omitempty"`
	Changed        bool            `json:"changed,omitempty"`
	Severity       review.Severity `json:"severity"`
	Location       review.Location `json:"location"`
	Description    string          `json:"description"`
	Recommendation string          `json:"recommendation,omitempty"`
	Feedback       *Feedback       `json:"feedback,omitempty"`
	Suppressed     bool            `json:"suppressed,omitempty"`
	Blocking       bool            `json:"blocking,omitempty"`
	Unresolved     bool            `json:"unresolved,omitempty"`
	Origin         string          `json:"origin,omitempty"`
	FirstSeen      string          `json:"first_seen,omitempty"`
	LastSeen       string          `json:"last_seen,omitempty"`
	UpdatedAt      string          `json:"updated_at,omitempty"`
}

// Report is the machine-readable reconciliation result. It contains bounded
// finding summaries and never raw prompts, credentials, or full diffs.
type Report struct {
	Version     string          `json:"version"`
	Scope       ReportScope     `json:"scope"`
	Target      string          `json:"target,omitempty"`
	UpdatedAt   string          `json:"updated_at,omitempty"`
	Counts      Counts          `json:"counts"`
	Findings    []FindingReport `json:"findings"`
	Limitations []string        `json:"limitations,omitempty"`
}

// ReportScope is the safe scope identity included in reports.
type ReportScope struct {
	Kind             string `json:"kind"`
	Name             string `json:"name"`
	RepositoryDigest string `json:"repository_digest"`
}

// Outcome pairs the updated state, reconciled review result, and report.
type Outcome struct {
	State  State
	Result review.ReviewResult
	Report Report
}

// Sentinel errors for callers.
var (
	ErrNotFound = errors.New("reconcile: finding not found")
	ErrCorrupt  = errors.New("reconcile: invalid finding state")
)

func invalid(format string, args ...any) error {
	return review.WrapError(review.ClassInvalidRequest, "reconcile", fmt.Errorf(format, args...))
}

func corrupt(format string, args ...any) error {
	return review.WrapError(review.ClassInvalidRequest, "reconcile", fmt.Errorf("%w: %s", ErrCorrupt, fmt.Sprintf(format, args...)))
}

func nowString(now time.Time) string {
	now = now.UTC().Truncate(time.Second)
	return now.Format(time.RFC3339)
}

// Blocking reports whether a record is an unsuppressed active blocker.
func (r Record) Blocking() bool {
	if !r.Status.Active() || r.Suppressed() {
		return false
	}
	switch r.Finding.Severity {
	case review.SeverityCritical, review.SeverityHigh, review.SeverityMedium:
		return true
	default:
		return false
	}
}

func summarize(records []Record) Counts {
	var c Counts
	for _, record := range records {
		c.Total++
		switch record.Status {
		case StatusNew:
			c.New++
		case StatusConfirmed:
			c.Confirmed++
		case StatusAddressed:
			c.Addressed++
		case StatusVerified:
			c.Verified++
		case StatusReopened:
			c.Reopened++
		}
		if record.Status.Active() {
			c.Active++
			if record.Suppressed() {
				c.Suppressed++
			} else {
				c.Unresolved++
			}
		}
		if record.Blocking() {
			c.Blockers++
		}
	}
	return c
}

// Package reconcile provides stable finding identities and a small bounded
// local state document used by opt-in incremental local reviews.
package reconcile

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/review"
)

const (
	// StateVersion is the strict schema version of local finding state.
	StateVersion = "minao.findings/v2"
	// MaxStateBytes bounds one state document.
	MaxStateBytes = 512 << 10
	// MaxRecords bounds retained active findings per local scope.
	MaxRecords = 200
	// MaxFindingDescription and MaxFindingRecommendation bound stored text.
	MaxFindingDescription    = 2000
	MaxFindingRecommendation = 1000
)

// Scope identifies one local review scope in a repository.
type Scope struct {
	Repository string
	Name       string
}

// Validate checks scope identity bounds before hashing it into a state path.
func (s Scope) Validate() error {
	if strings.TrimSpace(s.Repository) == "" || len(s.Repository) > 1024 || strings.ContainsAny(s.Repository, "\x00\r\n") {
		return fmt.Errorf("scope.repository is required and must be a bounded single-line value")
	}
	if strings.TrimSpace(s.Name) == "" || len(s.Name) > 512 || strings.ContainsAny(s.Name, "\x00\r\n") {
		return fmt.Errorf("scope.name is required and must be a bounded single-line value")
	}
	return nil
}

// RepositoryDigest returns the privacy-preserving repository directory key.
func (s Scope) RepositoryDigest() string {
	sum := sha256.Sum256([]byte(s.Repository))
	return hex.EncodeToString(sum[:16])
}

// ScopeDigest returns the privacy-preserving state file key.
func (s Scope) ScopeDigest() string {
	sum := sha256.Sum256([]byte(s.Repository + "\x00" + s.Name))
	return hex.EncodeToString(sum[:16])
}

// Key returns a concise local scope label.
func (s Scope) Key() string {
	return s.Name
}

// Record is one active finding with its stable identity.
type Record struct {
	ID        string         `json:"id"`
	Finding   review.Finding `json:"finding"`
	UpdatedAt string         `json:"updated_at,omitempty"`
}

// State is the bounded local incremental state for one repository scope.
type State struct {
	Version          string   `json:"version"`
	RepositoryDigest string   `json:"repository_digest"`
	ScopeDigest      string   `json:"scope_digest"`
	Name             string   `json:"name"`
	Target           string   `json:"target,omitempty"`
	HasAttachments   bool     `json:"has_attachments,omitempty"`
	UpdatedAt        string   `json:"updated_at,omitempty"`
	Findings         []Record `json:"findings,omitempty"`
}

// NewState returns an empty state bound to scope.
func NewState(scope Scope) State {
	return State{
		Version:          StateVersion,
		RepositoryDigest: scope.RepositoryDigest(),
		ScopeDigest:      scope.ScopeDigest(),
		Name:             scope.Name,
	}
}

// FindingReport is the machine-readable view of one active finding.
type FindingReport struct {
	ID             string          `json:"id"`
	Severity       review.Severity `json:"severity"`
	Location       review.Location `json:"location"`
	Description    string          `json:"description"`
	Recommendation string          `json:"recommendation,omitempty"`
	UpdatedAt      string          `json:"updated_at,omitempty"`
}

// ReportScope is the safe scope identity included in reports.
type ReportScope struct {
	Name             string `json:"name"`
	RepositoryDigest string `json:"repository_digest"`
}

// Report is the machine-readable view of local finding state.
type Report struct {
	Version   string          `json:"version"`
	Scope     ReportScope     `json:"scope"`
	Target    string          `json:"target,omitempty"`
	UpdatedAt string          `json:"updated_at,omitempty"`
	Findings  []FindingReport `json:"findings"`
}

func nowString(now time.Time) string {
	return now.UTC().Truncate(time.Second).Format(time.RFC3339)
}

func severityRank(severity review.Severity) int {
	switch severity {
	case review.SeverityCritical:
		return 4
	case review.SeverityHigh:
		return 3
	case review.SeverityMedium:
		return 2
	case review.SeverityLow:
		return 1
	default:
		return 0
	}
}

// TargetDigest returns a stable opaque digest for reviewed local material.
func TargetDigest(parts ...string) string {
	hashInput := strings.Join(parts, "\x00")
	sum := sha256.Sum256([]byte(hashInput))
	return "t-" + hex.EncodeToString(sum[:16])
}

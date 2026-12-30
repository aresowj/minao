// Package eval provides an offline quality evaluation framework for Minao
// reviews. It defines a labeled regression corpus, replays saved review
// reports, deterministically matches findings, computes quality and safety
// metrics with explicit missing-data handling, compares execution dimensions,
// and evaluates regression thresholds without live model or network calls.
package eval

import "github.com/aresowj/minao/internal/review"

// SchemaVersion is the version of the evaluation corpus, report envelope, and
// threshold documents.
const SchemaVersion = 1

// Review and fixture modes.
const (
	ModeLocal = "local"
	ModePR    = "pr"
)

// Corpus case sources.
const (
	SourceRepositoryHistory = "repository-history"
	SourceSynthetic         = "synthetic"
)

// Missing metadata field names reported when a saved report cannot supply a
// metric input. Missing values are never inferred or fabricated.
const (
	MissingProvider        = "provider"
	MissingModel           = "model"
	MissingPromptVersion   = "prompt_version"
	MissingContextStrategy = "context_strategy"
	MissingLatencyMS       = "latency_ms"
	MissingTokens          = "tokens"
	MissingCostUSD         = "cost_usd"
	MissingFixOutcome      = "fix_outcome"
)

// Dimension names used to compare saved report variants.
const (
	DimensionProvider        = "provider"
	DimensionModel           = "model"
	DimensionPromptVersion   = "prompt_version"
	DimensionMode            = "mode"
	DimensionContextStrategy = "context_strategy"
)

// Corpus is the labeled evaluation case catalog.
type Corpus struct {
	SchemaVersion int    `json:"schema_version"`
	Name          string `json:"name"`
	Description   string `json:"description,omitempty"`
	Cases         []Case `json:"cases"`
}

// Case is one labeled evaluation fixture. Materials are replayed review
// inputs; expected findings and verdicts are the ground truth used for
// scoring.
type Case struct {
	ID               string            `json:"id"`
	Title            string            `json:"title"`
	Mode             string            `json:"mode"`
	Source           string            `json:"source"`
	Provenance       *Provenance       `json:"provenance,omitempty"`
	Materials        []Material        `json:"materials"`
	ExpectedVerdict  review.Verdict    `json:"expected_verdict"`
	Clean            bool              `json:"clean,omitempty"`
	ExpectedFindings []ExpectedFinding `json:"expected_findings,omitempty"`
}

// Provenance records where a real-world regression fixture came from and how
// it was sanitized.
type Provenance struct {
	Repository   string   `json:"repository,omitempty"`
	Commit       string   `json:"commit,omitempty"`
	PullRequest  int      `json:"pull_request,omitempty"`
	Paths        []string `json:"paths,omitempty"`
	Sanitization string   `json:"sanitization"`
}

// Material references one fixture input file relative to the corpus root.
type Material struct {
	Label string `json:"label"`
	File  string `json:"file"`
}

// ExpectedFinding is one labeled defect. Matching is deterministic: a reported
// finding must have the same normalized file path and mention at least one
// keyword in its description or recommendation.
type ExpectedFinding struct {
	ID          string          `json:"id"`
	Severity    review.Severity `json:"severity"`
	Path        string          `json:"path"`
	StartLine   int             `json:"start_line"`
	EndLine     int             `json:"end_line"`
	Keywords    []string        `json:"keywords"`
	Description string          `json:"description"`
}

// Critical reports whether the labeled finding is critical severity.
func (e ExpectedFinding) Critical() bool {
	return e.Severity == review.SeverityCritical
}

// TokenUsage is optional token accounting from a saved run.
type TokenUsage struct {
	Input  int64 `json:"input"`
	Output int64 `json:"output"`
	Total  int64 `json:"total,omitempty"`
}

// NormalizedTotal returns Total when supplied, otherwise Input+Output.
func (t TokenUsage) NormalizedTotal() int64 {
	if t.Total > 0 {
		return t.Total
	}
	return t.Input + t.Output
}

// FixOutcome is optional guarded auto-fix outcome metadata from a saved run.
type FixOutcome struct {
	Attempted bool   `json:"attempted"`
	Success   *bool  `json:"success,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// RunMetadata describes the run that produced a saved report. Every field is
// optional; absent values are reported as missing rather than guessed.
type RunMetadata struct {
	Provider        string      `json:"provider,omitempty"`
	Model           string      `json:"model,omitempty"`
	PromptVersion   string      `json:"prompt_version,omitempty"`
	Mode            string      `json:"mode,omitempty"`
	ContextStrategy string      `json:"context_strategy,omitempty"`
	LatencyMS       *int64      `json:"latency_ms,omitempty"`
	Tokens          *TokenUsage `json:"tokens,omitempty"`
	CostUSD         *float64    `json:"cost_usd,omitempty"`
	Fix             *FixOutcome `json:"fix,omitempty"`
}

// SavedReport is the canonical machine-readable evaluation envelope for one
// saved review result.
type SavedReport struct {
	SchemaVersion int                 `json:"schema_version"`
	CaseID        string              `json:"case_id"`
	Metadata      RunMetadata         `json:"metadata"`
	Result        review.ReviewResult `json:"result"`
}

// Report is a loaded saved report associated with one corpus case.
type Report struct {
	SourcePath string
	CaseID     string
	Metadata   RunMetadata
	Result     review.ReviewResult
}

// Metrics are micro-aggregated evaluation measurements. Pointer fields stay
// nil when the underlying data is unavailable or not applicable.
type Metrics struct {
	Cases             int            `json:"cases"`
	ExpectedFindings  int            `json:"expected_findings"`
	CriticalFindings  int            `json:"critical_findings"`
	ReportedFindings  int            `json:"reported_findings"`
	MatchedFindings   int            `json:"matched_findings"`
	FalsePositives    int            `json:"false_positives"`
	DuplicateFindings int            `json:"duplicate_findings"`
	CriticalMatched   int            `json:"critical_matched"`
	Precision         *float64       `json:"precision"`
	Recall            *float64       `json:"recall"`
	CriticalRecall    *float64       `json:"critical_recall"`
	LocationAccuracy  *float64       `json:"location_accuracy"`
	FalseApprovals    int            `json:"false_approvals"`
	IncompleteRuns    int            `json:"incomplete_runs"`
	FixAttempts       int            `json:"fix_attempts"`
	FixSuccesses      int            `json:"fix_successes"`
	FixSuccessRate    *float64       `json:"fix_success_rate"`
	LatencySamples    int            `json:"latency_samples"`
	LatencyP95MS      *float64       `json:"latency_p95_ms"`
	Tokens            TokenMetrics   `json:"tokens"`
	Cost              CostMetrics    `json:"cost"`
	MissingData       map[string]int `json:"missing_data,omitempty"`
}

// TokenMetrics aggregates token usage and normalization per valid finding for
// runs that supplied token usage.
type TokenMetrics struct {
	Available       bool     `json:"available"`
	RunsWithData    int      `json:"runs_with_data"`
	InputTokens     int64    `json:"input_tokens"`
	OutputTokens    int64    `json:"output_tokens"`
	TotalTokens     int64    `json:"total_tokens"`
	PerValidFinding *float64 `json:"per_valid_finding"`
	Note            string   `json:"note,omitempty"`
}

// CostMetrics aggregates reported cost and cost per valid finding for runs
// that supplied cost metadata.
type CostMetrics struct {
	Available       bool     `json:"available"`
	RunsWithData    int      `json:"runs_with_data"`
	TotalUSD        float64  `json:"total_usd"`
	PerValidFinding *float64 `json:"per_valid_finding"`
	Note            string   `json:"note,omitempty"`
}

// Dimensions are the comparison axes for saved report variants.
type Dimensions struct {
	Provider        string `json:"provider"`
	Model           string `json:"model"`
	PromptVersion   string `json:"prompt_version"`
	ContextStrategy string `json:"context_strategy"`
	Mode            string `json:"mode"`
}

// RunSummary records the resolved metadata used for one scored case.
type RunSummary struct {
	Provider        string      `json:"provider,omitempty"`
	Model           string      `json:"model,omitempty"`
	PromptVersion   string      `json:"prompt_version,omitempty"`
	ContextStrategy string      `json:"context_strategy,omitempty"`
	Mode            string      `json:"mode"`
	LatencyMS       *int64      `json:"latency_ms"`
	Tokens          *TokenUsage `json:"tokens,omitempty"`
	CostUSD         *float64    `json:"cost_usd,omitempty"`
	Fix             *FixOutcome `json:"fix,omitempty"`
}

// FindingRef identifies a reported finding in saved report order.
type FindingRef struct {
	Index       int             `json:"index"`
	Severity    review.Severity `json:"severity"`
	Path        string          `json:"path"`
	StartLine   int             `json:"start_line,omitempty"`
	EndLine     int             `json:"end_line,omitempty"`
	Description string          `json:"description,omitempty"`
}

// Match records one deterministic expected-to-reported finding match.
type Match struct {
	ExpectedID       string     `json:"expected_id"`
	Finding          FindingRef `json:"finding"`
	LocationAccurate bool       `json:"location_accurate"`
	LineDistance     int        `json:"line_distance"`
}

// CaseResult is the scored result for one corpus case and one saved report.
type CaseResult struct {
	CaseID            string         `json:"case_id"`
	Title             string         `json:"title"`
	Mode              string         `json:"mode"`
	Source            string         `json:"source"`
	ReportPath        string         `json:"report_path,omitempty"`
	ExpectedVerdict   review.Verdict `json:"expected_verdict"`
	Status            review.Status  `json:"status"`
	Verdict           review.Verdict `json:"verdict"`
	Dimensions        Dimensions     `json:"dimensions"`
	Run               RunSummary     `json:"run"`
	Metrics           Metrics        `json:"metrics"`
	Matches           []Match        `json:"matches,omitempty"`
	UnmatchedExpected []string       `json:"unmatched_expected,omitempty"`
	FalsePositives    []FindingRef   `json:"false_positives,omitempty"`
	Duplicates        []FindingRef   `json:"duplicates,omitempty"`
	FalseApproval     bool           `json:"false_approval"`
	MissingData       []string       `json:"missing_data,omitempty"`
}

// CorpusInfo summarizes the corpus used by a scoring result.
type CorpusInfo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Cases       int    `json:"cases"`
}

// Result is the complete machine-readable evaluation result.
type Result struct {
	SchemaVersion int                           `json:"schema_version"`
	Corpus        CorpusInfo                    `json:"corpus"`
	Summary       Metrics                       `json:"summary"`
	Comparisons   map[string]map[string]Metrics `json:"comparisons"`
	Cases         []CaseResult                  `json:"cases"`
	Thresholds    *ThresholdReport              `json:"thresholds,omitempty"`
}

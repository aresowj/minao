// Package parity freezes the behavioural migration baseline ported from the
// legacy PR review scripts and their Node test suite. It holds a catalog of
// legacy test cases mapped to Go or consumer suites, deterministic synthetic
// fixtures, normalized expectations, and a validator that rejects incomplete,
// duplicated, or network-reaching fixtures.
package parity

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
)

// SchemaVersion is the version of the parity JSON documents.
const SchemaVersion = 1

//go:embed testdata/cases.json testdata/events.json testdata/expected.json
var embeddedFS embed.FS

// Baseline is the complete frozen parity document set.
type Baseline struct {
	Cases    CasesDocument    `json:"cases"`
	Events   EventsDocument   `json:"events"`
	Expected ExpectedDocument `json:"expected"`
}

// CasesDocument catalogs every top-level legacy test and its mapping.
type CasesDocument struct {
	SchemaVersion int          `json:"schema_version"`
	BaselineID    string       `json:"baseline_id"`
	Upstream      Upstream     `json:"upstream"`
	SourceTests   []SourceTest `json:"source_tests"`
	Cases         []Case       `json:"cases"`
}

// Upstream records the source revision the behavior was cataloged from.
type Upstream struct {
	SourceRepository    string     `json:"source_repository"`
	SourceCommit        string     `json:"source_commit"`
	ReferenceRepository string     `json:"reference_repository,omitempty"`
	ReferenceCommit     string     `json:"reference_commit,omitempty"`
	TestFiles           []TestFile `json:"test_files"`
}

// TestFile records the expected top-level case count for one legacy test file.
type TestFile struct {
	Path  string `json:"path"`
	Cases int    `json:"cases"`
}

// SourceTest is one top-level test discovered in the legacy suite.
type SourceTest struct {
	Path  string `json:"path"`
	Line  int    `json:"line"`
	Title string `json:"title"`
}

// Case maps one top-level legacy test to a Go or consumer suite and an
// observable assertion.
type Case struct {
	ID            string    `json:"id"`
	Title         string    `json:"title"`
	LegacyPath    string    `json:"legacy_path"`
	LegacyLine    int       `json:"legacy_line"`
	Suite         string    `json:"suite"`
	Assertion     string    `json:"assertion"`
	Platform      string    `json:"platform"`
	Prerequisites []string  `json:"prerequisites,omitempty"`
	Skip          *Skip     `json:"skip,omitempty"`
	Subcases      []Subcase `json:"subcases"`
}

// Skip records the legacy conditional skip condition and reason.
type Skip struct {
	Condition string `json:"condition"`
	Reason    string `json:"reason"`
}

// Subcase is one concrete observable check inside a legacy top-level test.
type Subcase struct {
	ID            string   `json:"id"`
	Kind          string   `json:"kind"`
	Assertion     string   `json:"assertion"`
	ExpectationID string   `json:"expectation_id,omitempty"`
	FixtureRefs   []string `json:"fixture_refs,omitempty"`
}

// EventsDocument holds deterministic synthetic fixtures: fake gh responses,
// process exits, trigger payloads, prior review stamps, manifests, expected
// calls, and scope scenario inputs.
type EventsDocument struct {
	SchemaVersion       int                `json:"schema_version"`
	SyntheticRepository string             `json:"synthetic_repository"`
	FakeGHResponses     []FakeGHResponse   `json:"fake_gh_responses"`
	ProcessExits        []ProcessExit      `json:"process_exits"`
	TriggerPayloads     []TriggerPayload   `json:"trigger_payloads"`
	PriorReviewStamps   []PriorReviewStamp `json:"prior_review_stamps"`
	Manifests           []ManifestFixture  `json:"manifests"`
	ExpectedCalls       []ExpectedCall     `json:"expected_calls"`
	ScopeInputs         []ScopeInput       `json:"scope_inputs"`
}

// FakeGHResponse is a canned response for a fake gh executable.
type FakeGHResponse struct {
	ID       string        `json:"id"`
	CaseIDs  []string      `json:"case_ids"`
	Request  FakeGHRequest `json:"request"`
	ExitCode int           `json:"exit_code"`
	Body     any           `json:"body,omitempty"`
	Stdout   string        `json:"stdout,omitempty"`
	Stderr   string        `json:"stderr,omitempty"`
}

// FakeGHRequest identifies the synthetic API request a response answers.
type FakeGHRequest struct {
	Method   string `json:"method"`
	Endpoint string `json:"endpoint"`
}

// ProcessExit describes one process fixture invocation and its exit behaviour.
type ProcessExit struct {
	ID        string   `json:"id"`
	CaseIDs   []string `json:"case_ids"`
	Program   string   `json:"program"`
	Argv      []string `json:"argv"`
	ExitCode  int      `json:"exit_code"`
	InputText string   `json:"input_text,omitempty"`
	Stdout    string   `json:"stdout,omitempty"`
	Stderr    string   `json:"stderr,omitempty"`
}

// TriggerPayload is a synthetic GitHub event payload and normalized trigger.
type TriggerPayload struct {
	ID                       string   `json:"id"`
	CaseIDs                  []string `json:"case_ids"`
	EventName                string   `json:"event_name"`
	Action                   string   `json:"action,omitempty"`
	Trigger                  string   `json:"trigger"`
	IsPR                     bool     `json:"is_pr"`
	Draft                    bool     `json:"draft"`
	Label                    string   `json:"label,omitempty"`
	CommentUserType          string   `json:"comment_user_type,omitempty"`
	CommentAuthorAssociation string   `json:"comment_author_association,omitempty"`
	CommentBody              string   `json:"comment_body,omitempty"`
	Actor                    string   `json:"actor,omitempty"`
	PRNumber                 int      `json:"pr_number,omitempty"`
	DispatchPR               int      `json:"dispatch_pr,omitempty"`
	RunID                    string   `json:"run_id,omitempty"`
}

// PriorReviewStamp is a synthetic bot or human review marker comment.
type PriorReviewStamp struct {
	ID        string   `json:"id"`
	CaseIDs   []string `json:"case_ids"`
	CommentID int      `json:"comment_id"`
	Author    string   `json:"author"`
	Body      string   `json:"body"`
	SHA       string   `json:"sha"`
}

// ManifestFixture is a synthetic review request manifest body.
type ManifestFixture struct {
	ID      string         `json:"id"`
	CaseIDs []string       `json:"case_ids"`
	Body    map[string]any `json:"body"`
}

// ExpectedCall is one deterministic executable invocation expected by a case.
type ExpectedCall struct {
	ID         string   `json:"id"`
	CaseIDs    []string `json:"case_ids"`
	Program    string   `json:"program"`
	Argv       []string `json:"argv"`
	ExitCode   int      `json:"exit_code"`
	Network    bool     `json:"network"`
	FixtureRef string   `json:"fixture_ref,omitempty"`
}

// ScopeInput describes a synthetic review-range scenario.
type ScopeInput struct {
	ID              string   `json:"id"`
	CaseIDs         []string `json:"case_ids"`
	TriggerID       string   `json:"trigger_id"`
	StampID         string   `json:"stamp_id,omitempty"`
	HeadSHA         string   `json:"head_sha"`
	MergeBaseSHA    string   `json:"merge_base_sha"`
	SyntheticBase   string   `json:"synthetic_base_sha,omitempty"`
	Relation        string   `json:"relation"`
	ChangedFiles    []string `json:"changed_files"`
	MergedBase      bool     `json:"merged_base,omitempty"`
	MergeConflict   bool     `json:"merge_conflict,omitempty"`
	MergedBaseFiles []string `json:"merged_base_files,omitempty"`
}

// ExpectedDocument holds normalized expectations keyed to cases and
// synthetic fixtures.
type ExpectedDocument struct {
	SchemaVersion int                   `json:"schema_version"`
	Parser        []ParserExpectation   `json:"parser"`
	Scope         []ScopeExpectation    `json:"scope"`
	Triggers      []TriggerExpectation  `json:"triggers"`
	Manifests     []ManifestExpectation `json:"manifests"`
	Calls         []CallExpectation     `json:"calls"`
}

// ParserExpectation is the normalized verdict expected from a parser fixture.
type ParserExpectation struct {
	ID        string `json:"id"`
	CaseID    string `json:"case_id"`
	SubcaseID string `json:"subcase_id"`
	FixtureID string `json:"fixture_id"`
	Verdict   string `json:"verdict"`
	Warning   bool   `json:"warning"`
}

// ScopeExpectation is the normalized range decision for a scope input.
type ScopeExpectation struct {
	ID              string `json:"id"`
	CaseID          string `json:"case_id"`
	SubcaseID       string `json:"subcase_id"`
	InputID         string `json:"input_id"`
	Mode            string `json:"mode"`
	Base            string `json:"base"`
	LastReviewedSHA string `json:"last_reviewed_sha,omitempty"`
	Skip            bool   `json:"skip"`
	ReasonCode      string `json:"reason_code"`
}

// TriggerExpectation is the normalized gate decision for a trigger payload.
type TriggerExpectation struct {
	ID               string `json:"id"`
	CaseID           string `json:"case_id"`
	SubcaseID        string `json:"subcase_id"`
	TriggerID        string `json:"trigger_id"`
	ShouldRun        bool   `json:"should_run"`
	Trigger          string `json:"trigger,omitempty"`
	ConcurrencyGroup string `json:"concurrency_group"`
	AutoFix          bool   `json:"auto_fix"`
}

// ManifestExpectation is the normalized view of a manifest fixture.
type ManifestExpectation struct {
	ID         string `json:"id"`
	CaseID     string `json:"case_id"`
	SubcaseID  string `json:"subcase_id"`
	ManifestID string `json:"manifest_id"`
	ReadOnly   bool   `json:"read_only"`
	AutoFix    bool   `json:"auto_fix"`
	Subject    string `json:"subject"`
	Provider   string `json:"provider"`
	Model      string `json:"model"`
}

// CallExpectation groups expected executable calls for one scenario.
type CallExpectation struct {
	ID        string   `json:"id"`
	CaseID    string   `json:"case_id"`
	SubcaseID string   `json:"subcase_id"`
	Scenario  string   `json:"scenario"`
	CallIDs   []string `json:"call_ids"`
	ExitCode  int      `json:"exit_code"`
	Attempts  int      `json:"attempts,omitempty"`
}

// Load reads and validates the embedded baseline documents.
func Load() (*Baseline, error) {
	return LoadFS(embeddedFS, "testdata")
}

// LoadFS reads and validates baseline documents from dir inside fsys.
func LoadFS(fsys fs.FS, dir string) (*Baseline, error) {
	read := func(name string) ([]byte, error) {
		return fs.ReadFile(fsys, filepath.ToSlash(filepath.Join(dir, name)))
	}
	casesJSON, err := read("cases.json")
	if err != nil {
		return nil, fmt.Errorf("parity: read cases.json: %w", err)
	}
	eventsJSON, err := read("events.json")
	if err != nil {
		return nil, fmt.Errorf("parity: read events.json: %w", err)
	}
	expectedJSON, err := read("expected.json")
	if err != nil {
		return nil, fmt.Errorf("parity: read expected.json: %w", err)
	}
	return Parse(casesJSON, eventsJSON, expectedJSON)
}

// Parse decodes and validates a baseline from raw JSON documents.
func Parse(casesJSON, eventsJSON, expectedJSON []byte) (*Baseline, error) {
	b := &Baseline{}
	if err := decodeStrict(casesJSON, &b.Cases); err != nil {
		return nil, fmt.Errorf("parity: decode cases: %w", err)
	}
	if err := decodeStrict(eventsJSON, &b.Events); err != nil {
		return nil, fmt.Errorf("parity: decode events: %w", err)
	}
	if err := decodeStrict(expectedJSON, &b.Expected); err != nil {
		return nil, fmt.Errorf("parity: decode expected: %w", err)
	}
	if err := b.Validate(); err != nil {
		return nil, err
	}
	return b, nil
}

func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("unexpected trailing JSON value")
	}
	return nil
}

// CaseByID returns the catalog entry with the given stable case ID.
func (b *Baseline) CaseByID(id string) (Case, bool) {
	if b == nil {
		return Case{}, false
	}
	for _, c := range b.Cases.Cases {
		if c.ID == id {
			return c, true
		}
	}
	return Case{}, false
}

var (
	commitSHARe      = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	repoRe           = regexp.MustCompile(`^[a-z0-9_.-]+/[a-z0-9_.-]+$`)
	urlRe            = regexp.MustCompile(`(?i)https?://[^\s"'<>\\]+`)
	secretRe         = regexp.MustCompile(`(ghp_[A-Za-z0-9]{10,}|github_pat_[A-Za-z0-9_]{10,}|sk-[A-Za-z0-9]{16,}|xox[baprs]-[A-Za-z0-9-]{10,}|-----BEGIN [A-Z ]*PRIVATE KEY-----)`)
	networkCommandRe = regexp.MustCompile(`(?i)(^|[;&|]\s*|\s)(curl|wget|netcat|nc|ssh|scp|rsync|telnet|ftp)(\s|$)|git@|git\s+(clone|fetch|push)\s+https?://`)
	concurrencyRe    = regexp.MustCompile(`^pr-review-(noop-[0-9]+|[0-9]+)$`)
	semverRe         = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
)

var allowedCasePlatforms = map[string]bool{"any": true, "linux": true}
var allowedPrerequisites = map[string]bool{
	"bash": true, "git": true, "jq": true, "gnu-timeout": true, "node": true,
}
var allowedSubcaseKinds = map[string]bool{
	"behavior": true, "action_wiring": true, "cli_flag": true, "guardrail": true,
	"conditional_skip": true, "result_contract": true, "platform": true,
}
var allowedVerdicts = map[string]bool{"APPROVE": true, "COMMENT": true, "REQUEST_CHANGES": true}
var allowedPrograms = map[string]bool{"gh": true, "opencode": true, "claude": true, "npm": true, "git": true}
var allowedExitPrograms = map[string]bool{"gh": true, "opencode": true, "claude": true, "npm": true, "freshayes-review-event": true}
var allowedEvents = map[string]bool{"issue_comment": true, "pull_request": true, "workflow_dispatch": true}
var allowedTriggers = map[string]bool{"manual": true, "pull_request": true, "synchronize": true, "ready_for_review": true, "label": true}
var allowedMethods = map[string]bool{"GET": true, "POST": true, "PATCH": true, "PUT": true, "DELETE": true}
var allowedScopeModes = map[string]bool{"full": true, "incremental": true}
var allowedRelations = map[string]bool{"ancestor": true, "not_ancestor": true}

// Validate checks completeness, uniqueness, referential integrity, skip
// metadata, synthetic privacy, and absence of accidental live network calls.
func (b *Baseline) Validate() error {
	if b == nil {
		return errors.New("parity: nil baseline")
	}
	if err := validateCases(&b.Cases); err != nil {
		return err
	}
	fixtures, err := validateEvents(&b.Events)
	if err != nil {
		return err
	}
	if err := validateExpected(&b.Cases, &b.Events, &b.Expected, fixtures); err != nil {
		return err
	}
	if err := validateGovernance(b); err != nil {
		return err
	}
	return nil
}

func validateCases(c *CasesDocument) error {
	if c.SchemaVersion != SchemaVersion {
		return fmt.Errorf("parity: cases schema_version = %d, want %d", c.SchemaVersion, SchemaVersion)
	}
	if strings.TrimSpace(c.BaselineID) == "" {
		return errors.New("parity: cases baseline_id is required")
	}
	if !commitSHARe.MatchString(c.Upstream.SourceCommit) {
		return fmt.Errorf("parity: upstream source_commit %q is not a full commit ID", c.Upstream.SourceCommit)
	}
	if c.Upstream.ReferenceCommit != "" && !commitSHARe.MatchString(c.Upstream.ReferenceCommit) {
		return fmt.Errorf("parity: upstream reference_commit %q is not a full commit ID", c.Upstream.ReferenceCommit)
	}
	if len(c.Upstream.TestFiles) == 0 {
		return errors.New("parity: upstream test_files is required")
	}

	sourceByKey := make(map[string]SourceTest, len(c.SourceTests))
	sourceCounts := make(map[string]int)
	for _, s := range c.SourceTests {
		if strings.TrimSpace(s.Path) == "" || strings.TrimSpace(s.Title) == "" || s.Line <= 0 {
			return fmt.Errorf("parity: invalid source test %+v", s)
		}
		key := sourceKey(s.Path, s.Title)
		if _, dup := sourceByKey[key]; dup {
			return fmt.Errorf("parity: duplicate source test %s: %q", s.Path, s.Title)
		}
		sourceByKey[key] = s
		sourceCounts[s.Path]++
	}

	seenFiles := make(map[string]bool)
	totalCases := 0
	for _, tf := range c.Upstream.TestFiles {
		if strings.TrimSpace(tf.Path) == "" || tf.Cases <= 0 {
			return fmt.Errorf("parity: invalid upstream test file entry %+v", tf)
		}
		if seenFiles[tf.Path] {
			return fmt.Errorf("parity: duplicate upstream test file %s", tf.Path)
		}
		seenFiles[tf.Path] = true
		if sourceCounts[tf.Path] != tf.Cases {
			return fmt.Errorf("parity: %s has %d source tests, upstream declares %d", tf.Path, sourceCounts[tf.Path], tf.Cases)
		}
		totalCases += tf.Cases
	}
	for path := range sourceCounts {
		if !seenFiles[path] {
			return fmt.Errorf("parity: source tests reference undeclared file %s", path)
		}
	}
	if len(c.Cases) != totalCases {
		return fmt.Errorf("parity: catalog has %d cases, want %d", len(c.Cases), totalCases)
	}
	if len(c.SourceTests) != totalCases {
		return fmt.Errorf("parity: source snapshot has %d tests, want %d", len(c.SourceTests), totalCases)
	}

	caseIDs := make(map[string]bool, len(c.Cases))
	caseKeys := make(map[string]bool, len(c.Cases))
	subcaseIDs := make(map[string]string)
	for _, cs := range c.Cases {
		if strings.TrimSpace(cs.ID) == "" {
			return errors.New("parity: case id is required")
		}
		if caseIDs[cs.ID] {
			return fmt.Errorf("parity: duplicate case id %s", cs.ID)
		}
		caseIDs[cs.ID] = true
		if strings.TrimSpace(cs.Title) == "" || strings.TrimSpace(cs.LegacyPath) == "" || cs.LegacyLine <= 0 {
			return fmt.Errorf("parity: case %s is missing legacy title, path, or line", cs.ID)
		}
		key := sourceKey(cs.LegacyPath, cs.Title)
		if caseKeys[key] {
			return fmt.Errorf("parity: duplicate case for legacy test %s: %q", cs.LegacyPath, cs.Title)
		}
		caseKeys[key] = true
		st, ok := sourceByKey[key]
		if !ok {
			return fmt.Errorf("parity: case %s references unknown legacy test %s: %q", cs.ID, cs.LegacyPath, cs.Title)
		}
		if st.Line != cs.LegacyLine {
			return fmt.Errorf("parity: case %s line = %d, source line = %d", cs.ID, cs.LegacyLine, st.Line)
		}
		if strings.TrimSpace(cs.Suite) == "" || strings.TrimSpace(cs.Assertion) == "" {
			return fmt.Errorf("parity: case %s needs a mapped suite and observable assertion", cs.ID)
		}
		if !allowedCasePlatforms[cs.Platform] {
			return fmt.Errorf("parity: case %s has invalid platform %q", cs.ID, cs.Platform)
		}
		for _, p := range cs.Prerequisites {
			if !allowedPrerequisites[p] {
				return fmt.Errorf("parity: case %s has unknown prerequisite %q", cs.ID, p)
			}
		}
		if len(cs.Subcases) == 0 {
			return fmt.Errorf("parity: case %s has no subcases", cs.ID)
		}
		hasSkipSubcase := false
		for _, sc := range cs.Subcases {
			if strings.TrimSpace(sc.ID) == "" || strings.TrimSpace(sc.Assertion) == "" {
				return fmt.Errorf("parity: case %s has a subcase without id or assertion", cs.ID)
			}
			if prev, dup := subcaseIDs[sc.ID]; dup {
				return fmt.Errorf("parity: duplicate subcase id %s (cases %s and %s)", sc.ID, prev, cs.ID)
			}
			subcaseIDs[sc.ID] = cs.ID
			if !allowedSubcaseKinds[sc.Kind] {
				return fmt.Errorf("parity: subcase %s has invalid kind %q", sc.ID, sc.Kind)
			}
			if sc.Kind == "conditional_skip" {
				hasSkipSubcase = true
			}
		}
		if cs.Skip != nil {
			if strings.TrimSpace(cs.Skip.Condition) == "" || strings.TrimSpace(cs.Skip.Reason) == "" {
				return fmt.Errorf("parity: case %s skip needs condition and reason", cs.ID)
			}
			if !hasSkipSubcase {
				return fmt.Errorf("parity: case %s has skip metadata but no conditional_skip subcase", cs.ID)
			}
		}
	}
	for key, st := range sourceByKey {
		if !caseKeys[key] {
			return fmt.Errorf("parity: missing case for legacy test %s: %q", st.Path, st.Title)
		}
	}
	return nil
}

func validateEvents(e *EventsDocument) (map[string]string, error) {
	if e.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("parity: events schema_version = %d, want %d", e.SchemaVersion, SchemaVersion)
	}
	if !repoRe.MatchString(e.SyntheticRepository) || !strings.HasPrefix(e.SyntheticRepository, "example/") {
		return nil, fmt.Errorf("parity: synthetic_repository %q must be an example/<name> repository", e.SyntheticRepository)
	}
	fixtures := make(map[string]string)
	addFixture := func(id, kind string) error {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("parity: %s id is required", kind)
		}
		if prev, dup := fixtures[id]; dup {
			return fmt.Errorf("parity: duplicate fixture id %s (%s and %s)", id, prev, kind)
		}
		fixtures[id] = kind
		return nil
	}
	required := []struct {
		name string
		n    int
	}{
		{"fake_gh_responses", len(e.FakeGHResponses)},
		{"process_exits", len(e.ProcessExits)},
		{"trigger_payloads", len(e.TriggerPayloads)},
		{"prior_review_stamps", len(e.PriorReviewStamps)},
		{"manifests", len(e.Manifests)},
		{"expected_calls", len(e.ExpectedCalls)},
		{"scope_inputs", len(e.ScopeInputs)},
	}
	for _, r := range required {
		if r.n == 0 {
			return nil, fmt.Errorf("parity: events.%s must not be empty", r.name)
		}
	}

	for _, r := range e.FakeGHResponses {
		if err := addFixture(r.ID, "fake_gh_response"); err != nil {
			return nil, err
		}
		if r.ExitCode < 0 || r.ExitCode > 255 {
			return nil, fmt.Errorf("parity: fake gh %s exit_code %d out of range", r.ID, r.ExitCode)
		}
		if !allowedMethods[r.Request.Method] {
			return nil, fmt.Errorf("parity: fake gh %s has invalid method %q", r.ID, r.Request.Method)
		}
		if err := validateEndpoint(e.SyntheticRepository, r.Request.Endpoint); err != nil {
			return nil, fmt.Errorf("parity: fake gh %s: %w", r.ID, err)
		}
		if r.ExitCode == 0 && r.Body == nil && r.Stdout == "" {
			return nil, fmt.Errorf("parity: fake gh %s success has no body", r.ID)
		}
		if r.ExitCode != 0 && strings.TrimSpace(r.Stderr) == "" {
			return nil, fmt.Errorf("parity: fake gh %s failure needs stderr", r.ID)
		}
	}
	for _, p := range e.ProcessExits {
		if err := addFixture(p.ID, "process_exit"); err != nil {
			return nil, err
		}
		if !allowedExitPrograms[p.Program] {
			return nil, fmt.Errorf("parity: process exit %s has unsupported program %q", p.ID, p.Program)
		}
		if len(p.Argv) == 0 {
			return nil, fmt.Errorf("parity: process exit %s has empty argv", p.ID)
		}
		if p.ExitCode < 0 || p.ExitCode > 255 {
			return nil, fmt.Errorf("parity: process exit %s exit_code %d out of range", p.ID, p.ExitCode)
		}
	}
	for _, t := range e.TriggerPayloads {
		if err := addFixture(t.ID, "trigger_payload"); err != nil {
			return nil, err
		}
		if !allowedEvents[t.EventName] {
			return nil, fmt.Errorf("parity: trigger %s has invalid event_name %q", t.ID, t.EventName)
		}
		if !allowedTriggers[t.Trigger] {
			return nil, fmt.Errorf("parity: trigger %s has invalid trigger %q", t.ID, t.Trigger)
		}
		if t.PRNumber <= 0 {
			return nil, fmt.Errorf("parity: trigger %s needs a positive pr_number", t.ID)
		}
		if strings.TrimSpace(t.RunID) == "" {
			return nil, fmt.Errorf("parity: trigger %s needs run_id", t.ID)
		}
		if t.EventName == "workflow_dispatch" && t.DispatchPR <= 0 {
			return nil, fmt.Errorf("parity: dispatch trigger %s needs dispatch_pr", t.ID)
		}
	}
	for _, s := range e.PriorReviewStamps {
		if err := addFixture(s.ID, "prior_review_stamp"); err != nil {
			return nil, err
		}
		if s.CommentID <= 0 || strings.TrimSpace(s.Author) == "" {
			return nil, fmt.Errorf("parity: stamp %s needs comment_id and author", s.ID)
		}
		if !commitSHARe.MatchString(s.SHA) {
			return nil, fmt.Errorf("parity: stamp %s sha %q is not a full commit ID", s.ID, s.SHA)
		}
		if !strings.Contains(s.Body, "ai-review-sha: "+s.SHA) {
			return nil, fmt.Errorf("parity: stamp %s body does not carry marker for sha", s.ID)
		}
	}
	for _, m := range e.Manifests {
		if err := addFixture(m.ID, "manifest"); err != nil {
			return nil, err
		}
		if m.Body == nil {
			return nil, fmt.Errorf("parity: manifest %s has no body", m.ID)
		}
		for _, key := range []string{"schema", "provider", "model", "subject"} {
			if s, ok := m.Body[key].(string); !ok || strings.TrimSpace(s) == "" {
				return nil, fmt.Errorf("parity: manifest %s missing string field %q", m.ID, key)
			}
		}
		if _, ok := m.Body["read_only"].(bool); !ok {
			return nil, fmt.Errorf("parity: manifest %s read_only must be boolean", m.ID)
		}
		if _, ok := m.Body["auto_fix"].(bool); !ok {
			return nil, fmt.Errorf("parity: manifest %s auto_fix must be boolean", m.ID)
		}
	}
	for _, call := range e.ExpectedCalls {
		if err := addFixture(call.ID, "expected_call"); err != nil {
			return nil, err
		}
		if err := validateExpectedCall(e, call); err != nil {
			return nil, err
		}
	}
	for _, in := range e.ScopeInputs {
		if err := addFixture(in.ID, "scope_input"); err != nil {
			return nil, err
		}
		if !allowedRelations[in.Relation] {
			return nil, fmt.Errorf("parity: scope input %s invalid relation %q", in.ID, in.Relation)
		}
		for name, sha := range map[string]string{"head_sha": in.HeadSHA, "merge_base_sha": in.MergeBaseSHA, "synthetic_base_sha": in.SyntheticBase} {
			if sha == "" && name == "synthetic_base_sha" {
				continue
			}
			if !commitSHARe.MatchString(sha) {
				return nil, fmt.Errorf("parity: scope input %s %s %q is not a full commit ID", in.ID, name, sha)
			}
		}
		if fixtures[in.TriggerID] != "trigger_payload" {
			return nil, fmt.Errorf("parity: scope input %s references unknown trigger %q", in.ID, in.TriggerID)
		}
		if in.StampID != "" && fixtures[in.StampID] != "prior_review_stamp" {
			return nil, fmt.Errorf("parity: scope input %s references unknown stamp %q", in.ID, in.StampID)
		}
		if in.MergeConflict && !in.MergedBase {
			return nil, fmt.Errorf("parity: scope input %s merge_conflict requires merged_base", in.ID)
		}
		if in.MergedBase && len(in.MergedBaseFiles) == 0 {
			return nil, fmt.Errorf("parity: scope input %s merged_base requires merged_base_files", in.ID)
		}
	}
	// Look up fixture refs after all fixtures have been registered.
	for _, call := range e.ExpectedCalls {
		if call.FixtureRef != "" {
			if _, ok := fixtures[call.FixtureRef]; !ok {
				return nil, fmt.Errorf("parity: expected call %s references unknown fixture %q", call.ID, call.FixtureRef)
			}
		}
	}
	return fixtures, nil
}

func validateExpectedCall(e *EventsDocument, call ExpectedCall) error {
	if !allowedPrograms[call.Program] {
		return fmt.Errorf("parity: expected call %s has unsupported program %q", call.ID, call.Program)
	}
	if call.Network {
		return fmt.Errorf("parity: expected call %s declares network access; fixtures must be offline", call.ID)
	}
	if call.ExitCode < 0 || call.ExitCode > 255 {
		return fmt.Errorf("parity: expected call %s exit_code %d out of range", call.ID, call.ExitCode)
	}
	if len(call.Argv) == 0 {
		return fmt.Errorf("parity: expected call %s has empty argv", call.ID)
	}
	for _, arg := range call.Argv {
		if strings.TrimSpace(arg) == "" {
			return fmt.Errorf("parity: expected call %s has empty argument", call.ID)
		}
	}
	switch call.Program {
	case "gh":
		if len(call.Argv) < 2 {
			return fmt.Errorf("parity: expected gh call %s needs subcommand and endpoint", call.ID)
		}
		switch call.Argv[0] {
		case "api":
			endpoint := ""
			for i := 1; i < len(call.Argv); i++ {
				if call.Argv[i] == "--method" || call.Argv[i] == "--input" || call.Argv[i] == "--jq" {
					i++
					continue
				}
				if strings.HasPrefix(call.Argv[i], "--") {
					continue
				}
				endpoint = call.Argv[i]
				break
			}
			if err := validateEndpoint(e.SyntheticRepository, endpoint); err != nil {
				return fmt.Errorf("parity: expected gh call %s: %w", call.ID, err)
			}
		case "pr":
			if call.Argv[1] != "view" {
				return fmt.Errorf("parity: expected gh call %s uses unsupported pr subcommand %q", call.ID, call.Argv[1])
			}
			repo := ""
			for i := 2; i < len(call.Argv); i++ {
				if call.Argv[i] == "--repo" && i+1 < len(call.Argv) {
					repo = call.Argv[i+1]
				}
			}
			if repo != e.SyntheticRepository {
				return fmt.Errorf("parity: expected gh call %s targets repo %q, want %q", call.ID, repo, e.SyntheticRepository)
			}
		default:
			return fmt.Errorf("parity: expected gh call %s uses unsupported subcommand %q", call.ID, call.Argv[0])
		}
	case "npm":
		hasAllowScripts := false
		pinned := false
		for _, arg := range call.Argv {
			if strings.HasPrefix(arg, "--allow-scripts=") {
				hasAllowScripts = true
			}
			if strings.Contains(arg, "@") {
				idx := strings.LastIndex(arg, "@")
				if idx > 0 && semverRe.MatchString(arg[idx+1:]) {
					pinned = true
				}
			}
		}
		if !hasAllowScripts || !pinned {
			return fmt.Errorf("parity: expected npm call %s must use --allow-scripts and a pinned version", call.ID)
		}
	}
	return nil
}

func validateEndpoint(repo, endpoint string) error {
	if strings.HasPrefix(endpoint, "/") {
		return fmt.Errorf("endpoint %q must be relative without a leading slash", endpoint)
	}
	if strings.Contains(endpoint, "://") {
		return fmt.Errorf("endpoint %q must not be a URL", endpoint)
	}
	if strings.ContainsAny(endpoint, " \t\r\n") {
		return fmt.Errorf("endpoint %q must not contain whitespace", endpoint)
	}
	if !strings.HasPrefix(endpoint, "repos/"+repo+"/") {
		return fmt.Errorf("endpoint %q must target repos/%s/", endpoint, repo)
	}
	return nil
}

func validateExpected(c *CasesDocument, e *EventsDocument, x *ExpectedDocument, fixtures map[string]string) error {
	if x.SchemaVersion != SchemaVersion {
		return fmt.Errorf("parity: expected schema_version = %d, want %d", x.SchemaVersion, SchemaVersion)
	}
	required := []struct {
		name string
		n    int
	}{
		{"parser", len(x.Parser)},
		{"scope", len(x.Scope)},
		{"triggers", len(x.Triggers)},
		{"manifests", len(x.Manifests)},
		{"calls", len(x.Calls)},
	}
	for _, r := range required {
		if r.n == 0 {
			return fmt.Errorf("parity: expected.%s must not be empty", r.name)
		}
	}
	caseIDs := make(map[string]Case, len(c.Cases))
	subcases := make(map[string]string)
	for _, cs := range c.Cases {
		caseIDs[cs.ID] = cs
		for _, sc := range cs.Subcases {
			subcases[sc.ID] = cs.ID
		}
	}
	expectationIDs := make(map[string]bool)
	addExpectation := func(id, kind string) error {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("parity: %s expectation id is required", kind)
		}
		if expectationIDs[id] {
			return fmt.Errorf("parity: duplicate expectation id %s", id)
		}
		expectationIDs[id] = true
		return nil
	}
	checkTarget := func(id, kind, caseID, subcaseID string) error {
		if err := addExpectation(id, kind); err != nil {
			return err
		}
		if _, ok := caseIDs[caseID]; !ok {
			return fmt.Errorf("parity: %s expectation %s references unknown case %q", kind, id, caseID)
		}
		owner, ok := subcases[subcaseID]
		if !ok {
			return fmt.Errorf("parity: %s expectation %s references unknown subcase %q", kind, id, subcaseID)
		}
		if owner != caseID {
			return fmt.Errorf("parity: %s expectation %s subcase %s belongs to %s, not %s", kind, id, subcaseID, owner, caseID)
		}
		return nil
	}
	for _, ex := range x.Parser {
		if err := checkTarget(ex.ID, "parser", ex.CaseID, ex.SubcaseID); err != nil {
			return err
		}
		if fixtures[ex.FixtureID] != "process_exit" {
			return fmt.Errorf("parity: parser expectation %s references unknown process exit %q", ex.ID, ex.FixtureID)
		}
		fx := findProcessExit(e, ex.FixtureID)
		if fx == nil || strings.TrimSpace(fx.InputText) == "" {
			return fmt.Errorf("parity: parser expectation %s fixture %s has no input_text", ex.ID, ex.FixtureID)
		}
		if !allowedVerdicts[ex.Verdict] {
			return fmt.Errorf("parity: parser expectation %s has invalid verdict %q", ex.ID, ex.Verdict)
		}
		if strings.TrimSpace(fx.Stdout) != ex.Verdict {
			return fmt.Errorf("parity: parser expectation %s verdict %q does not match fixture stdout %q", ex.ID, ex.Verdict, strings.TrimSpace(fx.Stdout))
		}
		if ex.Warning && !strings.Contains(strings.ToLower(fx.Stderr), "missing or invalid") {
			return fmt.Errorf("parity: parser expectation %s is marked warning but fixture stderr lacks warning", ex.ID)
		}
	}
	for _, ex := range x.Scope {
		if err := checkTarget(ex.ID, "scope", ex.CaseID, ex.SubcaseID); err != nil {
			return err
		}
		if fixtures[ex.InputID] != "scope_input" {
			return fmt.Errorf("parity: scope expectation %s references unknown scope input %q", ex.ID, ex.InputID)
		}
		if !allowedScopeModes[ex.Mode] {
			return fmt.Errorf("parity: scope expectation %s has invalid mode %q", ex.ID, ex.Mode)
		}
		if !commitSHARe.MatchString(ex.Base) {
			return fmt.Errorf("parity: scope expectation %s base %q is not a full commit ID", ex.ID, ex.Base)
		}
		if ex.LastReviewedSHA != "" && !commitSHARe.MatchString(ex.LastReviewedSHA) {
			return fmt.Errorf("parity: scope expectation %s last_reviewed_sha %q is not a full commit ID", ex.ID, ex.LastReviewedSHA)
		}
		if strings.TrimSpace(ex.ReasonCode) == "" {
			return fmt.Errorf("parity: scope expectation %s needs reason_code", ex.ID)
		}
		if ex.Skip && ex.Mode != "incremental" {
			return fmt.Errorf("parity: scope expectation %s skips outside incremental mode", ex.ID)
		}
	}
	triggers := make(map[string]TriggerPayload, len(e.TriggerPayloads))
	for _, t := range e.TriggerPayloads {
		triggers[t.ID] = t
	}
	for _, ex := range x.Triggers {
		if err := checkTarget(ex.ID, "trigger", ex.CaseID, ex.SubcaseID); err != nil {
			return err
		}
		t, ok := triggers[ex.TriggerID]
		if !ok {
			return fmt.Errorf("parity: trigger expectation %s references unknown trigger %q", ex.ID, ex.TriggerID)
		}
		if !concurrencyRe.MatchString(ex.ConcurrencyGroup) {
			return fmt.Errorf("parity: trigger expectation %s has invalid concurrency group %q", ex.ID, ex.ConcurrencyGroup)
		}
		if strings.HasPrefix(ex.ConcurrencyGroup, "pr-review-") && !strings.HasPrefix(ex.ConcurrencyGroup, "pr-review-noop-") {
			got := strings.TrimPrefix(ex.ConcurrencyGroup, "pr-review-")
			if fmt.Sprint(t.PRNumber) != got {
				return fmt.Errorf("parity: trigger expectation %s concurrency group %q does not match PR %d", ex.ID, ex.ConcurrencyGroup, t.PRNumber)
			}
		}
		if ex.ShouldRun && strings.HasPrefix(ex.ConcurrencyGroup, "pr-review-noop-") {
			return fmt.Errorf("parity: trigger expectation %s should_run cannot use noop concurrency group", ex.ID)
		}
		if ex.AutoFix != strings.Contains(t.CommentBody, "--fix") && t.EventName == "issue_comment" {
			return fmt.Errorf("parity: trigger expectation %s auto_fix does not match comment body", ex.ID)
		}
		if ex.Trigger != "" && !allowedTriggers[ex.Trigger] {
			return fmt.Errorf("parity: trigger expectation %s has invalid trigger %q", ex.ID, ex.Trigger)
		}
	}
	manifests := make(map[string]ManifestFixture, len(e.Manifests))
	for _, m := range e.Manifests {
		manifests[m.ID] = m
	}
	for _, ex := range x.Manifests {
		if err := checkTarget(ex.ID, "manifest", ex.CaseID, ex.SubcaseID); err != nil {
			return err
		}
		m, ok := manifests[ex.ManifestID]
		if !ok {
			return fmt.Errorf("parity: manifest expectation %s references unknown manifest %q", ex.ID, ex.ManifestID)
		}
		if got, _ := m.Body["read_only"].(bool); got != ex.ReadOnly {
			return fmt.Errorf("parity: manifest expectation %s read_only mismatch", ex.ID)
		}
		if got, _ := m.Body["auto_fix"].(bool); got != ex.AutoFix {
			return fmt.Errorf("parity: manifest expectation %s auto_fix mismatch", ex.ID)
		}
		for key, want := range map[string]string{"subject": ex.Subject, "provider": ex.Provider, "model": ex.Model} {
			if got, _ := m.Body[key].(string); got != want {
				return fmt.Errorf("parity: manifest expectation %s %s = %q, want %q", ex.ID, key, got, want)
			}
		}
	}
	calls := make(map[string]ExpectedCall, len(e.ExpectedCalls))
	for _, call := range e.ExpectedCalls {
		calls[call.ID] = call
	}
	for _, ex := range x.Calls {
		if err := checkTarget(ex.ID, "call", ex.CaseID, ex.SubcaseID); err != nil {
			return err
		}
		if len(ex.CallIDs) == 0 {
			return fmt.Errorf("parity: call expectation %s needs call_ids", ex.ID)
		}
		for _, id := range ex.CallIDs {
			if _, ok := calls[id]; !ok {
				return fmt.Errorf("parity: call expectation %s references unknown call %q", ex.ID, id)
			}
		}
		if ex.ExitCode < 0 || ex.ExitCode > 255 {
			return fmt.Errorf("parity: call expectation %s exit_code out of range", ex.ID)
		}
		if ex.Attempts < 0 {
			return fmt.Errorf("parity: call expectation %s attempts must not be negative", ex.ID)
		}
	}
	// Every subcase-declared expectation must exist and point back at it.
	for _, cs := range c.Cases {
		for _, sc := range cs.Subcases {
			if sc.ExpectationID == "" {
				continue
			}
			if !expectationIDs[sc.ExpectationID] {
				return fmt.Errorf("parity: subcase %s references unknown expectation %q", sc.ID, sc.ExpectationID)
			}
			if !expectationTargetsSubcase(x, sc.ExpectationID, sc.ID) {
				return fmt.Errorf("parity: subcase %s expectation %s targets a different subcase", sc.ID, sc.ExpectationID)
			}
			for _, ref := range sc.FixtureRefs {
				if _, ok := fixtures[ref]; !ok {
					return fmt.Errorf("parity: subcase %s references unknown fixture %q", sc.ID, ref)
				}
			}
		}
	}
	return nil
}

func expectationTargetsSubcase(x *ExpectedDocument, id, subcaseID string) bool {
	for _, ex := range x.Parser {
		if ex.ID == id {
			return ex.SubcaseID == subcaseID
		}
	}
	for _, ex := range x.Scope {
		if ex.ID == id {
			return ex.SubcaseID == subcaseID
		}
	}
	for _, ex := range x.Triggers {
		if ex.ID == id {
			return ex.SubcaseID == subcaseID
		}
	}
	for _, ex := range x.Manifests {
		if ex.ID == id {
			return ex.SubcaseID == subcaseID
		}
	}
	for _, ex := range x.Calls {
		if ex.ID == id {
			return ex.SubcaseID == subcaseID
		}
	}
	return false
}

func findProcessExit(e *EventsDocument, id string) *ProcessExit {
	for i := range e.ProcessExits {
		if e.ProcessExits[i].ID == id {
			return &e.ProcessExits[i]
		}
	}
	return nil
}

func validateGovernance(b *Baseline) error {
	caseIDs := make(map[string]bool, len(b.Cases.Cases))
	for _, cs := range b.Cases.Cases {
		caseIDs[cs.ID] = true
	}
	for _, ex := range b.Expected.Parser {
		if !caseIDs[ex.CaseID] {
			return fmt.Errorf("parity: parser expectation %s unknown case", ex.ID)
		}
	}
	// Fixture case references must exist.
	checkCaseRefs := func(owner string, refs []string) error {
		if len(refs) == 0 {
			return fmt.Errorf("parity: fixture %s needs case_ids", owner)
		}
		for _, id := range refs {
			if !caseIDs[id] {
				return fmt.Errorf("parity: fixture %s references unknown case %q", owner, id)
			}
		}
		return nil
	}
	for _, r := range b.Events.FakeGHResponses {
		if err := checkCaseRefs(r.ID, r.CaseIDs); err != nil {
			return err
		}
	}
	for _, p := range b.Events.ProcessExits {
		if err := checkCaseRefs(p.ID, p.CaseIDs); err != nil {
			return err
		}
	}
	for _, t := range b.Events.TriggerPayloads {
		if err := checkCaseRefs(t.ID, t.CaseIDs); err != nil {
			return err
		}
	}
	for _, s := range b.Events.PriorReviewStamps {
		if err := checkCaseRefs(s.ID, s.CaseIDs); err != nil {
			return err
		}
	}
	for _, m := range b.Events.Manifests {
		if err := checkCaseRefs(m.ID, m.CaseIDs); err != nil {
			return err
		}
	}
	for _, c := range b.Events.ExpectedCalls {
		if err := checkCaseRefs(c.ID, c.CaseIDs); err != nil {
			return err
		}
	}
	for _, in := range b.Events.ScopeInputs {
		if err := checkCaseRefs(in.ID, in.CaseIDs); err != nil {
			return err
		}
	}
	// Every required subcase category must be represented somewhere.
	requiredKinds := []string{"action_wiring", "cli_flag", "guardrail", "conditional_skip"}
	counts := make(map[string]int)
	for _, cs := range b.Cases.Cases {
		for _, sc := range cs.Subcases {
			counts[sc.Kind]++
		}
	}
	for _, kind := range requiredKinds {
		if counts[kind] == 0 {
			return fmt.Errorf("parity: catalog has no subcases of kind %q", kind)
		}
	}
	// Scan every string in the document set for accidental live network calls,
	// private specifics, and credential-shaped literals.
	docs := []struct {
		name string
		doc  any
	}{
		{"cases", b.Cases},
		{"events", b.Events},
		{"expected", b.Expected},
	}
	for _, entry := range docs {
		raw, err := json.Marshal(entry.doc)
		if err != nil {
			return fmt.Errorf("parity: marshal %s for governance scan: %w", entry.name, err)
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return fmt.Errorf("parity: decode %s for governance scan: %w", entry.name, err)
		}
		if err := scanValue(entry.name, value); err != nil {
			return err
		}
	}
	return nil
}

func scanValue(path string, value any) error {
	switch v := value.(type) {
	case string:
		return scanString(path, v)
	case []any:
		for i, item := range v {
			if err := scanValue(fmt.Sprintf("%s[%d]", path, i), item); err != nil {
				return err
			}
		}
	case map[string]any:
		for k, item := range v {
			if err := scanValue(path+"."+k, item); err != nil {
				return err
			}
		}
	}
	return nil
}

func scanString(path, value string) error {
	if strings.Contains(strings.ToLower(value), "sikfan") {
		return fmt.Errorf("parity: %s contains private legacy-specific identifier", path)
	}
	if loc := secretRe.FindString(value); loc != "" {
		return fmt.Errorf("parity: %s contains credential-shaped literal", path)
	}
	for _, match := range urlRe.FindAllString(value, -1) {
		u, err := url.Parse(match)
		if err != nil {
			return fmt.Errorf("parity: %s contains malformed URL %q", path, match)
		}
		host := strings.ToLower(u.Hostname())
		allowed := host == "example.invalid" || host == "example.test" ||
			host == "example.com" ||
			(host == "github.com" && strings.HasPrefix(u.EscapedPath(), "/example/freshayes"))
		if !allowed {
			return fmt.Errorf("parity: %s contains disallowed network URL %q", path, match)
		}
	}
	if loc := networkCommandRe.FindString(value); loc != "" {
		return fmt.Errorf("parity: %s contains disallowed network command %q", path, strings.TrimSpace(loc))
	}
	return nil
}

func sourceKey(path, title string) string {
	return path + "\x00" + title
}

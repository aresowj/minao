package ci

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/integration/github/publish"
	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

const (
	// StateVersion is the versioned schema of serialized CI phase state.
	// v2 requires a profile_snapshot whenever a profile is selected.
	StateVersion = "minao.ci.phase/v2"
	// legacyStateVersionV1 is the prior schema, still readable so a prepared
	// v1 state can be migrated from trusted configuration during execute/resume.
	legacyStateVersionV1 = "minao.ci.phase/v1"

	// StateFileName and StatusHandleFileName are the two durable files kept
	// inside a per-run state directory. State contains no credentials.
	StateFileName        = "state.json"
	StatusHandleFileName = "status-handle.json"

	// MaxStateBytes bounds phase state reads.
	MaxStateBytes = 2 << 20
)

// StatePhase is the lifecycle state persisted between CI phases.
type StatePhase string

const (
	PhasePrepared  StatePhase = "prepared"
	PhaseCompleted StatePhase = "completed"
	PhaseFailed    StatePhase = "failed"
	PhaseSkipped   StatePhase = "skipped"
	PhaseCanceled  StatePhase = "canceled"
)

// AuthMode selects how the selected Claude provider is invoked.
const (
	AuthModeOAuth = "oauth"
	AuthModeWIF   = "wif"
	AuthModeLocal = "local"
	AuthModeSkip  = "skip"
)

// Sentinel errors returned by state handling.
var (
	// ErrStateInvalid reports missing, malformed, or out-of-range state.
	ErrStateInvalid = errors.New("github ci: invalid phase state")
	// ErrStateTampered reports a checksum mismatch in serialized phase state.
	ErrStateTampered = errors.New("github ci: phase state integrity check failed")
	// ErrHeadMoved reports that the PR head changed after preparation.
	ErrHeadMoved = publish.ErrHeadMoved
)

// ScopeState is the secret-free serialized outcome of PR scope resolution.
type ScopeState struct {
	Mode            string `json:"mode"`
	BaseSHA         string `json:"base_sha"`
	HeadSHA         string `json:"head_sha"`
	LastReviewedSHA string `json:"last_reviewed_sha,omitempty"`
	MergeBase       string `json:"merge_base,omitempty"`
	BaseMerged      bool   `json:"base_merged,omitempty"`
	Skip            bool   `json:"skip,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

// HookEntry describes a saved workspace hook for restoration.
type HookEntry struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	Mode   uint32 `json:"mode,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	Target string `json:"target,omitempty"`
}

// HooksState records the prior workspace core.hooksPath captured before a
// phase neutralized untrusted hooks, so finalize can restore it.
type HooksState struct {
	Captured  bool        `json:"captured,omitempty"`
	HadPrior  bool        `json:"had_prior,omitempty"`
	PriorPath string      `json:"prior_path,omitempty"`
	Isolated  bool        `json:"isolated,omitempty"`
	Preserved bool        `json:"preserved,omitempty"`
	GitHooks  []HookEntry `json:"git_hooks,omitempty"`
}

// ResultState is the redacted, secret-free outcome summary saved after an
// execution or resume phase.
type ResultState struct {
	Status         string           `json:"status,omitempty"`
	Verdict        string           `json:"verdict,omitempty"`
	Published      bool             `json:"published,omitempty"`
	RequestedEvent string           `json:"requested_event,omitempty"`
	SubmittedEvent string           `json:"submitted_event,omitempty"`
	Fallback       bool             `json:"fallback,omitempty"`
	Dismissed      int              `json:"dismissed,omitempty"`
	ExitCode       int              `json:"exit_code,omitempty"`
	Reason         string           `json:"reason,omitempty"`
	Coverage       *review.Coverage `json:"coverage,omitempty"`
}

// ProfileSnapshot is the secret-free, checksummed copy of the effective
// trusted review profile captured during prepare. Execute and resume apply
// this snapshot instead of re-reading a potentially changed profile definition.
type ProfileSnapshot struct {
	Name                  string                   `json:"name"`
	Provider              string                   `json:"provider,omitempty"`
	Model                 string                   `json:"model,omitempty"`
	Effort                string                   `json:"effort,omitempty"`
	FallbackList          []provider.FallbackEntry `json:"fallback_list"`
	Focus                 string                   `json:"focus,omitempty"`
	Criteria              string                   `json:"criteria,omitempty"`
	MaxAttempts           int                      `json:"max_attempts,omitempty"`
	AttemptTimeoutSeconds int                      `json:"attempt_timeout_seconds,omitempty"`
	TotalBudgetSeconds    int                      `json:"total_budget_seconds,omitempty"`
	BlockingSeverity      string                   `json:"blocking_severity,omitempty"`
	IncompleteReview      string                   `json:"incomplete_review,omitempty"`
}

func snapshotProfile(name string, profile provider.ResolvedProfile) *ProfileSnapshot {
	fallback := make([]provider.FallbackEntry, len(profile.FallbackList))
	copy(fallback, profile.FallbackList)
	return &ProfileSnapshot{
		Name:                  strings.TrimSpace(name),
		Provider:              profile.Provider,
		Model:                 profile.Model,
		Effort:                profile.Effort,
		FallbackList:          fallback,
		Focus:                 profile.Focus,
		Criteria:              profile.Criteria,
		MaxAttempts:           profile.MaxAttempts,
		AttemptTimeoutSeconds: profile.AttemptTimeoutSeconds,
		TotalBudgetSeconds:    profile.TotalBudgetSeconds,
		BlockingSeverity:      profile.BlockingSeverity,
		IncompleteReview:      profile.IncompleteReview,
	}
}

func (s *ProfileSnapshot) resolvedProfile() provider.ResolvedProfile {
	if s == nil {
		return provider.ResolvedProfile{}
	}
	fallback := make([]provider.FallbackEntry, len(s.FallbackList))
	copy(fallback, s.FallbackList)
	return provider.ResolvedProfile{
		Provider:              s.Provider,
		Model:                 s.Model,
		Effort:                s.Effort,
		FallbackList:          fallback,
		FallbackExplicit:      true,
		Focus:                 s.Focus,
		Criteria:              s.Criteria,
		MaxAttempts:           s.MaxAttempts,
		AttemptTimeoutSeconds: s.AttemptTimeoutSeconds,
		TotalBudgetSeconds:    s.TotalBudgetSeconds,
		BlockingSeverity:      s.BlockingSeverity,
		IncompleteReview:      s.IncompleteReview,
	}
}

// PhaseState is the versioned, checksummed contract shared by gate-adjacent
// prepare, execute/resume, and finalize phases. It must never contain
// credential values; strict decoding rejects unknown fields.
type PhaseState struct {
	Version string     `json:"version"`
	Phase   StatePhase `json:"phase"`
	RunID   string     `json:"run_id,omitempty"`

	Repository    string `json:"repository"`
	PRNumber      int    `json:"pr_number"`
	Trigger       string `json:"trigger"`
	EventName     string `json:"event_name,omitempty"`
	Title         string `json:"title,omitempty"`
	TitleRedacted bool   `json:"title_redacted,omitempty"`
	Author        string `json:"author,omitempty"`

	HeadSHA        string   `json:"head_sha"`
	BaseSHA        string   `json:"base_sha,omitempty"`
	HeadRef        string   `json:"head_ref,omitempty"`
	BaseRef        string   `json:"base_ref,omitempty"`
	HeadRepository string   `json:"head_repository,omitempty"`
	OriginURL      string   `json:"origin_url,omitempty"`
	OriginFetch    string   `json:"origin_fetch,omitempty"`
	OriginFetches  []string `json:"origin_fetches,omitempty"`
	Fork           bool     `json:"fork,omitempty"`
	TrustedHead    bool     `json:"trusted_head,omitempty"`
	CheckoutRef    string   `json:"checkout_ref,omitempty"`

	Provider        string           `json:"provider,omitempty"`
	Harness         string           `json:"harness,omitempty"`
	Model           string           `json:"model,omitempty"`
	Effort          string           `json:"effort,omitempty"`
	EffortOverride  string           `json:"effort_override,omitempty"`
	AuthMode        string           `json:"auth_mode,omitempty"`
	Profile         string           `json:"profile,omitempty"`
	ProfileRoute    bool             `json:"profile_route,omitempty"`
	ProfileSnapshot *ProfileSnapshot `json:"profile_snapshot,omitempty"`

	AutoFix             bool            `json:"auto_fix,omitempty"`
	AutoFixRequested    bool            `json:"auto_fix_requested,omitempty"`
	AutoFixDeniedReason string          `json:"auto_fix_denied_reason,omitempty"`
	FixGrant            policy.FixGrant `json:"fix_grant,omitempty"`
	Reviewers           []string        `json:"reviewers,omitempty"`
	ApprovalPolicy      string          `json:"approval_policy,omitempty"`

	Scope   ScopeState           `json:"scope,omitempty"`
	Request review.ReviewRequest `json:"request,omitempty"`
	// RepositoryContext records explicit opt-in to bounded related repository
	// context collection during execute/resume.
	RepositoryContext bool `json:"repository_context,omitempty"`

	SkipReason string `json:"skip_reason,omitempty"`

	TrustedRoot string     `json:"trusted_root,omitempty"`
	PolicyRoot  string     `json:"policy_root,omitempty"`
	Workspace   string     `json:"workspace,omitempty"`
	Hooks       HooksState `json:"hooks,omitempty"`

	StatusHandleWritten bool         `json:"status_handle_written,omitempty"`
	Finalized           bool         `json:"finalized,omitempty"`
	Result              *ResultState `json:"result,omitempty"`
	UpdatedAt           string       `json:"updated_at,omitempty"`

	Integrity string `json:"integrity,omitempty"`
}

// StateFilePath returns the state file path inside stateDir.
func StateFilePath(stateDir string) string {
	return filepath.Join(stateDir, StateFileName)
}

// StatusHandlePath returns the single durable status handle path.
func StatusHandlePath(stateDir string) string {
	return filepath.Join(stateDir, StatusHandleFileName)
}

// EnsureStateDir creates or validates a private per-run state directory.
func EnsureStateDir(stateDir string) error {
	if strings.TrimSpace(stateDir) == "" {
		return review.WrapError(review.ClassInvalidRequest, "ci.state", errors.New("state directory is required"))
	}
	clean := filepath.Clean(stateDir)
	if !filepath.IsAbs(clean) {
		abs, err := filepath.Abs(clean)
		if err != nil {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", err)
		}
		clean = abs
	}
	if clean == string(filepath.Separator) {
		return review.WrapError(review.ClassInvalidRequest, "ci.state", errors.New("state directory must not be the filesystem root"))
	}
	info, err := os.Lstat(clean)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if mkdirErr := os.MkdirAll(filepath.Dir(clean), 0o700); mkdirErr != nil {
			return review.WrapError(review.ClassInternal, "ci.state", mkdirErr)
		}
		if mkdirErr := os.Mkdir(clean, 0o700); mkdirErr != nil {
			return review.WrapError(review.ClassInternal, "ci.state", mkdirErr)
		}
		if chmodErr := os.Chmod(clean, 0o700); chmodErr != nil {
			return review.WrapError(review.ClassInternal, "ci.state", chmodErr)
		}
		return nil
	case err != nil:
		return review.WrapError(review.ClassInternal, "ci.state", err)
	case info.Mode()&os.ModeSymlink != 0:
		return review.WrapError(review.ClassInvalidRequest, "ci.state", errors.New("state directory must not be a symlink"))
	case !info.IsDir():
		return review.WrapError(review.ClassInvalidRequest, "ci.state", errors.New("state path is not a directory"))
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(clean, 0o700); err != nil {
			return review.WrapError(review.ClassInternal, "ci.state", fmt.Errorf("secure state directory: %w", err))
		}
	}
	return nil
}

func checksumState(s *PhaseState) (string, error) {
	copied := *s
	copied.Integrity = ""
	data, err := json.Marshal(copied)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// SaveState atomically writes checksummed phase state with private permissions.
func SaveState(path string, state *PhaseState) error {
	if state == nil {
		return review.WrapError(review.ClassInvalidRequest, "ci.state", errors.New("state is required"))
	}
	copied := *state
	copied.Version = StateVersion
	copied.Integrity = ""
	if err := validateStateFields(&copied); err != nil {
		return err
	}
	sum, err := checksumState(&copied)
	if err != nil {
		return review.WrapError(review.ClassInternal, "ci.state", err)
	}
	copied.Integrity = sum
	data, err := json.MarshalIndent(&copied, "", "  ")
	if err != nil {
		return review.WrapError(review.ClassInternal, "ci.state", err)
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return review.WrapError(review.ClassInternal, "ci.state", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".minao-state-*.tmp")
	if err != nil {
		return review.WrapError(review.ClassInternal, "ci.state", err)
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
		return review.WrapError(review.ClassInternal, "ci.state", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return review.WrapError(review.ClassInternal, "ci.state", err)
	}
	if err := tmp.Close(); err != nil {
		return review.WrapError(review.ClassInternal, "ci.state", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return review.WrapError(review.ClassInternal, "ci.state", err)
	}
	cleanup = false
	*state = copied
	return nil
}

// LoadState reads, strictly decodes, checksum-verifies, and validates phase state.
func LoadState(path string) (PhaseState, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return PhaseState{}, review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("load phase state: %w", err))
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return PhaseState{}, review.WrapError(review.ClassInvalidRequest, "ci.state", errors.New("phase state must be a regular file"))
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return PhaseState{}, review.WrapError(review.ClassInvalidRequest, "ci.state", errors.New("phase state permissions are too broad"))
	}
	if info.Size() > MaxStateBytes {
		return PhaseState{}, review.WrapError(review.ClassInvalidRequest, "ci.state", errors.New("phase state exceeds size limit"))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return PhaseState{}, review.WrapError(review.ClassInvalidRequest, "ci.state", err)
	}
	if len(data) > MaxStateBytes {
		return PhaseState{}, review.WrapError(review.ClassInvalidRequest, "ci.state", errors.New("phase state exceeds size limit"))
	}
	var state PhaseState
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&state); err != nil {
		return PhaseState{}, review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: %v", ErrStateInvalid, err))
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return PhaseState{}, review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: trailing data", ErrStateInvalid))
	}
	if state.Version != StateVersion && state.Version != legacyStateVersionV1 {
		return PhaseState{}, review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: unsupported version %q", ErrStateInvalid, state.Version))
	}
	got := state.Integrity
	want, err := checksumState(&state)
	if err != nil {
		return PhaseState{}, review.WrapError(review.ClassInternal, "ci.state", err)
	}
	if got == "" || got != want {
		return PhaseState{}, review.WrapError(review.ClassInvalidRequest, "ci.state", ErrStateTampered)
	}
	if err := validateStateFields(&state); err != nil {
		return PhaseState{}, err
	}
	return state, nil
}

func validateStateFields(state *PhaseState) error {
	if state == nil {
		return review.WrapError(review.ClassInvalidRequest, "ci.state", ErrStateInvalid)
	}
	if state.Version == "" {
		state.Version = StateVersion
	}
	switch state.Version {
	case StateVersion:
		// Current v2 schema.
	case legacyStateVersionV1:
		// Legacy v1 states predate profile snapshots. They are accepted for
		// migration during execute/resume; the migrated state is always saved
		// as the current version.
		if state.ProfileSnapshot != nil {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: profile_snapshot requires state version %s", ErrStateInvalid, StateVersion))
		}
	default:
		return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: unsupported version %q", ErrStateInvalid, state.Version))
	}
	switch state.Phase {
	case PhasePrepared, PhaseCompleted, PhaseFailed, PhaseSkipped, PhaseCanceled:
	default:
		return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: invalid phase %q", ErrStateInvalid, state.Phase))
	}
	if _, err := intake.RepositoryPath(state.Repository); err != nil {
		return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: repository: %v", ErrStateInvalid, err))
	}
	if state.PRNumber <= 0 {
		return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: PR number must be positive", ErrStateInvalid))
	}
	if err := validateCommitSHA(state.HeadSHA); err != nil {
		return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: head_sha: %v", ErrStateInvalid, err))
	}
	if state.BaseSHA != "" {
		if err := validateCommitSHA(state.BaseSHA); err != nil {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: base_sha: %v", ErrStateInvalid, err))
		}
	}
	if state.CheckoutRef != "" && state.CheckoutRef != state.HeadSHA {
		return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: checkout_ref must match head_sha", ErrStateInvalid))
	}
	switch state.AuthMode {
	case "":
	case AuthModeOAuth, AuthModeWIF, AuthModeLocal:
		if state.Provider == "" || state.Harness == "" || state.Model == "" {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: provider route is incomplete", ErrStateInvalid))
		}
	case AuthModeSkip:
	default:
		return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: invalid auth_mode %q", ErrStateInvalid, state.AuthMode))
	}
	if state.Version == legacyStateVersionV1 {
		// Legacy v1 states carried only the selected profile name. Execute and
		// resume reconstruct a fail-closed snapshot from trusted configuration.
	} else if strings.TrimSpace(state.Profile) == "" {
		if state.ProfileSnapshot != nil {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: profile_snapshot requires a selected profile", ErrStateInvalid))
		}
	} else {
		if state.ProfileSnapshot == nil {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: selected profile requires profile_snapshot", ErrStateInvalid))
		}
		if state.ProfileSnapshot.Name != strings.TrimSpace(state.Profile) {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: profile_snapshot name does not match profile", ErrStateInvalid))
		}
		if err := validateProfileSnapshot(state.ProfileSnapshot); err != nil {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: %v", ErrStateInvalid, err))
		}
	}
	if state.Scope.BaseSHA != "" {
		if err := validateCommitSHA(state.Scope.BaseSHA); err != nil {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: scope base: %v", ErrStateInvalid, err))
		}
	}
	if state.Scope.HeadSHA != "" {
		if err := validateCommitSHA(state.Scope.HeadSHA); err != nil {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: scope head: %v", ErrStateInvalid, err))
		}
		if state.Scope.HeadSHA != state.HeadSHA {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: scope head does not match head_sha", ErrStateInvalid))
		}
	}
	if state.Scope.LastReviewedSHA != "" {
		if err := validateCommitSHA(state.Scope.LastReviewedSHA); err != nil {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: scope last reviewed: %v", ErrStateInvalid, err))
		}
	}
	if state.Scope.Skip && state.SkipReason == "" {
		state.SkipReason = state.Scope.Reason
	}
	for _, path := range []struct {
		name  string
		value string
	}{
		{"trusted_root", state.TrustedRoot},
		{"policy_root", state.PolicyRoot},
		{"workspace", state.Workspace},
	} {
		if path.value == "" {
			continue
		}
		if !filepath.IsAbs(path.value) || strings.ContainsRune(path.value, 0) {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: %s must be an absolute path", ErrStateInvalid, path.name))
		}
	}
	if state.Request.ID != "" {
		if err := state.Request.Validate(); err != nil {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: request: %v", ErrStateInvalid, err))
		}
	}
	for _, reviewer := range state.Reviewers {
		if _, err := publish.ParseReviewer(reviewer); err != nil {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: reviewer: %v", ErrStateInvalid, err))
		}
	}
	for _, entry := range state.Hooks.GitHooks {
		if _, err := normalizeTrackedHooksPath(entry.Path); err != nil {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: hook entry path: %v", ErrStateInvalid, err))
		}
		switch entry.Kind {
		case "file", "symlink", "dir":
		default:
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: invalid hook entry kind %q", ErrStateInvalid, entry.Kind))
		}
	}
	for _, fetch := range state.OriginFetches {
		if strings.TrimSpace(fetch) == "" || validateSafeConfigValue("remote.origin.fetch", fetch) != nil {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: invalid origin_fetches entry", ErrStateInvalid))
		}
	}
	if state.ApprovalPolicy != "" {
		policy, err := publish.NormalizeApprovalPolicy(state.ApprovalPolicy)
		if err != nil {
			return review.WrapError(review.ClassInvalidRequest, "ci.state", fmt.Errorf("%w: %v", ErrStateInvalid, err))
		}
		state.ApprovalPolicy = string(policy)
	}
	return nil
}

// migrateLegacyProfileState upgrades a validated legacy v1 state to the
// current schema. A legacy selected profile is reconstructed fail-closed from
// the trusted configuration; an undefined profile aborts execution.
func migrateLegacyProfileState(state *PhaseState, cfg provider.Config) error {
	if state == nil {
		return review.WrapError(review.ClassInvalidRequest, "ci.state", ErrStateInvalid)
	}
	if state.Profile != "" {
		active, err := cfg.ActiveProfile()
		if err != nil {
			return err
		}
		if active == nil {
			return fmt.Errorf("legacy v1 selected profile %q is not defined in trusted configuration", state.Profile)
		}
		canonical := active.Clone()
		if override := strings.TrimSpace(state.EffortOverride); override != "" {
			canonical.Effort = override
		}
		state.ProfileSnapshot = snapshotProfile(state.Profile, canonical)
	}
	state.Version = StateVersion
	return nil
}

func validateProfileSnapshot(s *ProfileSnapshot) error {
	if s == nil {
		return errors.New("profile snapshot is nil")
	}
	if strings.TrimSpace(s.Name) == "" || len(s.Name) > 128 || strings.ContainsRune(s.Name, 0) {
		return errors.New("profile snapshot name is invalid")
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"provider", s.Provider},
		{"model", s.Model},
		{"effort", s.Effort},
	} {
		if strings.ContainsRune(field.value, 0) {
			return fmt.Errorf("profile snapshot %s contains NUL", field.name)
		}
	}
	if len(s.Effort) > 64 {
		return errors.New("profile snapshot effort is too long")
	}
	if utf8.RuneCountInString(s.Focus) > provider.MaxProfileFocusBytes || strings.ContainsRune(s.Focus, 0) {
		return errors.New("profile snapshot focus is too long or invalid")
	}
	if utf8.RuneCountInString(s.Criteria) > provider.MaxProfileCriteriaBytes || strings.ContainsRune(s.Criteria, 0) {
		return errors.New("profile snapshot criteria is too long or invalid")
	}
	if s.MaxAttempts < 0 || s.MaxAttempts > provider.MaxProfileMaxAttempts {
		return errors.New("profile snapshot max attempts is out of range")
	}
	if s.AttemptTimeoutSeconds < 0 || s.AttemptTimeoutSeconds > provider.MaxProfileAttemptTimeoutSeconds {
		return errors.New("profile snapshot attempt timeout is out of range")
	}
	if s.TotalBudgetSeconds < 0 || s.TotalBudgetSeconds > provider.MaxProfileTotalBudgetSeconds {
		return errors.New("profile snapshot total budget is out of range")
	}
	switch strings.ToLower(strings.TrimSpace(s.BlockingSeverity)) {
	case "", provider.BlockingSeverityNone, "low", "medium", "high", "critical":
	default:
		return errors.New("profile snapshot blocking severity is invalid")
	}
	switch strings.ToLower(strings.TrimSpace(s.IncompleteReview)) {
	case "", provider.IncompleteReviewComment, provider.IncompleteReviewFail:
	default:
		return errors.New("profile snapshot incomplete review policy is invalid")
	}
	for i, entry := range s.FallbackList {
		if strings.TrimSpace(entry.Provider) == "" || strings.TrimSpace(entry.Model) == "" ||
			strings.ContainsRune(entry.Provider, 0) || strings.ContainsRune(entry.Model, 0) {
			return fmt.Errorf("profile snapshot fallback_list[%d] is invalid", i)
		}
	}
	return nil
}

func validateCommitSHA(value string) error {
	if !intake.ValidCommitSHA(value) {
		return errors.New("must be a 40- or 64-character lowercase commit id")
	}
	return nil
}

// validateStateHasNoSecrets refuses to persist a state blob containing any
// known credential value. This is defense in depth on top of the typed schema.
func validateStateHasNoSecrets(state *PhaseState, secrets []string) error {
	if state == nil || len(secrets) == 0 {
		return nil
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	text := string(data)
	for _, secret := range secrets {
		if len(secret) < 4 {
			continue
		}
		if strings.Contains(text, secret) {
			return review.WrapError(review.ClassInternal, "ci.state", errors.New("refusing to serialize credential material into phase state"))
		}
	}
	return nil
}

// LoadStatusHandle reads the single durable status handle for this state dir.
func LoadStatusHandle(stateDir string) (publish.StatusHandle, error) {
	return publish.LoadStatusHandle(StatusHandlePath(stateDir))
}

// SaveStatusHandle writes the single durable status handle with 0600 permissions.
func SaveStatusHandle(stateDir string, handle publish.StatusHandle) error {
	if err := EnsureStateDir(stateDir); err != nil {
		return err
	}
	return publish.SaveStatusHandle(StatusHandlePath(stateDir), handle)
}

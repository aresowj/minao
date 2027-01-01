// Package ci implements the reference GitHub Actions bridge phases for
// Minao: gate, debounce, prepare, execute/resume, and finalize. Phases
// exchange a versioned, checksummed, credential-free state file and one durable
// status-comment handle stored in a private temporary directory.
package ci

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/engine"
	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
	rt "github.com/aresowj/minao/internal/runtime"
)

const (
	// MaxEventBytes bounds a GitHub event payload read from disk.
	MaxEventBytes = 8 << 20
	// DefaultStepBudget bounds one chained execute/resume step.
	DefaultStepBudget = 40 * time.Minute
)

// FixAuthorization is the trusted fix state passed to backend construction.
type FixAuthorization struct {
	Requested  bool
	Authorized bool
	Grant      policy.FixGrant
}

// ActionPlanInput is the secret-free input for building Claude composite
// action prompt and argument outputs.
type ActionPlanInput struct {
	ProjectInstructions  string
	PathRules            string
	Focus                string
	Criteria             string
	PRNumber             string
	AutoFix              bool
	ReviewMode           string
	LastReviewedSHA      string
	ReviewHead           string
	ReviewBase           string
	Model                string
	Effort               string
	GitHubRepository     string
	GitHubWorkspace      string
	Home                 string
	ShellMode            string
	AllowedShellCommands []string
}

// ActionPlan is the prompt/args contract consumed by the bundled Claude
// composite action.
type ActionPlan struct {
	Prompt string `json:"prompt"`
	Args   string `json:"args"`
}

// Options injects host dependencies into a Runner. The CLI composition root
// wires concrete backend and Claude action adapters through BackendFor,
// ActionPlanner, and ActionFor.
type Options struct {
	Environ    []string
	WorkDir    string
	Home       string
	PathEnv    string
	Stdout     io.Writer
	Stderr     io.Writer
	HTTPClient *http.Client
	Discovery  provider.Discovery
	Now        func() time.Time
	TempParent string
	GitPath    string

	Config   *provider.Config
	Registry *provider.Registry

	BackendFor    func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider, model string, fix FixAuthorization) (review.Backend, error)
	ActionPlanner func(ActionPlanInput) (ActionPlan, error)
	ActionFor     func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider) (*engine.ActionBridge, error)
}

// Runner executes CI bridge phases.
type Runner struct {
	opts Options
}

// NewRunner constructs a Runner with safe defaults.
func NewRunner(opts Options) *Runner {
	if opts.Environ == nil {
		opts.Environ = os.Environ()
	} else {
		opts.Environ = rt.CloneEnv(opts.Environ)
	}
	if opts.Stdout == nil {
		opts.Stdout = io.Discard
	}
	if opts.Stderr == nil {
		opts.Stderr = io.Discard
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Discovery == nil {
		opts.Discovery = provider.NewOSDiscovery()
	}
	return &Runner{opts: opts}
}

// GateRequest carries event data for the pure trigger/concurrency decision.
type GateRequest struct {
	EventName   string
	EventPath   string
	EventData   []byte
	Repository  string
	RunID       string
	PRNumber    int
	ResolveHead bool
}

// GateResult mirrors the workflow gate outputs plus resolved head metadata.
type GateResult struct {
	ShouldRun        bool   `json:"should_run"`
	ConcurrencyGroup string `json:"concurrency_group"`
	Trigger          string `json:"trigger,omitempty"`
	PRNumber         int    `json:"pr_number,omitempty"`
	CancelInFlight   bool   `json:"cancel_in_flight,omitempty"`
	HeadSHA          string `json:"head_sha,omitempty"`
	HeadRepository   string `json:"head_repository,omitempty"`
	Fork             bool   `json:"fork,omitempty"`
	Trusted          bool   `json:"trusted,omitempty"`
	CheckoutRef      string `json:"checkout_ref,omitempty"`
}

// DebounceRequest carries event/API inputs for synchronize debouncing.
type DebounceRequest struct {
	EventName     string
	EventPath     string
	EventData     []byte
	Repository    string
	PRNumber      int
	RunID         string
	HeadSHA       string
	WorkflowPath  string
	WindowMinutes int
}

// DebounceResult is the debounce decision plus its human reason.
type DebounceResult intake.DebounceDecision

// PrepareRequest configures the prepare phase.
type PrepareRequest struct {
	StateDir          string
	TrustedRoot       string
	PolicyRoot        string
	Workspace         string
	EventName         string
	EventPath         string
	EventData         []byte
	Repository        string
	PRNumber          int
	RunID             string
	RepositoryContext bool
}

// PrepareResult is the safe output of the prepare phase.
type PrepareResult struct {
	StateVersion        string   `json:"state_version"`
	AuthMode            string   `json:"auth_mode"`
	Provider            string   `json:"provider,omitempty"`
	Harness             string   `json:"harness,omitempty"`
	Model               string   `json:"model,omitempty"`
	Effort              string   `json:"effort,omitempty"`
	AutoFix             bool     `json:"auto_fix"`
	AutoFixDeniedReason string   `json:"auto_fix_denied_reason,omitempty"`
	Skip                bool     `json:"skip"`
	SkipReason          string   `json:"skip_reason,omitempty"`
	Limitations         []string `json:"limitations,omitempty"`
	CommentID           int64    `json:"comment_id,omitempty"`
	ClaudePrompt        string   `json:"claude_prompt,omitempty"`
	ClaudeArgs          string   `json:"claude_args,omitempty"`
	PromptBytes         int      `json:"prompt_bytes,omitempty"`
	PromptSHA256        string   `json:"prompt_sha256,omitempty"`
}

// RunRequest configures execute and resume phases.
type RunRequest struct {
	StateDir        string
	TrustedRoot     string
	PolicyRoot      string
	Workspace       string
	StepBudget      time.Duration
	TimeoutOverride time.Duration
	ExecutionFile   string
	ActionOutcome   string
	ActionExitCode  int
}

// RunResult is the safe summary returned by execute/resume.
type RunResult struct {
	Phase          string           `json:"phase"`
	Status         string           `json:"status,omitempty"`
	Verdict        string           `json:"verdict,omitempty"`
	Published      bool             `json:"published,omitempty"`
	RequestedEvent string           `json:"requested_event,omitempty"`
	SubmittedEvent string           `json:"submitted_event,omitempty"`
	Fallback       bool             `json:"fallback,omitempty"`
	Dismissed      int              `json:"dismissed,omitempty"`
	Reason         string           `json:"reason,omitempty"`
	Coverage       *review.Coverage `json:"coverage,omitempty"`
}

// FinalizeRequest configures the always-run finalize phase.
type FinalizeRequest struct {
	StateDir  string
	Workspace string
	JobStatus string
	Reason    string
	ExitCode  int
}

// FinalizeResult reports terminal status handling and cleanup.
type FinalizeResult struct {
	Finalized  bool   `json:"finalized"`
	StatusKind string `json:"status_kind,omitempty"`
	CommentID  int64  `json:"comment_id,omitempty"`
	Cleaned    bool   `json:"cleaned"`
}

var effortTokenRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
var runIDTokenRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

func (r *Runner) nowString() string {
	return r.opts.Now().UTC().Format(time.RFC3339)
}

func sha256Hex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("%x", sum)
}

func sanitizeOriginURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\x00\r\n") {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		// Reject URLs carrying userinfo so credentials never enter snapshot config.
		if at := strings.Index(trimmed, "@"); at >= 0 {
			scheme := strings.Index(trimmed, "://")
			hostStart := scheme + 3
			if at > hostStart && !strings.Contains(trimmed[hostStart:at], "/") {
				trimmed = trimmed[:hostStart] + trimmed[at+1:]
			}
		}
	}
	return trimmed
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func firstError(err error, fallback error) error {
	if err != nil {
		return err
	}
	return fallback
}

func safeMessage(err error, secrets []string) string {
	if err == nil {
		return ""
	}
	message := rt.NewRedactor(secrets...).Redact(err.Error())
	message = strings.ReplaceAll(message, "\r", " ")
	message = strings.ReplaceAll(message, "\n", " ")
	if len(message) > 512 {
		message = message[:509] + "..."
	}
	return strings.TrimSpace(message)
}

func invalid(op, format string, args ...any) error {
	return review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf(format, args...))
}

func wrapClass(err error, class review.ErrorClass, op string) error {
	if err == nil {
		return nil
	}
	if review.ErrorClassOf(err) != review.ClassInternal {
		return err
	}
	return review.WrapError(class, op, err)
}

func wrapContext(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return review.WrapError(review.ClassTimeout, op, err)
	}
	return review.WrapError(review.ClassCanceled, op, err)
}

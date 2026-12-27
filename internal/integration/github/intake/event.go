package intake

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const (
	// EventIssueComment is the issue_comment webhook event.
	EventIssueComment = "issue_comment"
	// EventPullRequest is the pull_request webhook event.
	EventPullRequest = "pull_request"
	// EventWorkflowDispatch is the workflow_dispatch manual trigger.
	EventWorkflowDispatch = "workflow_dispatch"

	ActionOpened         = "opened"
	ActionSynchronize    = "synchronize"
	ActionLabeled        = "labeled"
	ActionReadyForReview = "ready_for_review"
	ActionClosed         = "closed"

	// DefaultProvider matches the provider registry default when a /review
	// comment does not name one.
	DefaultProvider = "commandcode"
)

// Trigger identifiers used by the workflow parity contract.
const (
	TriggerManual         = "manual"
	TriggerPullRequest    = "pull_request"
	TriggerSynchronize    = "synchronize"
	TriggerReadyForReview = "ready_for_review"
	TriggerLabel          = "label"
)

// Errors returned by event and comment parsing.
var (
	ErrNoReviewCommand       = errors.New("Comment does not contain a /review command.")
	ErrUnsupportedProvider   = errors.New("Unsupported provider")
	ErrUnsupportedReviewFlag = errors.New("Unsupported /review flag")
	ErrLabelNotMapped        = errors.New("Label is not mapped to a provider")
	ErrUnsupportedEvent      = errors.New("Unsupported event")
	ErrUnauthorizedComment   = errors.New("Comment is not authorized to trigger a review")
)

// Comment carries the normalized issue_comment fields needed by the gate.
type Comment struct {
	Author            string `json:"author,omitempty"`
	AuthorAssociation string `json:"author_association,omitempty"`
	UserType          string `json:"user_type,omitempty"`
	Body              string `json:"body,omitempty"`
}

// DispatchInputs are the trusted workflow_dispatch operator inputs.
type DispatchInputs struct {
	PRNumber       int    `json:"pr_number,omitempty"`
	Provider       string `json:"provider,omitempty"`
	ModelOverride  string `json:"model_override,omitempty"`
	EffortOverride string `json:"effort_override,omitempty"`
	AutoFix        bool   `json:"auto_fix,omitempty"`
}

// Event is a normalized GitHub event payload. RunID is supplied by the
// Actions context rather than the webhook body.
type Event struct {
	Name               string         `json:"event_name"`
	Action             string         `json:"action,omitempty"`
	RunID              string         `json:"run_id,omitempty"`
	Repository         string         `json:"repository,omitempty"`
	PRNumber           int            `json:"pr_number,omitempty"`
	IssueNumber        int            `json:"issue_number,omitempty"`
	Draft              bool           `json:"draft,omitempty"`
	Label              string         `json:"label,omitempty"`
	HeadSHA            string         `json:"head_sha,omitempty"`
	HeadRepository     string         `json:"head_repository,omitempty"`
	IssueIsPullRequest bool           `json:"issue_is_pull_request,omitempty"`
	Actor              string         `json:"actor,omitempty"`
	Comment            Comment        `json:"comment,omitempty"`
	Dispatch           DispatchInputs `json:"dispatch,omitempty"`
}

// Number returns the PR number referenced by the event using the workflow's
// precedence: issue number, PR event number, then dispatch input.
func (e Event) Number() int {
	if e.IssueNumber > 0 {
		return e.IssueNumber
	}
	if e.PRNumber > 0 {
		return e.PRNumber
	}
	return e.Dispatch.PRNumber
}

// ParseWebhook parses a GitHub webhook/dispatch JSON payload for eventName.
// Repository and run ID may be overlaid by the caller from the Actions context.
func ParseWebhook(eventName string, payload []byte) (Event, error) {
	var raw struct {
		Action     string `json:"action"`
		Repository *struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Sender *struct {
			Login string `json:"login"`
		} `json:"sender"`
		Issue *struct {
			Number      int             `json:"number"`
			PullRequest json.RawMessage `json:"pull_request"`
		} `json:"issue"`
		Comment *struct {
			Body              string `json:"body"`
			AuthorAssociation string `json:"author_association"`
			User              *struct {
				Login string `json:"login"`
				Type  string `json:"type"`
			} `json:"user"`
		} `json:"comment"`
		PullRequest *struct {
			Number int  `json:"number"`
			Draft  bool `json:"draft"`
			Head   struct {
				SHA  string `json:"sha"`
				Ref  string `json:"ref"`
				Repo *struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			} `json:"head"`
			Base struct {
				SHA  string `json:"sha"`
				Ref  string `json:"ref"`
				Repo *struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			} `json:"base"`
		} `json:"pull_request"`
		Label *struct {
			Name string `json:"name"`
		} `json:"label"`
		Inputs map[string]json.RawMessage `json:"inputs"`
	}
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &raw); err != nil {
			return Event{}, fmt.Errorf("github intake: decode %s payload: %w", eventName, err)
		}
	}
	ev := Event{
		Name:   eventName,
		Action: raw.Action,
	}
	if raw.Repository != nil {
		ev.Repository = raw.Repository.FullName
	}
	if raw.Sender != nil {
		ev.Actor = raw.Sender.Login
	}
	switch eventName {
	case EventIssueComment:
		if raw.Issue != nil {
			ev.IssueNumber = raw.Issue.Number
			ev.IssueIsPullRequest = len(raw.Issue.PullRequest) > 0 && string(raw.Issue.PullRequest) != "null"
		}
		if raw.Comment != nil {
			ev.Comment.AuthorAssociation = raw.Comment.AuthorAssociation
			ev.Comment.Body = raw.Comment.Body
			if raw.Comment.User != nil {
				ev.Comment.UserType = raw.Comment.User.Type
				ev.Comment.Author = raw.Comment.User.Login
				if ev.Actor == "" {
					ev.Actor = raw.Comment.User.Login
				}
			}
		}
	case EventPullRequest:
		if raw.PullRequest != nil {
			ev.PRNumber = raw.PullRequest.Number
			ev.Draft = raw.PullRequest.Draft
			ev.HeadSHA = raw.PullRequest.Head.SHA
			if raw.PullRequest.Head.Repo != nil {
				ev.HeadRepository = raw.PullRequest.Head.Repo.FullName
			}
		}
		if raw.Label != nil {
			ev.Label = raw.Label.Name
		}
	case EventWorkflowDispatch:
		if err := parseDispatchInputs(raw.Inputs, &ev.Dispatch); err != nil {
			return Event{}, err
		}
	}
	return ev, nil
}

func parseDispatchInputs(inputs map[string]json.RawMessage, out *DispatchInputs) error {
	if len(inputs) == 0 {
		return nil
	}
	for key, target := range map[string]*string{
		"provider":        &out.Provider,
		"model_override":  &out.ModelOverride,
		"effort_override": &out.EffortOverride,
	} {
		raw, ok := inputs[key]
		if !ok {
			continue
		}
		value, err := rawInputString(raw)
		if err != nil {
			return fmt.Errorf("github intake: input %s: %w", key, err)
		}
		*target = value
	}
	if raw, ok := inputs["pr_number"]; ok {
		value, err := rawInputInt(raw)
		if err != nil {
			return fmt.Errorf("github intake: input pr_number: %w", err)
		}
		out.PRNumber = value
	}
	if raw, ok := inputs["auto_fix"]; ok {
		value, err := rawInputBool(raw)
		if err != nil {
			return fmt.Errorf("github intake: input auto_fix: %w", err)
		}
		out.AutoFix = value
	}
	return nil
}

func rawInputString(raw json.RawMessage) (string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return strconv.FormatBool(b), nil
	}
	var n json.Number
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&n); err == nil {
		return n.String(), nil
	}
	return "", fmt.Errorf("unsupported value %s", trimmed)
}

func rawInputInt(raw json.RawMessage) (int, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, nil
	}
	var n int
	if err := json.Unmarshal(raw, &n); err == nil {
		return n, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return 0, nil
		}
		value, err := strconv.Atoi(s)
		if err != nil {
			return 0, fmt.Errorf("invalid integer %q", s)
		}
		return value, nil
	}
	return 0, fmt.Errorf("invalid integer %s", trimmed)
}

func rawInputBool(raw json.RawMessage) (bool, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return false, nil
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return b, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return false, nil
		}
		value, err := strconv.ParseBool(s)
		if err != nil {
			return false, fmt.Errorf("invalid boolean %q", s)
		}
		return value, nil
	}
	return false, fmt.Errorf("invalid boolean %s", trimmed)
}

// GateDecision mirrors the workflow gate outputs plus the trigger identifier
// used for review scope. CancelInFlight is set for a closed PR event, which
// lands in the PR concurrency group without starting a review.
type GateDecision struct {
	ShouldRun        bool   `json:"should_run"`
	ConcurrencyGroup string `json:"concurrency_group"`
	Trigger          string `json:"trigger,omitempty"`
	PRNumber         int    `json:"pr_number,omitempty"`
	CancelInFlight   bool   `json:"cancel_in_flight,omitempty"`
}

// EvaluateGate computes the review trigger and concurrency group for an event.
// It is pure: duplicate or reordered deliveries produce the same decision and
// no state carries between calls.
func EvaluateGate(event Event) GateDecision {
	shouldRun := false
	groupTrigger := false
	trigger := ""
	cancelInFlight := false
	switch event.Name {
	case EventIssueComment:
		// Keep this check in sync with TriggerPolicy, which is constrained to
		// the same fixed gate association set.
		if event.IssueIsPullRequest &&
			event.Comment.UserType != "Bot" &&
			!strings.HasSuffix(event.Actor, "[bot]") &&
			gateCommentAssociations[event.Comment.AuthorAssociation] &&
			strings.HasPrefix(event.Comment.Body, "/review") {
			shouldRun = true
			groupTrigger = true
			trigger = TriggerManual
		}
	case EventPullRequest:
		switch event.Action {
		case ActionClosed:
			groupTrigger = true
			cancelInFlight = true
		case ActionReadyForReview:
			shouldRun = true
			groupTrigger = true
			trigger = TriggerReadyForReview
		case ActionOpened, ActionSynchronize:
			if !event.Draft {
				shouldRun = true
				groupTrigger = true
				if event.Action == ActionOpened {
					trigger = TriggerPullRequest
				} else {
					trigger = TriggerSynchronize
				}
			}
		case ActionLabeled:
			if isGateReviewLabel(event.Label) {
				shouldRun = true
				groupTrigger = true
				trigger = TriggerLabel
			}
		}
	case EventWorkflowDispatch:
		shouldRun = true
		groupTrigger = true
		trigger = TriggerManual
	}
	prNumber := event.Number()
	group := fmt.Sprintf("pr-review-noop-%s", event.RunID)
	if groupTrigger && prNumber > 0 {
		group = fmt.Sprintf("pr-review-%d", prNumber)
	}
	return GateDecision{
		ShouldRun:        shouldRun,
		ConcurrencyGroup: group,
		Trigger:          trigger,
		PRNumber:         prNumber,
		CancelInFlight:   cancelInFlight,
	}
}

// CommentCommand is the parsed /review command from an untrusted PR comment.
// Model and effort overrides are never applied; IgnoredCommentOverride records
// that one was present and discarded.
type CommentCommand struct {
	Provider               string `json:"provider"`
	ExplicitProvider       bool   `json:"explicitProvider"`
	IgnoredCommentOverride bool   `json:"ignoredCommentOverride"`
	AutoFix                bool   `json:"autoFix"`
}

var reviewCommandLine = regexp.MustCompile(`(?:^|[ \t\r\f\v])/review(?:[ \t\r\f\v]|$)`)

// ParseComment parses the first /review command line from commentBody using
// the legacy default trigger policy. The provider defaults to DefaultProvider
// and is validated against the known providers. Comment-authored model/effort
// overrides are ignored but flagged.
func ParseComment(commentBody string) (CommentCommand, error) {
	policy, err := legacyDefaultTriggerPolicy()
	if err != nil {
		return CommentCommand{}, err
	}
	return ParseCommentWithPolicy(commentBody, policy)
}

// ParseCommentWithDefault parses a /review comment using defaultProvider when
// the comment does not explicitly select one.
func ParseCommentWithDefault(commentBody, defaultProvider string) (CommentCommand, error) {
	policy, err := legacyDefaultTriggerPolicy()
	if err != nil {
		return CommentCommand{}, err
	}
	policy, err = policy.withDefaultProvider(defaultProvider)
	if err != nil {
		return CommentCommand{}, err
	}
	return ParseCommentWithPolicy(commentBody, policy)
}

// ParseCommentWithPolicy parses a /review command using the trusted trigger
// policy for provider names, aliases, and default selection.
func ParseCommentWithPolicy(commentBody string, policy TriggerPolicy) (CommentCommand, error) {
	var reviewLine string
	found := false
	for _, line := range strings.Split(commentBody, "\n") {
		if reviewCommandLine.MatchString(line) {
			reviewLine = line
			found = true
			break
		}
	}
	if !found {
		return CommentCommand{}, ErrNoReviewCommand
	}
	idx := strings.Index(reviewLine, "/review")
	if idx < 0 {
		return CommentCommand{}, ErrNoReviewCommand
	}
	cmdPart := strings.ReplaceAll(reviewLine[idx+len("/review"):], "\r", "")
	cmdPart = strings.TrimSpace(cmdPart)
	tokens := strings.Fields(cmdPart)

	selectedProvider := ""
	ignoredOverride := false
	autoFix := false
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch {
		case tok == "--fix":
			autoFix = true
		case strings.HasPrefix(tok, "provider="):
			selectedProvider = strings.TrimPrefix(tok, "provider=")
		case tok == "--provider":
			i++
			if i >= len(tokens) {
				return CommentCommand{}, fmt.Errorf("%w: --provider requires a value", ErrUnsupportedReviewFlag)
			}
			selectedProvider = tokens[i]
		case strings.HasPrefix(tok, "--provider="):
			selectedProvider = strings.TrimPrefix(tok, "--provider=")
		case strings.HasPrefix(tok, "model=") ||
			tok == "--model" ||
			strings.HasPrefix(tok, "--model=") ||
			strings.HasPrefix(tok, "effort=") ||
			tok == "--effort" ||
			strings.HasPrefix(tok, "--effort="):
			ignoredOverride = true
			if tok == "--model" || tok == "--effort" {
				i++
			}
		case strings.HasPrefix(tok, "--"):
			return CommentCommand{}, fmt.Errorf("%w '%s'.", ErrUnsupportedReviewFlag, tok)
		default:
			if selectedProvider == "" {
				selectedProvider = tok
			}
		}
	}

	explicitProvider := selectedProvider != ""
	if selectedProvider == "" {
		selectedProvider = policy.DefaultProvider()
	}
	if selectedProvider == "" {
		return CommentCommand{}, policy.unsupportedProviderError(selectedProvider)
	}
	canonical, ok := policy.ResolveProvider(selectedProvider)
	if !ok {
		return CommentCommand{}, policy.unsupportedProviderError(selectedProvider)
	}
	return CommentCommand{
		Provider:               canonical,
		ExplicitProvider:       explicitProvider,
		IgnoredCommentOverride: ignoredOverride,
		AutoFix:                autoFix,
	}, nil
}

// TriggerResolution is the event-derived configuration passed to provider
// resolution. Empty Provider means the repository/default provider should be
// used. Comment model overrides are reported as ignored and never copied into
// ModelOverride.
type TriggerResolution struct {
	PRNumber               int    `json:"pr_number,omitempty"`
	Trigger                string `json:"trigger,omitempty"`
	Provider               string `json:"provider,omitempty"`
	ExplicitProvider       bool   `json:"explicit_provider,omitempty"`
	ModelOverride          string `json:"model_override,omitempty"`
	EffortOverride         string `json:"effort_override,omitempty"`
	AutoFix                bool   `json:"auto_fix,omitempty"`
	IgnoredCommentOverride bool   `json:"ignored_comment_override,omitempty"`
}

// ResolveTrigger applies the workflow's event-to-configuration rules using
// the legacy default trigger policy.
func ResolveTrigger(event Event) (TriggerResolution, error) {
	policy, err := legacyDefaultTriggerPolicy()
	if err != nil {
		return TriggerResolution{}, err
	}
	return ResolveTriggerWithPolicy(event, policy)
}

// ResolveTriggerWithPolicy applies the workflow's event-to-configuration
// rules using the trusted policy. Labels must map to an allowed provider;
// comment model/effort overrides stay empty; workflow_dispatch inputs are the
// only source of operator overrides. Comments must carry an allowed
// association and must not be bots before any provider selection is honored.
func ResolveTriggerWithPolicy(event Event, policy TriggerPolicy) (TriggerResolution, error) {
	decision := EvaluateGate(event)
	res := TriggerResolution{
		PRNumber: event.Number(),
		Trigger:  decision.Trigger,
	}
	switch event.Name {
	case EventIssueComment:
		if err := authorizeComment(policy, event); err != nil {
			return res, err
		}
		cmd, err := ParseCommentWithPolicy(event.Comment.Body, policy)
		if err != nil {
			return res, err
		}
		if cmd.ExplicitProvider {
			res.Provider = cmd.Provider
			res.ExplicitProvider = true
		}
		res.AutoFix = cmd.AutoFix
		res.IgnoredCommentOverride = cmd.IgnoredCommentOverride
	case EventPullRequest:
		switch event.Action {
		case ActionReadyForReview, ActionOpened, ActionSynchronize:
			// Automatic triggers always use repository/default routing.
		case ActionLabeled:
			if !isGateReviewLabel(event.Label) {
				return res, fmt.Errorf("%w: %q", ErrLabelNotMapped, event.Label)
			}
			provider, ok := policy.ProviderForReviewLabel(event.Label)
			if !ok {
				return res, fmt.Errorf("%w: %q", ErrLabelNotMapped, event.Label)
			}
			if provider != "" {
				res.Provider = provider
				res.ExplicitProvider = true
			}
		case ActionClosed:
			// Closed only cancels; no configuration is consumed.
		default:
			return res, fmt.Errorf("%w 'pull_request:%s'", ErrUnsupportedEvent, event.Action)
		}
	case EventWorkflowDispatch:
		provider := strings.ToLower(strings.TrimSpace(event.Dispatch.Provider))
		if provider != "" {
			canonical, ok := policy.ResolveProvider(provider)
			if !ok {
				return res, policy.unsupportedProviderError(provider)
			}
			res.Provider = canonical
			res.ExplicitProvider = true
		}
		res.ModelOverride = event.Dispatch.ModelOverride
		res.EffortOverride = event.Dispatch.EffortOverride
		res.AutoFix = event.Dispatch.AutoFix
	default:
		return res, fmt.Errorf("%w '%s'", ErrUnsupportedEvent, event.Name)
	}
	return res, nil
}

func authorizeComment(policy TriggerPolicy, event Event) error {
	if !event.IssueIsPullRequest {
		return fmt.Errorf("%w: comment is not on a pull request", ErrUnauthorizedComment)
	}
	if event.Comment.UserType == "Bot" || strings.HasSuffix(event.Actor, "[bot]") {
		return fmt.Errorf("%w: bot comments cannot trigger reviews", ErrUnauthorizedComment)
	}
	if !policy.AllowsCommentAssociation(event.Comment.AuthorAssociation) {
		return fmt.Errorf("%w: association %q is not allowed", ErrUnauthorizedComment, event.Comment.AuthorAssociation)
	}
	return nil
}

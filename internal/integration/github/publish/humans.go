package publish

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/aresowj/freshayes/internal/integration/github/intake"
)

// ReviewerKind distinguishes individual user and organization team specs.
type ReviewerKind string

const (
	ReviewerUser ReviewerKind = "user"
	ReviewerTeam ReviewerKind = "team"
)

// ReviewerSpec is one parsed --reviewer value.
type ReviewerSpec struct {
	Raw   string       `json:"raw"`
	Kind  ReviewerKind `json:"kind"`
	Login string       `json:"login,omitempty"`
	Org   string       `json:"org,omitempty"`
	Team  string       `json:"team,omitempty"`
}

func validGitHubLogin(value string) bool {
	if len(value) < 1 || len(value) > 39 {
		return false
	}
	prevHyphen := false
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9'):
			prevHyphen = false
		case c == '-':
			if i == 0 || i == len(value)-1 || prevHyphen {
				return false
			}
			prevHyphen = true
		default:
			return false
		}
	}
	return true
}

func validTeamSlug(value string) bool {
	if len(value) < 1 || len(value) > 100 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

// ParseReviewer parses explicit --reviewer syntax: @login or @org/team.
func ParseReviewer(raw string) (ReviewerSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "@") {
		return ReviewerSpec{}, invalidError("ParseReviewer", "reviewer %q must start with @", raw)
	}
	body := strings.TrimPrefix(trimmed, "@")
	if body == "" || strings.HasPrefix(body, "@") {
		return ReviewerSpec{}, invalidError("ParseReviewer", "reviewer %q is empty or malformed", raw)
	}
	if strings.Contains(body, "/") {
		parts := strings.Split(body, "/")
		if len(parts) != 2 || !validGitHubLogin(parts[0]) || !validTeamSlug(parts[1]) {
			return ReviewerSpec{}, invalidError("ParseReviewer", "reviewer %q must be @org/team", raw)
		}
		return ReviewerSpec{
			Raw:  trimmed,
			Kind: ReviewerTeam,
			Org:  parts[0],
			Team: parts[1],
		}, nil
	}
	if !validGitHubLogin(body) {
		return ReviewerSpec{}, invalidError("ParseReviewer", "reviewer %q is not a valid GitHub login", raw)
	}
	return ReviewerSpec{Raw: trimmed, Kind: ReviewerUser, Login: body}, nil
}

// ParseReviewers parses a list of explicit reviewer specs.
func ParseReviewers(raws []string) ([]ReviewerSpec, error) {
	specs := make([]ReviewerSpec, 0, len(raws))
	for _, raw := range raws {
		spec, err := ParseReviewer(raw)
		if err != nil {
			return nil, err
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

// ReviewerRequest asks for explicit human reviewers on one PR. Publish must be
// true to perform writes; otherwise the request is validated and planned only.
type ReviewerRequest struct {
	Repository string   `json:"repository,omitempty"`
	PRNumber   int      `json:"pr_number,omitempty"`
	HeadSHA    string   `json:"head_sha,omitempty"`
	Reviewers  []string `json:"reviewers"`
	Publish    bool     `json:"publish"`
	Trigger    string   `json:"trigger,omitempty"`
	Actor      string   `json:"actor,omitempty"`
}

// ReviewerOutcome reports planned, deduplicated and requested reviewers plus
// any partial per-target failures.
type ReviewerOutcome struct {
	Published                 bool      `json:"published"`
	RequestedReviewers        []string  `json:"requested_reviewers,omitempty"`
	RequestedTeams            []string  `json:"requested_teams,omitempty"`
	AlreadyRequestedReviewers []string  `json:"already_requested_reviewers,omitempty"`
	AlreadyRequestedTeams     []string  `json:"already_requested_teams,omitempty"`
	PlannedReviewers          []string  `json:"planned_reviewers,omitempty"`
	PlannedTeams              []string  `json:"planned_teams,omitempty"`
	Failures                  []Failure `json:"failures,omitempty"`
}

// ReviewerRequesterOptions configures the human reviewer requester.
type ReviewerRequesterOptions struct {
	Client     *intake.Client
	Repository string
	PRNumber   int
	Actor      string
	// Redactor masks caller-known private details in recorded failures.
	Redactor Redactor
}

// ReviewerRequester validates and requests explicit human reviewers. It never
// waits for human approval and never changes branch protection.
type ReviewerRequester struct {
	client     *intake.Client
	repository string
	prNumber   int
	actor      string
	redactor   Redactor
}

// NewReviewerRequester constructs a reviewer requester.
func NewReviewerRequester(opts ReviewerRequesterOptions) (*ReviewerRequester, error) {
	if opts.Client == nil {
		return nil, invalidError("NewReviewerRequester", "client is required")
	}
	return &ReviewerRequester{
		client:     opts.Client,
		repository: strings.TrimSpace(opts.Repository),
		prNumber:   opts.PRNumber,
		actor:      strings.TrimSpace(opts.Actor),
		redactor:   opts.Redactor,
	}, nil
}

// RequestReviewers is an alias for Request.
func (r *ReviewerRequester) RequestReviewers(ctx context.Context, req ReviewerRequest) (ReviewerOutcome, error) {
	return r.Request(ctx, req)
}

// Request validates explicit --reviewer specs against the repository, the
// organization, the PR author/actor and existing requested reviewers, then
// requests only the missing reviewers when Publish is true. Synchronize
// triggers never make reviewer requests.
func (r *ReviewerRequester) Request(ctx context.Context, req ReviewerRequest) (ReviewerOutcome, error) {
	var outcome ReviewerOutcome
	if r == nil || r.client == nil {
		return outcome, invalidError("ReviewerRequester.Request", "requester is not initialized")
	}
	if len(req.Reviewers) == 0 {
		return outcome, nil
	}
	if strings.EqualFold(strings.TrimSpace(req.Trigger), intake.TriggerSynchronize) {
		return outcome, publishError("request reviewers", ErrSynchronizeAutoRequest)
	}
	repository := strings.TrimSpace(req.Repository)
	if repository == "" {
		repository = r.repository
	}
	prNumber := req.PRNumber
	if prNumber <= 0 {
		prNumber = r.prNumber
	}
	if prNumber <= 0 {
		return outcome, invalidError("ReviewerRequester.Request", "--pr is required for reviewer requests")
	}
	prefix, err := intake.RepositoryPath(repository)
	if err != nil {
		return outcome, invalidError("ReviewerRequester.Request", "repository: %v", err)
	}
	if req.HeadSHA != "" && !intake.ValidCommitSHA(req.HeadSHA) {
		return outcome, invalidError("ReviewerRequester.Request", "head SHA must be a 40- or 64-character lowercase commit id")
	}
	owner := strings.SplitN(repository, "/", 2)[0]
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = r.actor
	}

	specs, err := ParseReviewers(req.Reviewers)
	if err != nil {
		return outcome, err
	}
	for _, spec := range specs {
		if spec.Kind == ReviewerTeam && !strings.EqualFold(spec.Org, owner) {
			return outcome, invalidError("ReviewerRequester.Request", "%w: %s is not in %s", ErrInvalidOrganization, spec.Org, owner)
		}
	}

	resp, err := r.client.Get(ctx, fmt.Sprintf("%s/pulls/%d", prefix, prNumber))
	if err != nil {
		return outcome, publishError("fetch PR reviewer state", err)
	}
	var pr struct {
		User *struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
		RequestedReviewers []struct {
			Login string `json:"login"`
		} `json:"requested_reviewers"`
		RequestedTeams []struct {
			Slug string `json:"slug"`
		} `json:"requested_teams"`
	}
	if err := json.Unmarshal(resp.Body, &pr); err != nil {
		return outcome, publishError("decode PR reviewer state", err)
	}
	if req.HeadSHA != "" && pr.Head.SHA != req.HeadSHA {
		return outcome, publishError("verify PR head", fmt.Errorf("%w: expected %s, PR now has %s", ErrHeadMoved, req.HeadSHA, pr.Head.SHA))
	}
	author := ""
	if pr.User != nil {
		author = strings.TrimSpace(pr.User.Login)
	}
	existingReviewers := make(map[string]bool, len(pr.RequestedReviewers))
	for _, existing := range pr.RequestedReviewers {
		login := strings.TrimSpace(existing.Login)
		if login != "" {
			existingReviewers[strings.ToLower(login)] = true
		}
	}
	existingTeams := make(map[string]bool, len(pr.RequestedTeams))
	for _, existing := range pr.RequestedTeams {
		slug := strings.TrimSpace(existing.Slug)
		if slug != "" {
			existingTeams[strings.ToLower(slug)] = true
		}
	}

	plannedUsers := make(map[string]bool)
	plannedTeams := make(map[string]bool)
	rawByUser := make(map[string]string)
	rawByTeam := make(map[string]string)
	for _, spec := range specs {
		switch spec.Kind {
		case ReviewerUser:
			login := spec.Login
			key := strings.ToLower(login)
			if (author != "" && strings.EqualFold(login, author)) ||
				(actor != "" && strings.EqualFold(login, actor)) {
				outcome.Failures = append(outcome.Failures,
					newFailureWithRedactor(r.redactor, spec.Raw, "validate reviewer", fmt.Errorf("%w: %s", ErrSelfReview, spec.Raw)))
				continue
			}
			if existingReviewers[key] {
				if !containsFold(outcome.AlreadyRequestedReviewers, login) {
					outcome.AlreadyRequestedReviewers = append(outcome.AlreadyRequestedReviewers, login)
				}
				continue
			}
			if plannedUsers[key] {
				continue
			}
			plannedUsers[key] = true
			rawByUser[key] = spec.Raw
			outcome.PlannedReviewers = append(outcome.PlannedReviewers, login)
		case ReviewerTeam:
			team := spec.Team
			key := strings.ToLower(team)
			if existingTeams[key] {
				if !containsFold(outcome.AlreadyRequestedTeams, team) {
					outcome.AlreadyRequestedTeams = append(outcome.AlreadyRequestedTeams, team)
				}
				continue
			}
			if plannedTeams[key] {
				continue
			}
			plannedTeams[key] = true
			rawByTeam[key] = spec.Raw
			outcome.PlannedTeams = append(outcome.PlannedTeams, team)
		}
	}

	if req.Publish && (len(outcome.PlannedReviewers) > 0 || len(outcome.PlannedTeams) > 0) {
		payload, err := marshalJSON(struct {
			Reviewers     []string `json:"reviewers,omitempty"`
			TeamReviewers []string `json:"team_reviewers,omitempty"`
		}{
			Reviewers:     outcome.PlannedReviewers,
			TeamReviewers: outcome.PlannedTeams,
		})
		if err != nil {
			return outcome, publishError("encode reviewer request", err)
		}
		path := fmt.Sprintf("%s/pulls/%d/requested_reviewers", prefix, prNumber)
		if _, err := r.client.Do(ctx, intake.Request{
			Method:      http.MethodPost,
			Path:        path,
			Body:        payload,
			MaxAttempts: 1,
		}); err != nil {
			wrapped := fmt.Errorf("%w: %w", ErrRequestReviewers, publishError("request human reviewers", err))
			for _, login := range outcome.PlannedReviewers {
				outcome.Failures = append(outcome.Failures,
					newFailureWithRedactor(r.redactor, rawByUser[strings.ToLower(login)], "request review", wrapped))
			}
			for _, team := range outcome.PlannedTeams {
				outcome.Failures = append(outcome.Failures,
					newFailureWithRedactor(r.redactor, rawByTeam[strings.ToLower(team)], "request team review", wrapped))
			}
		} else {
			outcome.Published = true
			outcome.RequestedReviewers = append(outcome.RequestedReviewers, outcome.PlannedReviewers...)
			outcome.RequestedTeams = append(outcome.RequestedTeams, outcome.PlannedTeams...)
		}
	}

	if len(outcome.Failures) > 0 {
		return outcome, newPartialError(StageHumanReviewers, nil, outcome.Failures...)
	}
	return outcome, nil
}

func containsFold(values []string, target string) bool {
	for _, value := range values {
		if strings.EqualFold(value, target) {
			return true
		}
	}
	return false
}

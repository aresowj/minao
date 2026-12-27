package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// ReviewBotLogin is the identity whose comments and reviews carry trusted
	// incremental review stamps.
	ReviewBotLogin = "github-actions[bot]"
	// MaxPriorReviewBodyBytes caps prior review context inherited from GitHub.
	MaxPriorReviewBodyBytes = 20000
	// ReviewStampPrefix and ReviewStampSuffix delimit the trusted bot marker
	// appended to a successful status comment.
	ReviewStampPrefix = "<!-- ai-review-sha: "
	ReviewStampSuffix = " -->"
)

// ErrUnresolvedHead reports a missing, malformed, or unobtainable PR head.
var ErrUnresolvedHead = errors.New("could not resolve exact PR head")

const commitSHAExpr = `([0-9a-f]{40}|[0-9a-f]{64})`

var commitSHAPattern = regexp.MustCompile("^" + commitSHAExpr + "$")
var reviewStampPattern = regexp.MustCompile(ReviewStampPrefix + commitSHAExpr + ReviewStampSuffix)

// FormatReviewStamp builds the exact marker parsed by LastReviewedSHA.
func FormatReviewStamp(sha string) string {
	return ReviewStampPrefix + sha + ReviewStampSuffix
}

// AppendReviewStamp appends the trusted marker as its own line. Callers that
// truncate status comments must truncate before appending the stamp.
func AppendReviewStamp(body, sha string) string {
	return body + "\n" + FormatReviewStamp(sha) + "\n"
}

// PullRequest is an immutable snapshot of the PR metadata needed for review.
// HeadSHA is always an exact 40- or 64-character lowercase commit ID. A fork or a
// missing head repository leaves TrustedHead false.
type PullRequest struct {
	Repository     string `json:"repository"`
	Number         int    `json:"number"`
	Title          string `json:"title,omitempty"`
	Body           string `json:"body,omitempty"`
	Author         string `json:"author,omitempty"`
	URL            string `json:"url,omitempty"`
	HeadRef        string `json:"head_ref,omitempty"`
	HeadSHA        string `json:"head_sha"`
	HeadRepository string `json:"head_repository,omitempty"`
	BaseRef        string `json:"base_ref,omitempty"`
	BaseSHA        string `json:"base_sha,omitempty"`
	BaseRepository string `json:"base_repository,omitempty"`
	Draft          bool   `json:"draft,omitempty"`
	Fork           bool   `json:"fork"`
}

// TrustedHead reports whether the PR head is an exact commit in the target
// repository rather than a fork or unknown repository.
func (p PullRequest) TrustedHead() bool {
	return !p.Fork &&
		p.Repository != "" &&
		p.HeadRepository != "" &&
		p.HeadRepository == p.Repository &&
		ValidCommitSHA(p.HeadSHA)
}

// Validate checks the immutable identity fields of the snapshot.
func (p PullRequest) Validate() error {
	if strings.TrimSpace(p.Repository) == "" {
		return fmt.Errorf("%w: repository is required", ErrInvalidRequest)
	}
	if p.Number <= 0 {
		return fmt.Errorf("%w: PR number must be positive", ErrInvalidRequest)
	}
	if !ValidCommitSHA(p.HeadSHA) {
		return fmt.Errorf("%w: %s", ErrUnresolvedHead, "PR head SHA is missing or invalid")
	}
	if p.BaseSHA != "" && !ValidCommitSHA(p.BaseSHA) {
		return fmt.Errorf("%w: PR base SHA is invalid", ErrInvalidRequest)
	}
	return nil
}

// FetchPullRequest reads PR metadata from the API and pins it to exact SHAs.
func FetchPullRequest(ctx context.Context, client *Client, repository string, number int) (PullRequest, error) {
	if number <= 0 {
		return PullRequest{}, fmt.Errorf("%w: PR number must be positive", ErrInvalidRequest)
	}
	prefix, err := RepositoryPath(repository)
	if err != nil {
		return PullRequest{}, err
	}
	resp, err := client.Get(ctx, fmt.Sprintf("%s/pulls/%d", prefix, number))
	if err != nil {
		return PullRequest{}, err
	}
	var raw struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		User   *struct {
			Login string `json:"login"`
		} `json:"user"`
		HTMLURL string `json:"html_url"`
		Draft   bool   `json:"draft"`
		Head    struct {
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
		IsCrossRepository bool `json:"isCrossRepository"`
	}
	if err := json.Unmarshal(resp.Body, &raw); err != nil {
		return PullRequest{}, fmt.Errorf("github intake: decode PR #%d metadata: %w", number, err)
	}
	headRepo := ""
	if raw.Head.Repo != nil {
		headRepo = strings.TrimSpace(raw.Head.Repo.FullName)
	}
	baseRepo := ""
	if raw.Base.Repo != nil {
		baseRepo = strings.TrimSpace(raw.Base.Repo.FullName)
	}
	if baseRepo == "" {
		baseRepo = repository
	}
	headSHA := strings.TrimSpace(raw.Head.SHA)
	if !ValidCommitSHA(headSHA) {
		return PullRequest{}, fmt.Errorf("%w: PR #%d API response carried no usable head SHA", ErrUnresolvedHead, number)
	}
	baseSHA := strings.TrimSpace(raw.Base.SHA)
	if baseSHA != "" && !ValidCommitSHA(baseSHA) {
		return PullRequest{}, fmt.Errorf("%w: PR #%d API response carried an invalid base SHA", ErrInvalidRequest, number)
	}
	fork := raw.IsCrossRepository ||
		(headRepo != "" && headRepo != repository) ||
		(headRepo != "" && baseRepo != "" && headRepo != baseRepo)
	pr := PullRequest{
		Repository:     repository,
		Number:         number,
		Title:          raw.Title,
		Body:           raw.Body,
		URL:            raw.HTMLURL,
		HeadRef:        raw.Head.Ref,
		HeadSHA:        headSHA,
		HeadRepository: headRepo,
		BaseRef:        raw.Base.Ref,
		BaseSHA:        baseSHA,
		BaseRepository: baseRepo,
		Draft:          raw.Draft,
		Fork:           fork,
	}
	if raw.User != nil {
		pr.Author = raw.User.Login
	}
	if err := pr.Validate(); err != nil {
		return PullRequest{}, err
	}
	return pr, nil
}

// ResolvedHead is the exact commit checkout target for a review. CheckoutRef
// is the exact SHA only for a trusted same-repository head; forks and unknown
// heads stay untrusted and never fall back to the default branch.
type ResolvedHead struct {
	SHA         string `json:"sha"`
	Repository  string `json:"repository,omitempty"`
	Trusted     bool   `json:"trusted"`
	Fork        bool   `json:"fork"`
	CheckoutRef string `json:"checkout_ref,omitempty"`
	Source      string `json:"source,omitempty"`
}

// ResolveHead resolves the exact PR head from event data or, when absent, from
// the API. It fails closed on API errors and invalid SHAs instead of ever
// substituting the default branch or base commit.
func ResolveHead(ctx context.Context, client *Client, repository string, event Event) (ResolvedHead, error) {
	repository = strings.TrimSpace(repository)
	if repository == "" {
		return ResolvedHead{}, fmt.Errorf("%w: repository is required", ErrUnresolvedHead)
	}
	if _, err := RepositoryPath(repository); err != nil {
		return ResolvedHead{}, fmt.Errorf("%w: %v", ErrUnresolvedHead, err)
	}
	headSHA := strings.TrimSpace(event.HeadSHA)
	headRepo := strings.TrimSpace(event.HeadRepository)
	source := "event"
	if headSHA == "" {
		number := event.Number()
		if number <= 0 {
			return ResolvedHead{}, fmt.Errorf("%w: PR number is missing", ErrUnresolvedHead)
		}
		if client == nil {
			return ResolvedHead{}, fmt.Errorf("%w: API client is required for PR #%d", ErrUnresolvedHead, number)
		}
		pr, err := FetchPullRequest(ctx, client, repository, number)
		if err != nil {
			return ResolvedHead{}, fmt.Errorf("%w: fetch PR #%d: %w", ErrUnresolvedHead, number, err)
		}
		headSHA = pr.HeadSHA
		headRepo = pr.HeadRepository
		source = "api"
	}
	if !ValidCommitSHA(headSHA) {
		return ResolvedHead{}, fmt.Errorf("%w: head SHA is missing or not a 40- or 64-character commit id", ErrUnresolvedHead)
	}
	fork := headRepo != "" && headRepo != repository
	trusted := headRepo != "" && headRepo == repository
	res := ResolvedHead{
		SHA:        headSHA,
		Repository: headRepo,
		Trusted:    trusted,
		Fork:       fork,
		Source:     source,
	}
	if trusted {
		res.CheckoutRef = headSHA
	}
	return res, nil
}

// LastReviewedSHA returns the newest ai-review-sha stamp posted by the trusted
// review bot on the PR's issue comments, or "" when none exists.
func LastReviewedSHA(ctx context.Context, client *Client, repository string, number int) (string, error) {
	if number <= 0 {
		return "", fmt.Errorf("%w: PR number must be positive", ErrInvalidRequest)
	}
	prefix, err := RepositoryPath(repository)
	if err != nil {
		return "", err
	}
	var last string
	err = client.GetPages(ctx, fmt.Sprintf("%s/issues/%d/comments", prefix, number), func(resp Response) error {
		var comments []struct {
			User struct {
				Login string `json:"login"`
			} `json:"user"`
			Body string `json:"body"`
		}
		if err := json.Unmarshal(resp.Body, &comments); err != nil {
			return fmt.Errorf("github intake: decode PR #%d comments: %w", number, err)
		}
		for _, comment := range comments {
			if comment.User.Login != ReviewBotLogin {
				continue
			}
			matches := reviewStampPattern.FindAllStringSubmatch(comment.Body, -1)
			if len(matches) > 0 {
				last = matches[len(matches)-1][1]
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return last, nil
}

// PriorAIReviewBody returns the most recent non-empty review body posted by
// the trusted review bot for commitSHA. Bodies longer than
// MaxPriorReviewBodyBytes are truncated on a UTF-8 rune boundary with an
// explicit notice, and truncated reports that content was removed. Reviews for
// other commits are ignored so the injected findings match the incremental
// range derived from the trusted stamp.
func PriorAIReviewBody(ctx context.Context, client *Client, repository string, number int, commitSHA string) (body string, truncated bool, err error) {
	if number <= 0 {
		return "", false, fmt.Errorf("%w: PR number must be positive", ErrInvalidRequest)
	}
	if !ValidCommitSHA(commitSHA) {
		return "", false, fmt.Errorf("%w: commit SHA must be a full lowercase commit id", ErrInvalidRequest)
	}
	prefix, err := RepositoryPath(repository)
	if err != nil {
		return "", false, err
	}
	var last string
	err = client.GetPages(ctx, fmt.Sprintf("%s/pulls/%d/reviews", prefix, number), func(resp Response) error {
		var reviews []struct {
			User struct {
				Login string `json:"login"`
			} `json:"user"`
			CommitID string `json:"commit_id"`
			Body     string `json:"body"`
		}
		if err := json.Unmarshal(resp.Body, &reviews); err != nil {
			return fmt.Errorf("github intake: decode PR #%d reviews: %w", number, err)
		}
		for _, review := range reviews {
			if review.User.Login == ReviewBotLogin && review.CommitID == commitSHA && review.Body != "" {
				last = review.Body
			}
		}
		return nil
	})
	if err != nil {
		return "", false, err
	}
	if len(last) <= MaxPriorReviewBodyBytes {
		return last, false, nil
	}
	notice := fmt.Sprintf("\n\n[Previous review truncated at the %d-byte context limit; later findings may be missing.]", MaxPriorReviewBodyBytes)
	cut := MaxPriorReviewBodyBytes - len(notice)
	for cut > 0 && !utf8.RuneStart(last[cut]) {
		cut--
	}
	return last[:cut] + notice, true, nil
}

// ValidCommitSHA reports whether value is a full lowercase SHA-1 or SHA-256 Git object ID.
func ValidCommitSHA(value string) bool {
	return commitSHAPattern.MatchString(value)
}

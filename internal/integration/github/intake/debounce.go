package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultDebounceWindow is the same-head debounce window from the workflow.
	DefaultDebounceWindow = 15 * time.Minute
	// DefaultWorkflowPath is the reference on-demand PR review workflow.
	DefaultWorkflowPath = ".github/workflows/on-demand-pr-review.yml"
	// ReviewJobName is the review job identity; tests pin it against W.
	ReviewJobName = "Run On-Demand AI PR Review"
	// ReviewStepPattern matches the three review steps that actually execute a
	// review. Debounced, scope-skipped, and failed runs must not extend the
	// debounce window.
	ReviewStepPattern = `^(Run Claude PR review via |Run isolated PR review|Fail over to the next provider)`
	// ReviewClaudeStepName, ReviewIsolatedStepName, and ReviewFailoverStepName
	// are the workflow step identities matched by ReviewStepPattern.
	ReviewClaudeStepName   = "Run Claude PR review via Claude Code"
	ReviewIsolatedStepName = "Run isolated PR review (includes preflight connectivity check)"
	ReviewFailoverStepName = "Fail over to the next provider after a Claude quota, rate-limit, or auth error"
	// ReviewRunNamePrefix is the workflow run-name prefix that identifies runs
	// for a PR even when the API omits pull_requests.
	ReviewRunNamePrefix = "On-Demand PR Review · PR #"
)

var reviewStepRegexp = regexp.MustCompile(ReviewStepPattern)

var errActiveReviewFound = errors.New("active review run found")

// ActiveRunQuery identifies the PR, current run, and head commit being
// debounced. Window defaults to DefaultDebounceWindow; Now is injectable for
// deterministic tests.
type ActiveRunQuery struct {
	Repository   string        `json:"repository"`
	PRNumber     int           `json:"pr_number"`
	SelfRunID    string        `json:"self_run_id,omitempty"`
	WorkflowPath string        `json:"workflow_path,omitempty"`
	Window       time.Duration `json:"window,omitempty"`
	HeadSHA      string        `json:"head_sha,omitempty"`
	Now          time.Time     `json:"now,omitempty"`
}

// DebounceDecision is the result of the synchronize debounce check. Skip is
// true only for a same-head review run that is in flight or actually executed a
// review inside the window.
type DebounceDecision struct {
	Skip         bool   `json:"skip"`
	Reason       string `json:"reason"`
	ActiveRunID  int64  `json:"active_run_id,omitempty"`
	LookupFailed bool   `json:"lookup_failed,omitempty"`
}

type workflowRunPR struct {
	Number int `json:"number"`
}

type workflowRun struct {
	ID           int64           `json:"id"`
	Status       string          `json:"status"`
	RunStartedAt string          `json:"run_started_at"`
	HeadSHA      string          `json:"head_sha"`
	Path         string          `json:"path"`
	DisplayTitle string          `json:"display_title"`
	PullRequests []workflowRunPR `json:"pull_requests"`
}

type workflowJob struct {
	Name       string         `json:"name"`
	Status     string         `json:"status"`
	Conclusion string         `json:"conclusion"`
	StartedAt  string         `json:"started_at"`
	Steps      []workflowStep `json:"steps"`
}

type workflowStep struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

func effectiveWindow(window time.Duration) time.Duration {
	if window <= 0 {
		return DefaultDebounceWindow
	}
	return window
}

func effectiveWorkflowPath(workflowPath string) string {
	if strings.TrimSpace(workflowPath) == "" {
		return DefaultWorkflowPath
	}
	return workflowPath
}

func formatWindow(window time.Duration) string {
	if window%time.Minute == 0 {
		return fmt.Sprintf("%d minutes", int(window/time.Minute))
	}
	return window.String()
}

func parseAPITime(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, false
	}
	return parsed.UTC(), true
}

func runMatchesPR(run workflowRun, prNumber int) bool {
	for _, pr := range run.PullRequests {
		if pr.Number == prNumber {
			return true
		}
	}
	return strings.HasSuffix(run.DisplayTitle, fmt.Sprintf("PR #%d", prNumber))
}

func successfulReviewSteps(steps []workflowStep) int {
	count := 0
	for _, step := range steps {
		if step.Conclusion == "success" && reviewStepRegexp.MatchString(step.Name) {
			count++
		}
	}
	return count
}

// FindActiveReviewRun returns the id of a matching same-head run whose review
// job is in flight or completed successfully with a successful review step
// started after the cutoff. found is false with nil error when no qualifying
// run exists; an API or decoding error is returned as unknown state.
func FindActiveReviewRun(ctx context.Context, client *Client, query ActiveRunQuery) (id int64, found bool, err error) {
	if query.PRNumber <= 0 {
		return 0, false, fmt.Errorf("%w: PR number must be positive", ErrInvalidRequest)
	}
	prefix, err := RepositoryPath(query.Repository)
	if err != nil {
		return 0, false, err
	}
	if client == nil {
		return 0, false, fmt.Errorf("%w: API client is required", ErrInvalidRequest)
	}
	window := effectiveWindow(query.Window)
	now := query.Now
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.UTC().Add(-window)
	workflowPath := effectiveWorkflowPath(query.WorkflowPath)
	workflowFile := url.PathEscape(path.Base(workflowPath))
	runsPath := fmt.Sprintf("%s/actions/workflows/%s/runs", prefix, workflowFile)

	var matchingRunIDs []int64
	err = client.GetPages(ctx, runsPath, func(resp Response) error {
		var page struct {
			WorkflowRuns []workflowRun `json:"workflow_runs"`
		}
		if err := json.Unmarshal(resp.Body, &page); err != nil {
			return fmt.Errorf("github intake: decode workflow runs: %w", err)
		}
		for _, run := range page.WorkflowRuns {
			if run.ID == 0 {
				continue
			}
			if query.SelfRunID != "" && strconv.FormatInt(run.ID, 10) == query.SelfRunID {
				continue
			}
			if run.Path != workflowPath {
				continue
			}
			if !runMatchesPR(run, query.PRNumber) {
				continue
			}
			if query.HeadSHA != "" && run.HeadSHA != "" && run.HeadSHA != query.HeadSHA {
				continue
			}
			if run.Status == "completed" {
				if strings.TrimSpace(run.RunStartedAt) == "" {
					continue
				}
				if started, ok := parseAPITime(run.RunStartedAt); ok && started.Before(cutoff) {
					continue
				}
			}
			matchingRunIDs = append(matchingRunIDs, run.ID)
		}
		return nil
	})
	if err != nil {
		return 0, false, err
	}

	seenRuns := make(map[int64]bool)
	for _, runID := range matchingRunIDs {
		if seenRuns[runID] {
			continue // duplicate deliveries or API repeats are idempotent
		}
		seenRuns[runID] = true
		jobsPath := fmt.Sprintf("%s/actions/runs/%d/jobs", prefix, runID)
		err := client.GetPages(ctx, jobsPath, func(resp Response) error {
			var page struct {
				Jobs []workflowJob `json:"jobs"`
			}
			if err := json.Unmarshal(resp.Body, &page); err != nil {
				return fmt.Errorf("github intake: decode jobs for run %d: %w", runID, err)
			}
			for _, job := range page.Jobs {
				if job.Name != ReviewJobName {
					continue
				}
				if job.Status != "completed" {
					return errActiveReviewFound
				}
				if job.Conclusion != "success" || successfulReviewSteps(job.Steps) == 0 {
					continue
				}
				started, ok := parseAPITime(job.StartedAt)
				if ok && started.After(cutoff) {
					return errActiveReviewFound
				}
			}
			return nil
		})
		if errors.Is(err, errActiveReviewFound) {
			return runID, true, nil
		}
		if err != nil {
			return 0, false, err
		}
	}
	return 0, false, nil
}

// Debounce evaluates the synchronize debounce rule. Lookup failures never skip
// a review: they return Skip false with LookupFailed set so the review runs.
func Debounce(ctx context.Context, client *Client, query ActiveRunQuery) DebounceDecision {
	window := effectiveWindow(query.Window)
	query.Window = window
	if query.Now.IsZero() {
		query.Now = time.Now().UTC()
	}
	windowLabel := formatWindow(window)
	runID, found, err := FindActiveReviewRun(ctx, client, query)
	if err != nil {
		return DebounceDecision{
			Skip:         false,
			Reason:       "could not check for running reviews; reviewing",
			LookupFailed: true,
		}
	}
	if found {
		return DebounceDecision{
			Skip:        true,
			Reason:      fmt.Sprintf("review run %d is in flight or started within %s for this commit", runID, windowLabel),
			ActiveRunID: runID,
		}
	}
	return DebounceDecision{
		Skip:   false,
		Reason: fmt.Sprintf("no review of this commit is running or started in the last %s", windowLabel),
	}
}

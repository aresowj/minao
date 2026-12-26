package intake

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var debounceNow = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func isoMinutesAgo(minutes int) string {
	return debounceNow.Add(-time.Duration(minutes) * time.Minute).Format(time.RFC3339)
}

func reviewJobWithSteps(status, conclusion, started string, steps ...workflowStep) workflowJob {
	allSteps := []workflowStep{
		{Name: "Scope the review (incremental or full; skip when nothing reviewable changed)", Conclusion: "success"},
	}
	allSteps = append(allSteps, steps...)
	return workflowJob{
		Name:       ReviewJobName,
		Status:     status,
		Conclusion: conclusion,
		StartedAt:  started,
		Steps:      allSteps,
	}
}

func reviewJob(status, conclusion string, started string, stepConclusions ...string) workflowJob {
	steps := make([]workflowStep, 0, len(stepConclusions))
	for _, conclusion := range stepConclusions {
		steps = append(steps, workflowStep{Name: ReviewIsolatedStepName, Conclusion: conclusion})
	}
	return reviewJobWithSteps(status, conclusion, started, steps...)
}

func runFixture(id int64, status, started, headSHA, workflowPath string, pr int) workflowRun {
	title := fmt.Sprintf("%s%d", ReviewRunNamePrefix, pr)
	run := workflowRun{
		ID:           id,
		Status:       status,
		RunStartedAt: started,
		HeadSHA:      headSHA,
		Path:         workflowPath,
		DisplayTitle: title,
	}
	if pr > 0 {
		run.PullRequests = []workflowRunPR{{Number: pr}}
	}
	return run
}

type debounceFixture struct {
	runs     []workflowRun
	jobs     map[int64][]workflowJob
	failRuns bool
	failJobs map[int64]bool
}

func runDebounceFixture(t *testing.T, fixture debounceFixture, mutate func(*ActiveRunQuery)) (DebounceDecision, *int32) {
	t.Helper()
	var jobsCalls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runsPath := "/repos/example/freshayes/actions/workflows/on-demand-pr-review.yml/runs"
		jobsPrefix := "/repos/example/freshayes/actions/runs/"
		switch {
		case r.URL.Path == runsPath:
			if fixture.failRuns {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": fixture.runs})
		case strings.HasPrefix(r.URL.Path, jobsPrefix) && strings.HasSuffix(r.URL.Path, "/jobs"):
			atomic.AddInt32(&jobsCalls, 1)
			var id int64
			_, _ = fmt.Sscanf(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, jobsPrefix), "/jobs"), "%d", &id)
			if fixture.failJobs[id] {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jobs": fixture.jobs[id]})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := newTestClient(t, server, 1)
	query := ActiveRunQuery{
		Repository: "example/freshayes",
		PRNumber:   42,
		SelfRunID:  "777",
		HeadSHA:    testSHA,
		Now:        debounceNow,
	}
	if mutate != nil {
		mutate(&query)
	}
	return Debounce(context.Background(), client, query), &jobsCalls
}

func TestWorkflowIdentityConstantsMatchWorkflow(t *testing.T) {
	if DefaultWorkflowPath != ".github/workflows/on-demand-pr-review.yml" {
		t.Fatalf("DefaultWorkflowPath = %q", DefaultWorkflowPath)
	}
	if ReviewJobName != "Run On-Demand AI PR Review" {
		t.Fatalf("ReviewJobName = %q", ReviewJobName)
	}
	if DefaultDebounceWindow != 15*time.Minute {
		t.Fatalf("DefaultDebounceWindow = %s", DefaultDebounceWindow)
	}
	if ReviewRunNamePrefix != "On-Demand PR Review · PR #" {
		t.Fatalf("ReviewRunNamePrefix = %q", ReviewRunNamePrefix)
	}
	for _, step := range []string{ReviewClaudeStepName, ReviewIsolatedStepName, ReviewFailoverStepName} {
		if !reviewStepRegexp.MatchString(step) {
			t.Fatalf("workflow review step %q must match ReviewStepPattern", step)
		}
	}
	for _, name := range []string{
		"Scope the review (incremental or full; skip when nothing reviewable changed)",
		"Post initial PR review status comment",
		"Restore git hooks config",
	} {
		if reviewStepRegexp.MatchString(name) {
			t.Fatalf("non-review step %q must not match ReviewStepPattern", name)
		}
	}
	matched := 0
	for _, name := range []string{ReviewClaudeStepName, ReviewIsolatedStepName, ReviewFailoverStepName, "Scope the review"} {
		if reviewStepRegexp.MatchString(name) {
			matched++
		}
	}
	if matched != 3 {
		t.Fatalf("ReviewStepPattern matched %d workflow steps, want 3", matched)
	}
}

func TestDebounceSameHeadReviewRules(t *testing.T) {
	pr := 42
	inFlight := runFixture(100, "in_progress", isoMinutesAgo(60), testSHA, DefaultWorkflowPath, pr)
	recent := runFixture(101, "completed", isoMinutesAgo(5), testSHA, DefaultWorkflowPath, pr)

	cases := []struct {
		name        string
		fixture     debounceFixture
		mutate      func(*ActiveRunQuery)
		wantSkip    bool
		wantRunID   int64
		wantFailed  bool
		wantReason  string
		maxJobCalls int32
	}{
		{
			name: "in-flight same-head review skips even when started long ago",
			fixture: debounceFixture{
				runs: []workflowRun{inFlight},
				jobs: map[int64][]workflowJob{100: {reviewJob("in_progress", "", isoMinutesAgo(60))}},
			},
			wantSkip: true, wantRunID: 100,
		},
		{
			name: "successful same-head review inside window skips",
			fixture: debounceFixture{
				runs: []workflowRun{recent},
				jobs: map[int64][]workflowJob{101: {reviewJob("completed", "success", isoMinutesAgo(5), "success")}},
			},
			wantSkip: true, wantRunID: 101,
			wantReason: "review run 101 is in flight or started within 15 minutes for this commit",
		},
		{
			name: "failover completed review counts",
			fixture: debounceFixture{
				runs: []workflowRun{runFixture(108, "completed", isoMinutesAgo(5), testSHA, DefaultWorkflowPath, pr)},
				jobs: map[int64][]workflowJob{108: {reviewJobWithSteps("completed", "success", isoMinutesAgo(5),
					workflowStep{Name: ReviewClaudeStepName, Conclusion: "failure"},
					workflowStep{Name: ReviewFailoverStepName, Conclusion: "success"},
				)}},
			},
			wantSkip: true, wantRunID: 108,
		},
		{
			name: "debounced run does not keep window open",
			fixture: debounceFixture{
				runs: []workflowRun{runFixture(102, "completed", isoMinutesAgo(5), testSHA, DefaultWorkflowPath, pr)},
				jobs: map[int64][]workflowJob{102: {{
					Name: ReviewJobName, Status: "completed", Conclusion: "skipped",
					Steps: []workflowStep{{Name: ReviewIsolatedStepName, Conclusion: "skipped"}},
				}}},
			},
			wantSkip: false,
		},
		{
			name: "scope skipped green run reviewed nothing",
			fixture: debounceFixture{
				runs: []workflowRun{runFixture(106, "completed", isoMinutesAgo(5), testSHA, DefaultWorkflowPath, pr)},
				jobs: map[int64][]workflowJob{106: {reviewJob("completed", "success", isoMinutesAgo(5), "skipped")}},
			},
			wantSkip: false,
		},
		{
			name: "failed run reviewed nothing",
			fixture: debounceFixture{
				runs: []workflowRun{runFixture(107, "completed", isoMinutesAgo(5), testSHA, DefaultWorkflowPath, pr)},
				jobs: map[int64][]workflowJob{107: {reviewJob("completed", "failure", isoMinutesAgo(5), "failure")}},
			},
			wantSkip: false,
		},
		{
			name: "review outside window does not skip",
			fixture: debounceFixture{
				runs: []workflowRun{runFixture(103, "completed", isoMinutesAgo(40), testSHA, DefaultWorkflowPath, pr)},
				jobs: map[int64][]workflowJob{103: {reviewJob("completed", "success", isoMinutesAgo(40), "success")}},
			},
			wantSkip:    false,
			wantReason:  "no review of this commit is running or started in the last 15 minutes",
			maxJobCalls: -1,
		},
		{
			name: "exact cutoff is outside the window",
			fixture: debounceFixture{
				runs: []workflowRun{runFixture(111, "completed", isoMinutesAgo(15), testSHA, DefaultWorkflowPath, pr)},
				jobs: map[int64][]workflowJob{111: {reviewJob("completed", "success", isoMinutesAgo(15), "success")}},
			},
			wantSkip: false,
		},
		{
			name: "different commit never suppresses current head",
			fixture: debounceFixture{
				runs: []workflowRun{runFixture(109, "completed", isoMinutesAgo(5), "2222222222222222222222222222222222222222", DefaultWorkflowPath, pr)},
				jobs: map[int64][]workflowJob{109: {reviewJob("completed", "success", isoMinutesAgo(5), "success")}},
			},
			wantSkip:    false,
			maxJobCalls: -1,
		},
		{
			name: "new commit proceeds while older head is in flight",
			fixture: debounceFixture{
				runs: []workflowRun{runFixture(110, "in_progress", isoMinutesAgo(1), "2222222222222222222222222222222222222222", DefaultWorkflowPath, pr)},
				jobs: map[int64][]workflowJob{110: {reviewJob("in_progress", "", isoMinutesAgo(1))}},
			},
			wantSkip:    false,
			maxJobCalls: -1,
		},
		{
			name: "missing run head sha falls back to old window behavior",
			fixture: debounceFixture{
				runs: []workflowRun{runFixture(113, "completed", isoMinutesAgo(5), "", DefaultWorkflowPath, pr)},
				jobs: map[int64][]workflowJob{113: {reviewJob("completed", "success", isoMinutesAgo(5), "success")}},
			},
			wantSkip: true, wantRunID: 113,
		},
		{
			name: "other PR does not count",
			fixture: debounceFixture{
				runs: []workflowRun{runFixture(104, "completed", isoMinutesAgo(5), testSHA, DefaultWorkflowPath, 7)},
				jobs: map[int64][]workflowJob{104: {reviewJob("completed", "success", isoMinutesAgo(5), "success")}},
			},
			wantSkip:    false,
			maxJobCalls: -1,
		},
		{
			name: "display title PR suffix matches even without pull_requests",
			fixture: debounceFixture{
				runs: []workflowRun{func() workflowRun {
					r := runFixture(114, "completed", isoMinutesAgo(5), testSHA, DefaultWorkflowPath, 0)
					r.DisplayTitle = "On-Demand PR Review · PR #42"
					return r
				}()},
				jobs: map[int64][]workflowJob{114: {reviewJob("completed", "success", isoMinutesAgo(5), "success")}},
			},
			wantSkip: true, wantRunID: 114,
		},
		{
			name: "other workflow path does not count",
			fixture: debounceFixture{
				runs: []workflowRun{runFixture(105, "completed", isoMinutesAgo(5), testSHA, ".github/workflows/ci.yml", pr)},
				jobs: map[int64][]workflowJob{105: {reviewJob("completed", "success", isoMinutesAgo(5), "success")}},
			},
			wantSkip:    false,
			maxJobCalls: -1,
		},
		{
			name: "current run id is excluded",
			fixture: debounceFixture{
				runs: []workflowRun{runFixture(777, "completed", isoMinutesAgo(5), testSHA, DefaultWorkflowPath, pr)},
				jobs: map[int64][]workflowJob{777: {reviewJob("completed", "success", isoMinutesAgo(5), "success")}},
			},
			mutate:      func(q *ActiveRunQuery) { q.SelfRunID = "777" },
			wantSkip:    false,
			maxJobCalls: -1,
		},
		{
			name: "duplicate run entries are idempotent",
			fixture: debounceFixture{
				runs: []workflowRun{
					runFixture(101, "completed", isoMinutesAgo(5), testSHA, DefaultWorkflowPath, pr),
					runFixture(101, "completed", isoMinutesAgo(5), testSHA, DefaultWorkflowPath, pr),
				},
				jobs: map[int64][]workflowJob{101: {reviewJob("completed", "success", isoMinutesAgo(5), "success")}},
			},
			wantSkip: true, wantRunID: 101,
			maxJobCalls: 1,
		},
		{
			name:     "unknown run lookup reviews",
			fixture:  debounceFixture{failRuns: true},
			wantSkip: false, wantFailed: true,
			wantReason: "could not check for running reviews; reviewing",
		},
		{
			name: "unknown job lookup reviews",
			fixture: debounceFixture{
				runs:     []workflowRun{recent},
				failJobs: map[int64]bool{101: true},
			},
			wantSkip: false, wantFailed: true,
			wantReason: "could not check for running reviews; reviewing",
		},
		{
			name: "unrelated job does not count",
			fixture: debounceFixture{
				runs: []workflowRun{recent},
				jobs: map[int64][]workflowJob{101: {{Name: "other job", Status: "completed", Conclusion: "success", StartedAt: isoMinutesAgo(5)}}},
			},
			wantSkip: false,
		},
		{
			name: "completed review with missing job start time does not skip",
			fixture: debounceFixture{
				runs: []workflowRun{recent},
				jobs: map[int64][]workflowJob{101: {reviewJob("completed", "success", "", "success")}},
			},
			wantSkip: false,
		},
		{
			name: "custom one-minute window excludes older recent review",
			fixture: debounceFixture{
				runs: []workflowRun{recent},
				jobs: map[int64][]workflowJob{101: {reviewJob("completed", "success", isoMinutesAgo(5), "success")}},
			},
			mutate:      func(q *ActiveRunQuery) { q.Window = time.Minute },
			wantSkip:    false,
			wantReason:  "no review of this commit is running or started in the last 1 minutes",
			maxJobCalls: -1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decision, jobsCalls := runDebounceFixture(t, tc.fixture, tc.mutate)
			if decision.Skip != tc.wantSkip {
				t.Fatalf("Skip = %v, want %v (decision %+v)", decision.Skip, tc.wantSkip, decision)
			}
			if tc.wantRunID != 0 && decision.ActiveRunID != tc.wantRunID {
				t.Fatalf("ActiveRunID = %d, want %d", decision.ActiveRunID, tc.wantRunID)
			}
			if decision.LookupFailed != tc.wantFailed {
				t.Fatalf("LookupFailed = %v, want %v", decision.LookupFailed, tc.wantFailed)
			}
			if tc.wantReason != "" && decision.Reason != tc.wantReason {
				t.Fatalf("Reason = %q, want %q", decision.Reason, tc.wantReason)
			}
			jobsCalled := atomic.LoadInt32(jobsCalls)
			if tc.maxJobCalls < 0 && jobsCalled != 0 {
				t.Fatalf("jobs API called %d times, want 0", jobsCalled)
			}
			if tc.maxJobCalls > 0 && jobsCalled > tc.maxJobCalls {
				t.Fatalf("jobs API called %d times, want <= %d", jobsCalled, tc.maxJobCalls)
			}
		})
	}
}

func TestDebounceReorderedDeliveriesHaveSameDecision(t *testing.T) {
	pr := 42
	active := runFixture(101, "completed", isoMinutesAgo(5), testSHA, DefaultWorkflowPath, pr)
	older := runFixture(102, "completed", isoMinutesAgo(5), "2222222222222222222222222222222222222222", DefaultWorkflowPath, pr)
	jobs := map[int64][]workflowJob{
		101: {reviewJob("completed", "success", isoMinutesAgo(5), "success")},
		102: {reviewJob("completed", "success", isoMinutesAgo(5), "success")},
	}
	first, _ := runDebounceFixture(t, debounceFixture{runs: []workflowRun{active, older}, jobs: jobs}, nil)
	reordered, _ := runDebounceFixture(t, debounceFixture{runs: []workflowRun{older, active}, jobs: jobs}, nil)
	duplicated, _ := runDebounceFixture(t, debounceFixture{runs: []workflowRun{older, active, active, older}, jobs: jobs}, nil)
	for name, decision := range map[string]DebounceDecision{"reordered": reordered, "duplicated": duplicated} {
		if decision.Skip != first.Skip || decision.ActiveRunID != first.ActiveRunID {
			t.Fatalf("%s decision = %+v, want %+v", name, decision, first)
		}
	}
}

func TestFindActiveReviewRunPaginatesAndSortsNone(t *testing.T) {
	var server *httptest.Server
	var runPages []int
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/repos/example/freshayes/actions/workflows/on-demand-pr-review.yml/runs":
			page := r.URL.Query().Get("page")
			runPages = append(runPages, len(runPages)+1)
			if r.URL.Query().Get("per_page") != "100" {
				t.Errorf("runs per_page = %q", r.URL.Query().Get("per_page"))
			}
			switch page {
			case "", "1":
				w.Header().Set("Link", `<`+server.URL+`/repos/example/freshayes/actions/workflows/on-demand-pr-review.yml/runs?per_page=100&page=2>; rel="next"`)
				_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": []workflowRun{
					runFixture(200, "completed", isoMinutesAgo(5), "2222222222222222222222222222222222222222", DefaultWorkflowPath, 42),
				}})
			case "2":
				_ = json.NewEncoder(w).Encode(map[string]any{"workflow_runs": []workflowRun{
					runFixture(201, "completed", isoMinutesAgo(5), testSHA, DefaultWorkflowPath, 42),
				}})
			}
		case r.URL.Path == "/repos/example/freshayes/actions/runs/201/jobs":
			if r.URL.Query().Get("per_page") != "100" {
				t.Errorf("jobs per_page = %q", r.URL.Query().Get("per_page"))
			}
			switch r.URL.Query().Get("page") {
			case "", "1":
				w.Header().Set("Link", `<`+server.URL+`/repos/example/freshayes/actions/runs/201/jobs?per_page=100&page=2>; rel="next"`)
				_ = json.NewEncoder(w).Encode(map[string]any{"jobs": []workflowJob{{Name: "unrelated", Status: "completed", Conclusion: "success"}}})
			case "2":
				_ = json.NewEncoder(w).Encode(map[string]any{"jobs": []workflowJob{
					reviewJob("completed", "success", isoMinutesAgo(2), "success"),
				}})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := newTestClient(t, server, 1)
	id, found, err := FindActiveReviewRun(context.Background(), client, ActiveRunQuery{
		Repository: "example/freshayes",
		PRNumber:   42,
		SelfRunID:  "777",
		HeadSHA:    testSHA,
		Now:        debounceNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !found || id != 201 {
		t.Fatalf("FindActiveReviewRun() = (%d, %v), want (201, true)", id, found)
	}
	if len(runPages) != 2 {
		t.Fatalf("runs pagination pages fetched = %d, want 2", len(runPages))
	}
}

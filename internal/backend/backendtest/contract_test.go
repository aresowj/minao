package backendtest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

type fakeBackend struct {
	scenario Scenario
	secret   string
	id       string
	caps     review.Capabilities
}

func (f *fakeBackend) ID() string {
	if f == nil {
		return ""
	}
	return f.id
}

func (f *fakeBackend) Capabilities() review.Capabilities {
	if f == nil {
		return review.Capabilities{}
	}
	return f.caps
}

func (f *fakeBackend) Doctor(ctx context.Context, model review.Model) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return fakeContextError("fake.Doctor", err)
	}
	return model.Validate()
}

func (f *fakeBackend) Execute(ctx context.Context, request review.ExecutionRequest, observer review.Observer) (review.ExecutionResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := request.Validate(); err != nil {
		return review.ExecutionResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return review.ExecutionResult{}, fakeContextError("fake.Execute", err)
	}
	if len(request.Context.Attachments) > 0 {
		return review.ExecutionResult{}, review.WrapError(review.ClassUnsupported, "fake.Execute", errors.New("unsupported attachment media"))
	}
	total := len(request.Instructions)
	for _, block := range request.Context.Text {
		total += len(block.Label) + len(block.Text)
	}
	if int64(total) > f.caps.MaxInputBytes {
		return review.ExecutionResult{}, review.WrapError(review.ClassInvalidRequest, "fake.Execute", errors.New("input exceeds limit"))
	}
	if f.scenario == ScenarioBlocking {
		<-ctx.Done()
		return review.ExecutionResult{}, fakeContextError("fake.Execute", ctx.Err())
	}
	review.NotifyObserver(observer, review.Progress{Stage: "fake.start", Message: "starting", Backend: f.id, Model: request.Model.ID})
	switch f.scenario {
	case ScenarioSuccess:
		review.NotifyObserver(observer, review.Progress{Stage: "fake.complete", Message: "complete", Backend: f.id, Model: request.Model.ID})
		return review.ExecutionResult{
			Status:   review.StatusCompleted,
			Verdict:  review.VerdictComment,
			Markdown: "## Summary\nFake review.\nReview verdict: COMMENT",
		}, nil
	case ScenarioMalformed:
		review.NotifyObserver(observer, review.Progress{Stage: "fake.failed", Message: "malformed response", Backend: f.id})
		return review.ExecutionResult{Status: review.StatusFailed, Reason: "malformed response"}, nil
	case ScenarioEmpty:
		review.NotifyObserver(observer, review.Progress{Stage: "fake.failed", Message: "empty response", Backend: f.id})
		return review.ExecutionResult{Status: review.StatusFailed, Reason: "empty response"},
			review.WrapError(review.ClassIncomplete, "fake.Execute", errors.New("empty response"))
	case ScenarioSecretFailure:
		review.NotifyObserver(observer, review.Progress{Stage: "fake.failed", Message: "upstream rejected credential", Backend: f.id})
		return review.ExecutionResult{Status: review.StatusFailed, Reason: "upstream rejected credential"},
			review.WrapError(review.ClassUnavailable, "fake.Execute", errors.New("upstream rejected credential"))
	default:
		return review.ExecutionResult{}, review.WrapError(review.ClassInternal, "fake.Execute", errors.New("unknown scenario"))
	}
}

func fakeContextError(op string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return review.WrapError(review.ClassTimeout, op, err)
	}
	return review.WrapError(review.ClassCanceled, op, err)
}

func fakeFixtureFactory(t *testing.T, cfg Config) Fixture {
	t.Helper()
	return Fixture{
		Backend: &fakeBackend{
			scenario: cfg.Scenario,
			secret:   cfg.Secret,
			id:       "fake",
			caps: review.Capabilities{
				ReadOnly:            true,
				NetworkAccess:       true,
				MaxInputBytes:       4096,
				MaxTimeoutSeconds:   30,
				SupportedMediaTypes: []string{"image/png", "image/jpeg", "image/webp"},
			},
		},
		Request: review.ExecutionRequest{
			RequestID:    "req-conformance",
			Model:        review.Model{Provider: "fake", ID: "fake-model"},
			Instructions: "Review the supplied material carefully.",
			Context: review.ReviewContext{
				Text: []review.LabeledText{{Label: "main.go", Text: "package main\n" + MaterialMarker}},
			},
		},
	}
}

func TestRunAcceptsConformingFixture(t *testing.T) {
	Run(t, fakeFixtureFactory)
}

func TestValidateMetadata(t *testing.T) {
	valid := review.Capabilities{
		ReadOnly:          true,
		NetworkAccess:     true,
		MaxInputBytes:     1024,
		MaxTimeoutSeconds: 30,
	}
	if problems := validateMetadata("fake", valid); len(problems) != 0 {
		t.Fatalf("valid metadata rejected: %v", problems)
	}
	cases := []struct {
		name string
		id   string
		caps review.Capabilities
		want string
	}{
		{"empty id", "", valid, "invalid adapter ID"},
		{"padded id", " fake", valid, "invalid adapter ID"},
		{"space id", "fake id", valid, "invalid adapter ID"},
		{"negative limit", "fake", review.Capabilities{ReadOnly: true, MaxInputBytes: -1, MaxTimeoutSeconds: 30}, "invalid capabilities"},
		{"writable default", "fake", review.Capabilities{MaxInputBytes: 1024, MaxTimeoutSeconds: 30}, "read-only"},
		{"unbounded input", "fake", review.Capabilities{ReadOnly: true, MaxTimeoutSeconds: 30}, "MaxInputBytes"},
		{"unbounded timeout", "fake", review.Capabilities{ReadOnly: true, MaxInputBytes: 1024}, "MaxTimeoutSeconds"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			problems := validateMetadata(tc.id, tc.caps)
			if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), tc.want) {
				t.Fatalf("problems = %v, want substring %q", problems, tc.want)
			}
		})
	}
}

func TestValidateSuccess(t *testing.T) {
	valid := review.ExecutionResult{
		Status:   review.StatusCompleted,
		Verdict:  review.VerdictComment,
		Markdown: "## Summary\nLooks good.\nReview verdict: COMMENT",
	}
	if problems := validateSuccess(valid, nil); len(problems) != 0 {
		t.Fatalf("valid result rejected: %v", problems)
	}
	cases := []struct {
		name   string
		result review.ExecutionResult
		err    error
		want   string
	}{
		{"error", valid, errors.New("boom"), "returned error"},
		{"failed status", review.ExecutionResult{Status: review.StatusFailed, Reason: "failed"}, nil, "want completed"},
		{"missing verdict", review.ExecutionResult{Status: review.StatusCompleted, Markdown: "text"}, nil, "valid verdict"},
		{"empty content", review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment}, nil, "no review content"},
		{"pass with limitations", review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictPass, Markdown: "text", Limitations: []string{"partial"}}, nil, "pass verdict"},
		{"invalid finding", review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "text", Findings: []review.Finding{{}}}, nil, "findings[0]"},
		{"empty limitation", review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "text", Limitations: []string{" "}}, nil, "limitations[0]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			problems := validateSuccess(tc.result, tc.err)
			if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), tc.want) {
				t.Fatalf("problems = %v, want substring %q", problems, tc.want)
			}
		})
	}
}

func TestValidateFailureOutcome(t *testing.T) {
	failed := review.ExecutionResult{Status: review.StatusFailed, Reason: "upstream failed"}
	completed := review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "text"}
	if problems := validateFailureOutcome("test", failed, nil, false); len(problems) != 0 {
		t.Fatalf("failed result rejected: %v", problems)
	}
	incompleteErr := review.WrapError(review.ClassIncomplete, "op", errors.New("empty"))
	if problems := validateFailureOutcome("test", review.ExecutionResult{}, incompleteErr, true); len(problems) != 0 {
		t.Fatalf("incomplete error rejected: %v", problems)
	}
	cases := []struct {
		name    string
		result  review.ExecutionResult
		err     error
		require bool
		want    string
	}{
		{"completed no error", completed, nil, false, "completed result reported"},
		{"completed with error", completed, incompleteErr, false, "completed result returned with error"},
		{"zero no error", review.ExecutionResult{}, nil, false, "invalid status"},
		{"failed no reason", review.ExecutionResult{Status: review.StatusFailed}, nil, false, "without error must include a reason"},
		{"internal error", review.ExecutionResult{}, review.WrapError(review.ClassInternal, "op", errors.New("bad")), false, "classified failure"},
		{"canceled error", review.ExecutionResult{}, review.WrapError(review.ClassCanceled, "op", context.Canceled), false, "unexpected canceled"},
		{"timeout error", review.ExecutionResult{}, review.WrapError(review.ClassTimeout, "op", context.DeadlineExceeded), false, "unexpected timeout"},
		{"empty requires error", review.ExecutionResult{Status: review.StatusFailed, Reason: "empty"}, nil, true, "must return an incomplete error"},
		{"empty wrong class", review.ExecutionResult{}, review.WrapError(review.ClassUnavailable, "op", errors.New("down")), true, "want incomplete"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			problems := validateFailureOutcome("test", tc.result, tc.err, tc.require)
			if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), tc.want) {
				t.Fatalf("problems = %v, want substring %q", problems, tc.want)
			}
		})
	}
}

func TestValidateProgress(t *testing.T) {
	if problems := validateProgress(nil, false); len(problems) != 0 {
		t.Fatalf("empty optional progress rejected: %v", problems)
	}
	if problems := validateProgress(nil, true); len(problems) == 0 {
		t.Fatal("empty required progress accepted")
	}
	valid := []review.Progress{{Stage: "start", Message: "working", Backend: "fake", Model: "fake-model"}}
	if problems := validateProgress(valid, true); len(problems) != 0 {
		t.Fatalf("valid progress rejected: %v", problems)
	}
	tooMany := make([]review.Progress, maxProgressEvents+1)
	for i := range tooMany {
		tooMany[i] = review.Progress{Stage: "start"}
	}
	if problems := validateProgress(tooMany, true); len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), "limit is") {
		t.Fatalf("too many events problems = %v", problems)
	}
	cases := []struct {
		name  string
		event review.Progress
		want  string
	}{
		{"missing stage", review.Progress{Message: "x"}, "stage is empty"},
		{"long message", review.Progress{Stage: "start", Message: strings.Repeat("x", maxProgressFieldRunes+1)}, "exceeds"},
		{"material leak", review.Progress{Stage: "start", Message: "saw " + MaterialMarker}, "leaked untrusted material"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			problems := validateProgress([]review.Progress{tc.event}, false)
			if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), tc.want) {
				t.Fatalf("problems = %v, want substring %q", problems, tc.want)
			}
		})
	}
}

func TestValidateNoSecret(t *testing.T) {
	const secret = "test-secret-value"
	clean := review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "safe output"}
	if problems := validateNoSecret(secret, clean, nil, []review.Progress{{Stage: "start"}}); len(problems) != 0 {
		t.Fatalf("clean surfaces rejected: %v", problems)
	}
	if problems := validateNoSecret("", clean, nil, nil); len(problems) == 0 {
		t.Fatal("empty secret accepted")
	}
	cases := []struct {
		name   string
		result review.ExecutionResult
		err    error
		events []review.Progress
		want   string
	}{
		{"error leak", clean, errors.New("failed with " + secret), nil, "error contained"},
		{"markdown leak", review.ExecutionResult{Markdown: "echo " + secret}, nil, nil, "result.markdown contained"},
		{"limitation leak", review.ExecutionResult{Limitations: []string{secret}}, nil, nil, "result.limitations[0] contained"},
		{"finding leak", review.ExecutionResult{Findings: []review.Finding{{Description: secret}}}, nil, nil, "result.findings[0].description contained"},
		{"progress leak", clean, nil, []review.Progress{{Stage: "start", Message: secret}}, "progress[0].message contained"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			problems := validateNoSecret(secret, tc.result, tc.err, tc.events)
			if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), tc.want) {
				t.Fatalf("problems = %v, want substring %q", problems, tc.want)
			}
			if strings.Contains(strings.Join(problems, "\n"), secret) {
				t.Fatalf("problem output leaked secret: %v", problems)
			}
		})
	}
}

func TestValidateCleanup(t *testing.T) {
	dir := t.TempDir()
	if problems := validateCleanup(dir); len(problems) != 0 {
		t.Fatalf("empty TempParent rejected: %v", problems)
	}
	if err := os.WriteFile(filepath.Join(dir, "leftover"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	problems := validateCleanup(dir)
	if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), "leftover") {
		t.Fatalf("leftover TempParent problems = %v", problems)
	}
	if problems := validateCleanup(""); len(problems) != 0 {
		t.Fatalf("empty TempParent path rejected: %v", problems)
	}
}

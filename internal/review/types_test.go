package review

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

func TestZeroValuesAreSafeAndRejectIncompleteInput(t *testing.T) {
	if Status("").Valid() {
		t.Fatal("zero Status must not be valid")
	}
	if Verdict("").Valid() {
		t.Fatal("zero Verdict must not be valid")
	}
	if Severity("").Valid() {
		t.Fatal("zero Severity must not be valid")
	}

	if err := (ReviewRequest{}).Validate(); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("zero ReviewRequest.Validate() = %v, want ErrInvalidRequest", err)
	}
	if err := (ReviewContext{}).Validate(); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("zero ReviewContext.Validate() = %v, want ErrInvalidRequest", err)
	}
	if err := (GitScope{}).Validate(); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("zero GitScope.Validate() = %v, want ErrInvalidRequest", err)
	}
	if got := (Model{}).String(); got != "" {
		t.Fatalf("zero Model.String() = %q, want empty", got)
	}
	if err := (Model{}).Validate(); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("zero Model.Validate() = %v, want ErrInvalidRequest", err)
	}
	if err := (Capabilities{}).Validate(); err != nil {
		t.Fatalf("zero Capabilities.Validate() = %v, want nil", err)
	}
	if err := (ExecutionRequest{}).Validate(); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("zero ExecutionRequest.Validate() = %v, want ErrInvalidRequest", err)
	}
	if got := (Location{}).String(); got != "" {
		t.Fatalf("zero Location.String() = %q, want empty", got)
	}
	if err := (Finding{}).Validate(); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("zero Finding.Validate() = %v, want ErrInvalidRequest", err)
	}

	var zero ReviewResult
	if zero.Approved() {
		t.Fatal("zero ReviewResult must not be approved")
	}
	if err := zero.Validate(); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("zero ReviewResult.Validate() = %v, want ErrInvalidRequest", err)
	}
	normalized := zero.Normalize()
	if normalized.Status != StatusFailed || normalized.Verdict != "" {
		t.Fatalf("zero ReviewResult.Normalize() = %+v, want failed with no verdict", normalized)
	}
	if normalized.Approved() {
		t.Fatal("normalized zero ReviewResult must not be approved")
	}

	var nilErr *Error
	if got := nilErr.Error(); got == "" {
		t.Fatal("nil Error.Error() must be safe and non-empty")
	}
	if err := (*Error)(nil).Unwrap(); err != nil {
		t.Fatalf("nil Error.Unwrap() = %v, want nil", err)
	}
	if (*Error)(nil).Is(ErrInternal) {
		t.Fatal("nil Error must not match a sentinel")
	}
	if got := ErrorClassOf(nil); got != "" {
		t.Fatalf("ErrorClassOf(nil) = %q, want empty", got)
	}

	NotifyObserver(nil, Progress{Stage: "test"})
	ObserverFunc(nil).Observe(Progress{Stage: "test"})
	NopObserver.Observe(Progress{Stage: "test"})
}

func TestJSONExamples(t *testing.T) {
	const requestJSON = `{
		"id": "review-42",
		"repository": "aresowj/minao",
		"subject": "pull/42",
		"title": "Add review pipeline",
		"instructions": "Focus on data races and unsafe file access.",
		"metadata": {"base": "main"}
	}`
	var request ReviewRequest
	if err := json.Unmarshal([]byte(requestJSON), &request); err != nil {
		t.Fatalf("unmarshal ReviewRequest: %v", err)
	}
	if request.ID != "review-42" || request.Subject != "pull/42" || request.Metadata["base"] != "main" {
		t.Fatalf("unexpected ReviewRequest: %+v", request)
	}
	if err := request.Validate(); err != nil {
		t.Fatalf("sample ReviewRequest.Validate() = %v", err)
	}
	assertJSONRoundTrip(t, request)

	const executionJSON = `{
		"request_id": "review-42",
		"model": {"provider": "deepseek", "id": "deepseek/deepseek-flash", "effort": "default"},
		"instructions": "Focus on data races and unsafe file access.",
		"context": {
			"text": [
				{"label": "diff", "text": "+func run() error { return nil }"}
			],
			"attachments": [
				{"name": "screenshot.webp", "media_type": "image/webp", "path": "attachments/screenshot.webp", "size_bytes": 2048, "sha256": "abc123"}
			],
			"workspace": "/tmp/review-ws",
			"git": {
				"base_sha": "1111111111111111111111111111111111111111",
				"head_sha": "2222222222222222222222222222222222222222",
				"merge_base": "3333333333333333333333333333333333333333"
			},
			"limitations": ["image decoded but not OCRed"]
		},
		"timeout_seconds": 1200
	}`
	var execution ExecutionRequest
	if err := json.Unmarshal([]byte(executionJSON), &execution); err != nil {
		t.Fatalf("unmarshal ExecutionRequest: %v", err)
	}
	if execution.Model.String() != "deepseek/deepseek-flash" {
		t.Fatalf("Model.String() = %q", execution.Model.String())
	}
	if execution.Context.Git == nil || execution.Context.Git.HeadSHA == "" {
		t.Fatalf("Git scope missing from ExecutionRequest: %+v", execution.Context.Git)
	}
	if err := execution.Validate(); err != nil {
		t.Fatalf("sample ExecutionRequest.Validate() = %v", err)
	}
	assertJSONRoundTrip(t, execution)

	const resultJSON = `{
		"status": "completed",
		"verdict": "changes_requested",
		"summary": "One concurrency issue found.",
		"findings": [
			{
				"severity": "high",
				"location": {"path": "internal/review/types.go", "start_line": 10, "end_line": 12},
				"description": "Concurrent map write.",
				"recommendation": "Guard the map with a mutex."
			}
		],
		"limitations": ["fuzz tests were not run"],
		"attempts": [
			{
				"backend": "opencode",
				"model": {"provider": "deepseek", "id": "deepseek/deepseek-flash"},
				"status": "completed",
				"verdict": "changes_requested",
				"duration_ms": 1234
			}
		],
		"markdown": "## Review\n\nOne change requested."
	}`
	var result ReviewResult
	if err := json.Unmarshal([]byte(resultJSON), &result); err != nil {
		t.Fatalf("unmarshal ReviewResult: %v", err)
	}
	if result.Status != StatusCompleted || result.Verdict != VerdictChangesRequested {
		t.Fatalf("unexpected ReviewResult status/verdict: %+v", result)
	}
	if len(result.Findings) != 1 || result.Findings[0].Location.String() != "internal/review/types.go:10-12" {
		t.Fatalf("unexpected findings: %+v", result.Findings)
	}
	if len(result.Attempts) != 1 || result.Attempts[0].DurationMilliseconds != 1234 {
		t.Fatalf("unexpected attempts: %+v", result.Attempts)
	}
	if err := result.Validate(); err != nil {
		t.Fatalf("sample ReviewResult.Validate() = %v", err)
	}
	assertJSONRoundTrip(t, result)

	const executionResultJSON = `{
		"status": "skipped",
		"reason": "no reviewable files",
		"limitations": ["scope empty"]
	}`
	var executionResult ExecutionResult
	if err := json.Unmarshal([]byte(executionResultJSON), &executionResult); err != nil {
		t.Fatalf("unmarshal ExecutionResult: %v", err)
	}
	if executionResult.Status != StatusSkipped || executionResult.Reason != "no reviewable files" {
		t.Fatalf("unexpected ExecutionResult: %+v", executionResult)
	}
	assertJSONRoundTrip(t, executionResult)
}

func TestExecutionResultResponseFormat(t *testing.T) {
	if ResponseFormatMarkdown != "" {
		t.Fatalf("zero-value ResponseFormatMarkdown = %q, want empty", ResponseFormatMarkdown)
	}
	if !ResponseFormatMarkdown.Valid() || !ResponseFormatStructured.Valid() {
		t.Fatal("known response formats must be valid")
	}
	if ResponseFormat("json").Valid() {
		t.Fatal("unsupported response format must be invalid")
	}

	var raw ExecutionResult
	if raw.ResponseFormat != ResponseFormatMarkdown {
		t.Fatalf("zero ExecutionResult format = %q, want markdown", raw.ResponseFormat)
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("marshal raw ExecutionResult: %v", err)
	}
	if strings.Contains(string(encoded), "response_format") {
		t.Fatalf("zero response format must be omitted: %s", encoded)
	}
	assertJSONRoundTrip(t, raw)

	structured := ExecutionResult{
		Status:         StatusCompleted,
		ResponseFormat: ResponseFormatStructured,
		Verdict:        VerdictPass,
		Summary:        "Structured only.",
		Limitations:    []string{"partial checkout"},
	}
	if structured.ResponseFormat != ResponseFormatStructured {
		t.Fatalf("structured format = %q", structured.ResponseFormat)
	}
	assertJSONRoundTrip(t, structured)
}

func TestIncompleteReviewHandling(t *testing.T) {
	completedAttempt := Attempt{
		Backend: "opencode",
		Status:  StatusCompleted,
		Verdict: VerdictPass,
	}

	tests := []struct {
		name      string
		result    ReviewResult
		wantPass  bool
		wantValid error
	}{
		{
			name: "complete clean pass",
			result: ReviewResult{
				Status:   StatusCompleted,
				Verdict:  VerdictPass,
				Attempts: []Attempt{completedAttempt},
			},
			wantPass: true,
		},
		{
			name: "missing verdict defaults to comment",
			result: ReviewResult{
				Status:   StatusCompleted,
				Attempts: []Attempt{completedAttempt},
			},
			wantValid: ErrInvalidRequest,
		},
		{
			name: "pass without attempts is incomplete",
			result: ReviewResult{
				Status:  StatusCompleted,
				Verdict: VerdictPass,
			},
			wantValid: ErrIncomplete,
		},
		{
			name: "pass with findings is incomplete",
			result: ReviewResult{
				Status:  StatusCompleted,
				Verdict: VerdictPass,
				Findings: []Finding{{
					Severity:    SeverityHigh,
					Location:    Location{Path: "main.go", StartLine: 1},
					Description: "bug",
				}},
				Attempts: []Attempt{completedAttempt},
			},
			wantValid: ErrIncomplete,
		},
		{
			name: "pass with limitations is incomplete",
			result: ReviewResult{
				Status:      StatusCompleted,
				Verdict:     VerdictPass,
				Limitations: []string{"partial checkout"},
				Attempts:    []Attempt{completedAttempt},
			},
			wantValid: ErrIncomplete,
		},
		{
			name: "pass with only skipped attempts is incomplete",
			result: ReviewResult{
				Status:   StatusCompleted,
				Verdict:  VerdictPass,
				Attempts: []Attempt{{Backend: "local", Status: StatusSkipped}},
			},
			wantValid: ErrIncomplete,
		},
		{
			name: "pass with no completed attempt is incomplete",
			result: ReviewResult{
				Status:   StatusCompleted,
				Verdict:  VerdictPass,
				Attempts: []Attempt{{Backend: "local", Status: StatusFailed}},
			},
			wantValid: ErrIncomplete,
		},
		{
			name: "comment with findings is valid",
			result: ReviewResult{
				Status:  StatusCompleted,
				Verdict: VerdictComment,
				Findings: []Finding{{
					Severity:    SeverityMedium,
					Location:    Location{Path: "main.go", StartLine: 1},
					Description: "note",
				}},
				Attempts: []Attempt{completedAttempt},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.result.Approved(); got != tt.wantPass {
				t.Fatalf("Approved() = %v, want %v", got, tt.wantPass)
			}
			err := tt.result.Validate()
			if tt.wantValid == nil {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
			} else if !errors.Is(err, tt.wantValid) {
				t.Fatalf("Validate() = %v, want %v", err, tt.wantValid)
			}
			normalized := tt.result.Normalize()
			if normalized.Verdict == VerdictPass && !normalized.Approved() {
				t.Fatalf("Normalize() left an incomplete pass: %+v", normalized)
			}
		})
	}

	t.Run("normalize downgrades incomplete pass and preserves receiver", func(t *testing.T) {
		original := ReviewResult{
			Status:      StatusCompleted,
			Verdict:     VerdictPass,
			Limitations: []string{"limited evidence"},
			Attempts:    []Attempt{{Status: StatusCompleted}},
		}
		normalized := original.Normalize()
		if normalized.Verdict != VerdictComment {
			t.Fatalf("Normalize().Verdict = %q, want comment", normalized.Verdict)
		}
		if original.Verdict != VerdictPass || original.Attempts[0].Verdict != "" {
			t.Fatalf("Normalize() mutated receiver: %+v", original)
		}
		if normalized.Approved() {
			t.Fatal("downgraded result must not be approved")
		}
	})

	t.Run("normalize clears verdict for failed skipped and unknown statuses", func(t *testing.T) {
		for _, status := range []Status{StatusFailed, StatusSkipped, Status("unknown")} {
			result := ReviewResult{
				Status:  status,
				Verdict: VerdictPass,
				Attempts: []Attempt{
					{Status: StatusCompleted, Verdict: VerdictPass},
					{Status: StatusSkipped, Verdict: VerdictPass},
					{Status: Status("mystery"), Verdict: VerdictPass},
				},
			}
			normalized := result.Normalize()
			if normalized.Verdict != "" {
				t.Fatalf("%q: Verdict = %q, want empty", status, normalized.Verdict)
			}
			if status == "" {
				t.Fatalf("unexpected empty status in test")
			}
			if !normalized.Status.Valid() {
				t.Fatalf("normalized Status %q must be valid", normalized.Status)
			}
			if normalized.Attempts[0].Verdict != VerdictPass {
				t.Fatalf("completed attempt verdict changed: %+v", normalized.Attempts[0])
			}
			if normalized.Attempts[1].Verdict != "" {
				t.Fatalf("skipped attempt verdict not cleared: %+v", normalized.Attempts[1])
			}
			if normalized.Attempts[2].Status != StatusFailed || normalized.Attempts[2].Verdict != "" {
				t.Fatalf("invalid attempt not normalized to failed: %+v", normalized.Attempts[2])
			}
			if normalized.Attempts[2].Reason == "" {
				t.Fatal("normalized invalid attempt should record a reason")
			}
		}
	})

	t.Run("validate rejects non-completed verdicts and malformed attempts", func(t *testing.T) {
		cases := []ReviewResult{
			{Status: StatusSkipped, Verdict: VerdictPass},
			{Status: StatusFailed, Verdict: VerdictComment},
			{Status: StatusCompleted, Verdict: VerdictComment, Attempts: []Attempt{{Status: StatusSkipped, Verdict: VerdictComment}}},
			{Status: StatusCompleted, Verdict: VerdictComment, Attempts: []Attempt{{Status: Status("bogus")}}},
			{Status: StatusCompleted, Verdict: VerdictComment, Findings: []Finding{{Severity: SeverityLow, Location: Location{Path: "a"}, Description: ""}}},
		}
		for i, result := range cases {
			if err := result.Validate(); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("case %d: Validate() = %v, want ErrInvalidRequest", i, err)
			}
		}
	})
}

func TestPortsErrorsAndObserver(t *testing.T) {
	if err := WrapError(ClassUnavailable, "backend.Execute", nil); err != nil {
		t.Fatalf("WrapError(nil) = %v, want nil", err)
	}
	inner := errors.New("connection refused")
	wrapped := WrapError(ClassUnavailable, "backend.Execute", inner)
	if !errors.Is(wrapped, ErrUnavailable) {
		t.Fatal("wrapped error must match ErrUnavailable")
	}
	if !errors.Is(wrapped, inner) {
		t.Fatal("wrapped error must preserve inner cause")
	}
	var typed *Error
	if !errors.As(wrapped, &typed) || typed.Class != ClassUnavailable || typed.Op != "backend.Execute" {
		t.Fatalf("errors.As failed: %#v", typed)
	}
	if got := ErrorClassOf(wrapped); got != ClassUnavailable {
		t.Fatalf("ErrorClassOf(wrapped) = %q", got)
	}
	if got := ErrorClassOf(context.Canceled); got != ClassCanceled {
		t.Fatalf("ErrorClassOf(context.Canceled) = %q", got)
	}
	if got := ErrorClassOf(context.DeadlineExceeded); got != ClassTimeout {
		t.Fatalf("ErrorClassOf(context.DeadlineExceeded) = %q", got)
	}
	if got := ErrorClassOf(io.EOF); got != ClassInternal {
		t.Fatalf("ErrorClassOf(io.EOF) = %q", got)
	}
	if got := ErrorClassOf(ErrPublish); got != ClassPublish {
		t.Fatalf("ErrorClassOf(ErrPublish) = %q", got)
	}
	const op = "ReviewContext.Validate"
	if err := invalid(op, "bad %s", "input"); !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "bad input") {
		t.Fatalf("invalid() = %v", err)
	}
	if err := WrapError(ClassCanceled, "input.Collect", context.Canceled); !errors.Is(err, ErrCanceled) || !errors.Is(err, context.Canceled) {
		t.Fatal("canceled error must match both sentinel and context.Canceled")
	}

	var events []Progress
	observer := ObserverFunc(func(progress Progress) { events = append(events, progress) })
	NotifyObserver(observer, Progress{Stage: "collect", Message: "started"})
	NotifyObserver(nil, Progress{Stage: "ignored"})
	if len(events) != 1 || events[0].Stage != "collect" {
		t.Fatalf("unexpected progress events: %+v", events)
	}
}

func TestPortSignatures(t *testing.T) {
	var _ InputSource = (*stubInputSource)(nil)
	var _ Backend = (*stubBackend)(nil)
	var _ Publisher = (*stubPublisher)(nil)
	var _ ReviewerRequester = (*stubRequester)(nil)
}

type stubInputSource struct{}

func (*stubInputSource) Collect(context.Context, ReviewRequest) (ReviewContext, error) {
	return ReviewContext{}, ErrUnsupported
}

type stubBackend struct{}

func (*stubBackend) ID() string                          { return "stub" }
func (*stubBackend) Capabilities() Capabilities          { return Capabilities{ReadOnly: true} }
func (*stubBackend) Doctor(context.Context, Model) error { return nil }
func (*stubBackend) Execute(context.Context, ExecutionRequest, Observer) (ExecutionResult, error) {
	return ExecutionResult{Status: StatusSkipped}, nil
}

type stubPublisher struct{}

func (*stubPublisher) Publish(context.Context, ReviewRequest, ReviewResult) error { return nil }

type stubRequester struct{}

func (*stubRequester) RequestReview(context.Context, ReviewRequest, Observer) (ReviewResult, error) {
	return ReviewResult{Status: StatusSkipped}, nil
}

func assertJSONRoundTrip(t *testing.T, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %T: %v", value, err)
	}
	decoded := reflect.New(reflect.TypeOf(value))
	if err := json.Unmarshal(data, decoded.Interface()); err != nil {
		t.Fatalf("unmarshal %T: %v", value, err)
	}
	if got := decoded.Elem().Interface(); !reflect.DeepEqual(got, value) {
		t.Fatalf("JSON round trip mismatch for %T:\n got: %#v\nwant: %#v", value, got, value)
	}
}

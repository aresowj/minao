package output

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func validFinding() review.Finding {
	return review.Finding{
		Severity: review.SeverityHigh,
		Location: review.Location{
			Path:      "internal/widget/widget.go",
			StartLine: 10,
			EndLine:   12,
		},
		Description:    "Widget is closed twice.",
		Recommendation: "Track closure with sync.Once.",
	}
}

func TestParseVerdictLegacyCases(t *testing.T) {
	valid := []struct {
		input string
		want  review.Verdict
		count int
	}{
		{"Review verdict: APPROVE\n", review.VerdictPass, 1},
		{"Review verdict: COMMENT\n", review.VerdictComment, 1},
		{"Review verdict: REQUEST_CHANGES\n", review.VerdictChangesRequested, 1},
		{"  **Review verdict: APPROVE**\r\n", review.VerdictPass, 1},
		{"`Review verdict: REQUEST_CHANGES`.\n", review.VerdictChangesRequested, 1},
		{"> Review verdict: COMMENT\n", review.VerdictComment, 1},
		{"- Review verdict: APPROVE   \r\n", review.VerdictPass, 1},
		{"Review verdict: COMMENT.\n", review.VerdictComment, 1},
	}
	for _, tc := range valid {
		got := ParseVerdict(tc.input)
		if !got.Found {
			t.Errorf("ParseVerdict(%q) did not find a verdict: %+v", tc.input, got)
		}
		if got.Verdict != tc.want {
			t.Errorf("ParseVerdict(%q) = %q, want %q", tc.input, got.Verdict, tc.want)
		}
		if got.Count != tc.count {
			t.Errorf("ParseVerdict(%q) count = %d, want %d", tc.input, got.Count, tc.count)
		}
		if got.Warning != "" {
			t.Errorf("ParseVerdict(%q) unexpected warning %q", tc.input, got.Warning)
		}
	}

	fallback := []struct {
		input string
		count int
	}{
		{"", 0},
		{"No verdict was supplied.\n", 0},
		{"Review verdict: MAYBE\n", 1},
		{"Review verdict: APPROVE\nReview verdict: REQUEST_CHANGES\n", 2},
		{"Review verdict: APPROVE\nReview verdict: APPROVE\n", 2},
		{"The Review verdict: APPROVE is wrapped in prose\n", 1},
		{">> Review verdict: APPROVE\n", 1},
	}
	for _, tc := range fallback {
		got := ParseVerdict(tc.input)
		if got.Found {
			t.Errorf("ParseVerdict(%q) unexpectedly found verdict %q", tc.input, got.Verdict)
		}
		if got.Verdict != review.VerdictComment {
			t.Errorf("ParseVerdict(%q) verdict = %q, want comment", tc.input, got.Verdict)
		}
		if got.Count != tc.count {
			t.Errorf("ParseVerdict(%q) count = %d, want %d", tc.input, got.Count, tc.count)
		}
		if !strings.Contains(got.Warning, "missing or invalid; submitting as COMMENT") {
			t.Errorf("ParseVerdict(%q) warning = %q", tc.input, got.Warning)
		}
	}
}

func TestParseResponseRetainsMarkdownAndMapsVerdict(t *testing.T) {
	original := "# Review\n\nLooks good with caveats.\n\nReview verdict: REQUEST_CHANGES\n"
	var diagnostics bytes.Buffer
	result, err := ParseResponse(original, ParseOptions{Diagnostics: &diagnostics})
	if err != nil {
		t.Fatalf("ParseResponse returned error: %v", err)
	}
	if result.Status != review.StatusCompleted {
		t.Errorf("status = %q", result.Status)
	}
	if result.Verdict != review.VerdictChangesRequested {
		t.Errorf("verdict = %q", result.Verdict)
	}
	if result.Markdown != original {
		t.Error("original Markdown must be retained verbatim")
	}
	if len(result.Findings) != 0 || len(result.Limitations) != 0 {
		t.Errorf("unexpected findings/limitations: %+v %+v", result.Findings, result.Limitations)
	}
	if diagnostics.Len() != 0 {
		t.Errorf("unexpected diagnostics: %q", diagnostics.String())
	}
}

func TestParseResponseEmptyMissingAndConflictingNeverApprove(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		warning string
	}{
		{"empty", "", verdictWarning},
		{"missing", "A prose review without a verdict.\n", verdictWarning},
		{"invalid", "Review verdict: MAYBE\n", verdictWarning},
		{"conflicting", "Review verdict: APPROVE\nReview verdict: REQUEST_CHANGES\n", verdictWarning},
		{"duplicate", "Review verdict: APPROVE\n**Review verdict: APPROVE**\n", verdictWarning},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var diagnostics bytes.Buffer
			result, err := ParseResponse(tc.input, ParseOptions{Diagnostics: &diagnostics})
			if err != nil {
				t.Fatalf("ParseResponse returned error: %v", err)
			}
			if result.Verdict != review.VerdictComment {
				t.Fatalf("verdict = %q, want comment", result.Verdict)
			}
			if !containsString(result.Limitations, tc.warning) {
				t.Fatalf("limitations = %v, want warning %q", result.Limitations, tc.warning)
			}
			if !strings.Contains(diagnostics.String(), "WARN: "+tc.warning) {
				t.Fatalf("diagnostics = %q", diagnostics.String())
			}
			if result.Markdown != tc.input {
				t.Error("Markdown was not retained")
			}
			aggregate := review.ReviewResult{
				Status:      result.Status,
				Verdict:     result.Verdict,
				Summary:     result.Summary,
				Findings:    result.Findings,
				Limitations: result.Limitations,
				Attempts:    []review.Attempt{{Status: review.StatusCompleted, Verdict: review.VerdictPass}},
			}
			if aggregate.Approved() {
				t.Fatal("incomplete input must never approve")
			}
			if err := aggregate.Validate(); err != nil {
				t.Fatalf("aggregate validate: %v", err)
			}
		})
	}
}

func TestParseResponseCleanPassRemainsPass(t *testing.T) {
	result, err := ParseResponse("## Summary\n\nClean.\n\nReview verdict: APPROVE\n", ParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Verdict != review.VerdictPass {
		t.Fatalf("verdict = %q, want pass", result.Verdict)
	}
	if len(result.Limitations) != 0 {
		t.Fatalf("unexpected limitations: %v", result.Limitations)
	}
}

func TestParseResponseStructuredEnvelope(t *testing.T) {
	env := Envelope{
		Verdict:     "changes_requested",
		Summary:     "One serious issue.",
		Findings:    []review.Finding{validFinding()},
		Limitations: []string{"Network tests not run."},
		Markdown:    "# Review\n\nOriginal **Markdown**.\n\nReview verdict: REQUEST_CHANGES\n",
	}
	data, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	var diagnostics bytes.Buffer
	result, err := ParseResponse(string(data), ParseOptions{Diagnostics: &diagnostics})
	if err != nil {
		t.Fatalf("ParseResponse returned error: %v", err)
	}
	if result.Status != review.StatusCompleted || result.Verdict != review.VerdictChangesRequested {
		t.Errorf("unexpected status/verdict: %q/%q", result.Status, result.Verdict)
	}
	if result.Markdown != env.Markdown {
		t.Errorf("Markdown was not retained: %q", result.Markdown)
	}
	if result.Summary != env.Summary {
		t.Errorf("summary = %q", result.Summary)
	}
	if len(result.Findings) != 1 || result.Findings[0] != validFinding() {
		t.Errorf("findings = %+v", result.Findings)
	}
	if len(result.Limitations) != 1 || result.Limitations[0] != env.Limitations[0] {
		t.Errorf("limitations = %v", result.Limitations)
	}
	if diagnostics.Len() != 0 {
		t.Errorf("unexpected diagnostics: %q", diagnostics.String())
	}

	// Structured verdict spelling variants map to the same contract verdicts.
	for _, tc := range []struct {
		value string
		want  review.Verdict
	}{
		{"pass", review.VerdictPass},
		{"APPROVE", review.VerdictPass},
		{"comment", review.VerdictComment},
		{"COMMENT", review.VerdictComment},
		{"changes_requested", review.VerdictChangesRequested},
		{"REQUEST_CHANGES", review.VerdictChangesRequested},
	} {
		payload, _ := json.Marshal(map[string]any{"verdict": tc.value})
		got, err := ParseResponse(string(payload), ParseOptions{})
		if err != nil {
			t.Fatalf("verdict %q: %v", tc.value, err)
		}
		if got.Verdict != tc.want {
			t.Errorf("verdict %q mapped to %q, want %q", tc.value, got.Verdict, tc.want)
		}
	}
}

func TestParseResponseStructuredPassDowngradesOnEvidence(t *testing.T) {
	tests := []struct {
		name string
		env  Envelope
	}{
		{"findings", Envelope{Verdict: "pass", Findings: []review.Finding{validFinding()}}},
		{"limitations", Envelope{Verdict: "pass", Limitations: []string{"Skipped binary."}}},
		{"missing markdown verdict with explicit pass and limitations", Envelope{Verdict: "pass", Markdown: "body", Limitations: []string{"x"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data, _ := json.Marshal(tc.env)
			result, err := ParseResponse(string(data), ParseOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if result.Verdict != review.VerdictComment {
				t.Fatalf("verdict = %q, want comment", result.Verdict)
			}
			if !containsString(result.Limitations, downgradeWarning) {
				t.Fatalf("missing downgrade limitation: %v", result.Limitations)
			}
		})
	}

	data, _ := json.Marshal(Envelope{Verdict: "pass"})
	result, err := ParseResponse(string(data), ParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Verdict != review.VerdictPass || len(result.Limitations) != 0 {
		t.Fatalf("clean structured pass changed: %+v", result)
	}
}

func TestParseResponseStructuredFindingsRejectMissingLocations(t *testing.T) {
	malformedInputs := []string{
		`{"verdict":"pass","findings":[{"severity":"high","description":"no location"}]}`,
		`{"verdict":"pass","findings":[{"severity":"high","location":{},"description":"empty location"}]}`,
		`{"verdict":"pass","findings":[{"severity":"high","location":{"path":"a.go","start_line":10,"end_line":5},"description":"bad range"}]}`,
		`{"verdict":"pass","findings":[{"severity":"bogus","location":{"path":"a.go"},"description":"bad severity"}]}`,
		`{"verdict":"pass","findings":[{"severity":"high","location":{"path":"a.go"},"description":"  "}]}`,
		`{"verdict":`,
		`{"verdict":"pass","findings":"not-an-array"}`,
	}
	for _, input := range malformedInputs {
		result, err := ParseResponse(input, ParseOptions{})
		if err == nil {
			t.Fatalf("ParseResponse(%q) succeeded with %+v", input, result)
		}
		if !errors.Is(err, ErrMalformedResponse) {
			t.Errorf("ParseResponse(%q) error = %v, want ErrMalformedResponse", input, err)
		}
		if review.ErrorClassOf(err) != review.ClassIncomplete {
			t.Errorf("error class = %q, want incomplete", review.ErrorClassOf(err))
		}
	}

	// Path-only locations are valid and are not padded with invented lines.
	pathOnly := `{"verdict":"comment","findings":[{"severity":"low","location":{"path":"README.md"},"description":"Stale doc."}]}`
	result, err := ParseResponse(pathOnly, ParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Findings) != 1 {
		t.Fatalf("findings = %+v", result.Findings)
	}
	location := result.Findings[0].Location
	if location.Path != "README.md" || location.StartLine != 0 || location.EndLine != 0 {
		t.Fatalf("location was altered: %+v", location)
	}

	uppercase := "## Review\n\n```minao-review\n" +
		`{"verdict":"COMMENT","findings":[{"severity":" HIGH ","location":{"path":"a.go"},"description":"Case-normalized severity."}]}` +
		"\n```\n\nReview verdict: COMMENT\n"
	result, err = ParseResponse(uppercase, ParseOptions{})
	if err != nil {
		t.Fatalf("uppercase severity rejected: %v", err)
	}
	if len(result.Findings) != 1 || result.Findings[0].Severity != review.SeverityHigh {
		t.Fatalf("findings = %+v", result.Findings)
	}
}

func TestParseResponseStructuredBlockRetainsMarkdown(t *testing.T) {
	original := "# Review\n\nSomething noteworthy.\n\n" +
		"```minao-review\n" +
		`{"summary":"Structured summary","findings":[{"severity":"low","location":{"path":"doc.md","start_line":3},"description":"Wrong example."}]}` +
		"\n```\n\nReview verdict: COMMENT\n"
	result, err := ParseResponse(original, ParseOptions{})
	if err != nil {
		t.Fatalf("ParseResponse returned error: %v", err)
	}
	if result.Markdown != original {
		t.Error("original Markdown including the block must be retained")
	}
	if result.Summary != "Structured summary" {
		t.Errorf("summary = %q", result.Summary)
	}
	if len(result.Findings) != 1 || result.Findings[0].Location.Path != "doc.md" {
		t.Errorf("findings = %+v", result.Findings)
	}
	if result.Verdict != review.VerdictComment {
		t.Errorf("verdict = %q", result.Verdict)
	}

	t.Run("tilde fence", func(t *testing.T) {
		input := "Review verdict: COMMENT\n~~~minao-review\n" +
			`{"summary":"Tilde summary","findings":[{"severity":"low","location":{"path":"doc.md"},"description":"Tilde finding."}]}` +
			"\n~~~\n"
		got, err := ParseResponse(input, ParseOptions{})
		if err != nil {
			t.Fatalf("ParseResponse returned error: %v", err)
		}
		if got.Summary != "Tilde summary" || len(got.Findings) != 1 {
			t.Fatalf("unexpected result: %+v", got)
		}
		if got.Markdown != input {
			t.Error("original Markdown must be retained")
		}
	})

	t.Run("backtick fence does not close tilde block", func(t *testing.T) {
		input := "Review verdict: COMMENT\n~~~minao-review\n" +
			`{"summary":"Must stay inside"}` +
			"\n```\n~~~\n"
		_, err := ParseResponse(input, ParseOptions{})
		if !errors.Is(err, ErrMalformedResponse) {
			t.Fatalf("error = %v, want ErrMalformedResponse (backtick fence prematurely closed tilde block)", err)
		}
	})

	malformed := []string{
		"Review verdict: COMMENT\n```minao-review\n{bad json}\n```\n",
		"Review verdict: COMMENT\n```minao-review\n{\"findings\":[{\"severity\":\"high\",\"description\":\"no path\"}]}\n```\n",
		"Review verdict: COMMENT\n```minao-review\n{\"verdict\":\"pass\"}\n```\n```minao-review\n{}\n```\n",
		"Review verdict: COMMENT\n```minao-review\n{}\n",
	}
	for _, input := range malformed {
		if _, err := ParseResponse(input, ParseOptions{}); !errors.Is(err, ErrMalformedResponse) {
			t.Errorf("ParseResponse(%q) error = %v, want ErrMalformedResponse", input, err)
		}
	}
}

func TestParseResponseStructuredBlockConflictsWithVerdictLine(t *testing.T) {
	input := "Some review.\n\n```minao-review\n{\"verdict\":\"pass\"}\n```\n\nReview verdict: COMMENT\n"
	var diagnostics bytes.Buffer
	result, err := ParseResponse(input, ParseOptions{Diagnostics: &diagnostics})
	if err != nil {
		t.Fatal(err)
	}
	if result.Verdict != review.VerdictComment {
		t.Fatalf("verdict = %q, want comment", result.Verdict)
	}
	if !containsString(result.Limitations, conflictWarning) {
		t.Fatalf("limitations = %v", result.Limitations)
	}
	if !strings.Contains(diagnostics.String(), "Conflicting review verdicts") {
		t.Fatalf("diagnostics = %q", diagnostics.String())
	}
	if result.Markdown != input {
		t.Error("Markdown must be retained verbatim")
	}
}

func TestParseResponseDiagnosticsAreNotFindings(t *testing.T) {
	input := "# Review\n\n```text\n[HIGH] internal/widget.go:10 boom\n```\n\n" +
		"[CRITICAL] stderr noise at fake/path.go:1\n" +
		"Review verdict: COMMENT\n"
	result, err := ParseResponse(input, ParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Findings) != 0 {
		t.Fatalf("diagnostic-like lines became findings: %+v", result.Findings)
	}
	if result.Markdown != input {
		t.Error("Markdown must be retained verbatim")
	}
}

func TestParseResponseIgnoresTaggedBlockInsideOtherFence(t *testing.T) {
	input := "Review verdict: COMMENT\n\n~~~text\n```minao-review\n{\"verdict\":\"pass\"}\n```\n~~~\n"
	result, err := ParseResponse(input, ParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Verdict != review.VerdictComment || len(result.Findings) != 0 {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestParseResponseStdoutPurity(t *testing.T) {
	var diagnostics bytes.Buffer
	stdout := captureStdout(t, func() {
		if _, err := ParseResponse("Review verdict: MAYBE\n", ParseOptions{Diagnostics: &diagnostics}); err != nil {
			t.Fatalf("ParseResponse returned error: %v", err)
		}
		if _, err := ParseResponse("{\"verdict\":", ParseOptions{Diagnostics: &diagnostics}); err == nil {
			t.Fatal("expected malformed envelope error")
		}
	})
	if stdout != "" {
		t.Fatalf("parser wrote to stdout: %q", stdout)
	}
	if !strings.Contains(diagnostics.String(), "missing or invalid") {
		t.Fatalf("expected warning on diagnostics writer, got %q", diagnostics.String())
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	defer func() {
		os.Stdout = old
	}()
	fn()
	if err := w.Close(); err != nil {
		t.Fatalf("close pipe: %v", err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read pipe: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("close read pipe: %v", err)
	}
	return string(data)
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func TestParseResponseStructuredFindingUpdatesAndIgnoresToolMetadata(t *testing.T) {
	input := `{"verdict":"changes_requested","summary":"One issue.","findings":[{"id":"f-0000000000000000","state":"verified","feedback":"accepted_risk","severity":"high","location":{"path":"a.go","start_line":1},"description":"Missing check."}],"finding_updates":[{"id":"f-1111111111111111","status":"verified","evidence":"checked"}],"markdown":"Review verdict: REQUEST_CHANGES\n"}`
	result, err := ParseResponse(input, ParseOptions{})
	if err != nil {
		t.Fatalf("ParseResponse: %v", err)
	}
	if !result.StructuredFindings {
		t.Fatal("structured envelope did not mark StructuredFindings")
	}
	if len(result.Findings) != 1 || result.Findings[0].ID != "" || result.Findings[0].State != "" || result.Findings[0].Feedback != "" {
		t.Fatalf("backend finding metadata was trusted: %+v", result.Findings)
	}
	if len(result.FindingUpdates) != 1 || result.FindingUpdates[0].ID != "f-1111111111111111" || result.FindingUpdates[0].Status != "verified" {
		t.Fatalf("finding updates = %+v", result.FindingUpdates)
	}
	if _, err := ParseResponse(`{"verdict":"comment","finding_updates":[{"id":"f-1","status":"maybe"}]}`, ParseOptions{}); !errors.Is(err, ErrMalformedResponse) {
		t.Fatalf("invalid update status error = %v, want ErrMalformedResponse", err)
	}
}

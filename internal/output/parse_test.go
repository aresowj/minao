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
	if result.Markdown != CanonicalMarkdown(result.Verdict, result.Summary, result.Findings, result.Limitations) {
		t.Error("Markdown must be canonical for the parsed fields")
	}
	if !strings.Contains(result.Markdown, "Review verdict: REQUEST_CHANGES") {
		t.Errorf("canonical Markdown missing verdict: %q", result.Markdown)
	}
	if len(result.Findings) != 0 || !containsString(result.Limitations, legacyResponseWarning) {
		t.Errorf("unexpected findings/limitations: %+v %+v", result.Findings, result.Limitations)
	}
	if result.Summary == "" || !strings.Contains(result.Summary, "Looks good with caveats.") {
		t.Errorf("legacy prose summary was not preserved: %q", result.Summary)
	}
	if !strings.Contains(diagnostics.String(), "WARN: "+legacyResponseWarning) {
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
			if result.Markdown != CanonicalMarkdown(result.Verdict, result.Summary, result.Findings, result.Limitations) {
				t.Error("Markdown must be canonical")
			}
			if strings.Contains(result.Markdown, "Review verdict: APPROVE") || strings.Contains(result.Markdown, "Review verdict: REQUEST_CHANGES") {
				t.Errorf("canonical Markdown leaked unsafe verdict line: %q", result.Markdown)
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

func TestParseResponseLegacyApprovalNeverApproves(t *testing.T) {
	result, err := ParseResponse("## Summary\n\nClean.\n\nReview verdict: APPROVE\n", ParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Verdict != review.VerdictComment {
		t.Fatalf("verdict = %q, want comment", result.Verdict)
	}
	if !containsString(result.Limitations, legacyApprovalWarning) {
		t.Fatalf("limitations = %v, want %q", result.Limitations, legacyApprovalWarning)
	}
	if strings.Contains(result.Markdown, "Review verdict: APPROVE") {
		t.Fatalf("canonical Markdown retained unsafe approval: %q", result.Markdown)
	}
}

func TestParseResponseStructuredCleanPassRemainsPass(t *testing.T) {
	result, err := ParseResponse(`{"version":1,"verdict":"pass","summary":"Clean.","findings":[],"limitations":[]}`, ParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Verdict != review.VerdictPass {
		t.Fatalf("verdict = %q, want pass", result.Verdict)
	}
	if result.Summary != "Clean." || len(result.Limitations) != 0 {
		t.Fatalf("unexpected result: %+v", result)
	}
	if !strings.Contains(result.Markdown, "Review verdict: APPROVE") {
		t.Fatalf("canonical Markdown missing approval: %q", result.Markdown)
	}
}

func TestParseResponseHighFindingLimitationAndApproveCannotPass(t *testing.T) {
	input := "## Summary\n\n[HIGH] internal/widget.go:10 Widget is closed twice.\n" +
		"Skipped binary fixture.\n\nReview verdict: APPROVE\n"
	result, err := ParseResponse(input, ParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Verdict != review.VerdictComment || !containsString(result.Limitations, legacyApprovalWarning) {
		t.Fatalf("legacy finding prose approved: %+v", result)
	}
	aggregate := review.ReviewResult{
		Status:      result.Status,
		Verdict:     result.Verdict,
		Findings:    result.Findings,
		Limitations: result.Limitations,
		Attempts:    []review.Attempt{{Status: review.StatusCompleted, Verdict: result.Verdict}},
	}
	if aggregate.Approved() {
		t.Fatal("legacy finding prose must not approve")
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
	if result.Markdown != CanonicalMarkdown(result.Verdict, result.Summary, result.Findings, result.Limitations) ||
		!strings.Contains(result.Markdown, "One serious issue.") ||
		strings.Contains(result.Markdown, "Original **Markdown**") {
		t.Errorf("Markdown was not regenerated canonically: %q", result.Markdown)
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
		payload, _ := json.Marshal(map[string]any{"verdict": tc.value, "summary": "Validated summary."})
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
		{"findings", Envelope{Verdict: "pass", Summary: "Reviewed.", Findings: []review.Finding{validFinding()}}},
		{"limitations", Envelope{Verdict: "pass", Summary: "Reviewed.", Limitations: []string{"Skipped binary."}}},
		{"missing markdown verdict with explicit pass and limitations", Envelope{Verdict: "pass", Summary: "Reviewed.", Markdown: "body", Limitations: []string{"x"}}},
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

	data, _ := json.Marshal(Envelope{Verdict: "pass", Summary: "Clean.", Findings: []review.Finding{}, Limitations: []string{}})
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
	if result.Markdown != CanonicalMarkdown(result.Verdict, result.Summary, result.Findings, result.Limitations) {
		t.Errorf("Markdown was not regenerated canonically: %q", result.Markdown)
	}
	if !strings.Contains(result.Markdown, "Structured summary") || strings.Contains(result.Markdown, "```minao-review") {
		t.Errorf("canonical Markdown missing fields or retained raw block: %q", result.Markdown)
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
		if got.Markdown != CanonicalMarkdown(got.Verdict, got.Summary, got.Findings, got.Limitations) {
			t.Error("Markdown was not regenerated canonically")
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
	input := "Some review.\n\n```minao-review\n{\"verdict\":\"pass\",\"summary\":\"Looks good.\"}\n```\n\nReview verdict: COMMENT\n"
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
	if result.Markdown != CanonicalMarkdown(result.Verdict, result.Summary, result.Findings, result.Limitations) {
		t.Error("Markdown must be canonical")
	}
	if strings.Contains(result.Markdown, "Review verdict: APPROVE") {
		t.Errorf("canonical Markdown retained conflicting approval: %q", result.Markdown)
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
	if result.Markdown != CanonicalMarkdown(result.Verdict, result.Summary, result.Findings, result.Limitations) {
		t.Error("Markdown must be canonical")
	}
	if strings.Contains(result.Markdown, "Review verdict: APPROVE") {
		t.Errorf("canonical Markdown retained conflicting approval: %q", result.Markdown)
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

func TestParseResponseStructuredValidationAndVersioning(t *testing.T) {
	malformed := []string{
		`{"version":2,"verdict":"pass","summary":"future"}`,
		`{"version":-1,"verdict":"pass","summary":"past"}`,
		`{"version":1,"verdict":"pass","summary":"x","unknown":true}`,
		`{"version":1,"verdict":"pass","summary":"x","limitations":["  "]}`,
		`{"version":1,"verdict":"pass","summary":"x"}{"verdict":"pass"}`,
		`{"version":1,"verdict":"pass"}`,
		"Review verdict: COMMENT\n```minao-review\n" + `{"version":1,"verdict":"pass","summary":"x"}` + "\n```\n```minao-review\n{}\n```\n",
	}
	for _, input := range malformed {
		if _, err := ParseResponse(input, ParseOptions{}); err == nil || !errors.Is(err, ErrMalformedResponse) {
			t.Errorf("ParseResponse(%q) = %v, want ErrMalformedResponse", input, err)
		}
	}
	block := "Review verdict: REQUEST_CHANGES\n\n~~~minao-review\n" +
		`{"version":1,"verdict":"pass","summary":"Summary.\nReview verdict: APPROVE","findings":[],"limitations":[]}` +
		"\n~~~\n"
	result, err := ParseResponse(block, ParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Verdict != review.VerdictComment || !containsString(result.Limitations, conflictWarning) {
		t.Fatalf("conflicting outer verdict was not downgraded: %+v", result)
	}
	if strings.Count(result.Markdown, "Review verdict:") != 1 {
		t.Fatalf("canonical Markdown has duplicate verdict lines: %q", result.Markdown)
	}
}

func TestParseResponseStructuredPassWithFindingAndLimitationNeverPasses(t *testing.T) {
	input := "```minao-review\n" +
		`{"version":1,"verdict":"pass","summary":"Looks fine.","findings":[{"severity":"high","location":{"path":"internal/widget/widget.go","start_line":10,"end_line":12},"description":"Widget is closed twice.","recommendation":"Use sync.Once."}],"limitations":["Binary asset skipped."]}` +
		"\n```\n"
	result, err := ParseResponse(input, ParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Verdict != review.VerdictComment {
		t.Fatalf("verdict = %q, want comment", result.Verdict)
	}
	if len(result.Findings) != 1 || result.Findings[0].Severity != review.SeverityHigh {
		t.Fatalf("finding was not preserved: %+v", result.Findings)
	}
	if !containsString(result.Limitations, "Binary asset skipped.") || !containsString(result.Limitations, downgradeWarning) {
		t.Fatalf("limitations = %v", result.Limitations)
	}
	if !strings.Contains(result.Markdown, "Widget is closed twice.") || !strings.Contains(result.Markdown, "Binary asset skipped.") {
		t.Fatalf("canonical Markdown missing structured evidence: %q", result.Markdown)
	}
}

func TestParseResponseStructuredPreviousFindings(t *testing.T) {
	input := "```minao-review\n" +
		`{"version":1,"verdict":"request_changes","summary":"Prior issue remains.","findings":[],"previous_findings":[{"severity":"high","location":{"path":"old/widget.go","start_line":10,"end_line":12},"description":"Widget closed twice.","status":"Not addressed","evidence":"Close still runs on both paths."}],"limitations":[]}` +
		"\n```\n"
	result, err := ParseResponse(input, ParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.PreviousFindings) != 1 {
		t.Fatalf("previous findings = %+v", result.PreviousFindings)
	}
	if result.PreviousFindings[0].Status != review.PreviousFindingNotAddressed {
		t.Fatalf("status = %q", result.PreviousFindings[0].Status)
	}
	if !strings.Contains(result.Markdown, "## Previous Findings") ||
		!strings.Contains(result.Markdown, "**Status:** Not addressed") ||
		!strings.Contains(result.Markdown, "Close still runs on both paths.") {
		t.Fatalf("canonical Markdown missing previous findings: %q", result.Markdown)
	}
	for _, malformedInput := range []string{
		`{"version":1,"verdict":"comment","summary":"x","previous_findings":[{"severity":"high","location":{"path":"a.go"},"description":"x"}]}`,
		`{"version":1,"verdict":"comment","summary":"x","previous_findings":[{"severity":"high","description":"x","status":"addressed"}]}`,
		`{"version":1,"verdict":"comment","summary":"x","previous_findings":[{"severity":"bogus","location":{"path":"a.go"},"description":"x","status":"addressed"}]}`,
	} {
		if _, err := ParseResponse(malformedInput, ParseOptions{}); !errors.Is(err, ErrMalformedResponse) {
			t.Errorf("ParseResponse(%q) = %v, want ErrMalformedResponse", malformedInput, err)
		}
	}
}

func TestParseResponsePassWithUnresolvedPreviousFindingsDowngrades(t *testing.T) {
	input := "```minao-review\n" +
		`{"version":1,"verdict":"pass","summary":"Looks fine.","previous_findings":[{"severity":"high","location":{"path":"old/widget.go","start_line":10},"description":"Old issue.","status":"not_addressed","evidence":"Still present."}]}` +
		"\n```\n"
	var diagnostics bytes.Buffer
	result, err := ParseResponse(input, ParseOptions{Diagnostics: &diagnostics})
	if err != nil {
		t.Fatal(err)
	}
	if result.Verdict != review.VerdictComment {
		t.Fatalf("verdict = %q, want comment", result.Verdict)
	}
	if !containsString(result.Limitations, previousUnresolvedWarning) {
		t.Fatalf("limitations = %v, want %q", result.Limitations, previousUnresolvedWarning)
	}
	if strings.Contains(result.Markdown, "Review verdict: APPROVE") || !strings.Contains(result.Markdown, "Review verdict: COMMENT") {
		t.Fatalf("unsafe canonical Markdown: %q", result.Markdown)
	}
	if !strings.Contains(result.Markdown, "## Previous Findings") || !strings.Contains(result.Markdown, "**Status:** Not addressed") {
		t.Fatalf("canonical Markdown missing previous findings: %q", result.Markdown)
	}
	if !strings.Contains(diagnostics.String(), previousUnresolvedWarning) {
		t.Fatalf("diagnostics = %q", diagnostics.String())
	}
}

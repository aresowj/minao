package output

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aresowj/freshayes/internal/review"
)

func sampleResult() review.ReviewResult {
	return review.ReviewResult{
		Status:      review.StatusCompleted,
		Verdict:     review.VerdictChangesRequested,
		Summary:     "One issue found in widget handling.",
		Findings:    []review.Finding{validFinding()},
		Limitations: []string{"Skipped large binary fixture."},
		Attempts: []review.Attempt{{
			Backend:              "fake",
			Model:                review.Model{Provider: "p", ID: "m"},
			Status:               review.StatusCompleted,
			Verdict:              review.VerdictChangesRequested,
			Reason:               "completed",
			DurationMilliseconds: 1250,
		}},
		Markdown: "# Review\n\nOriginal **Markdown**.\n\nReview verdict: REQUEST_CHANGES\n",
	}
}

func TestRenderJSONStableAndNormalized(t *testing.T) {
	result := sampleResult()
	result.Summary = "Uses <angles> & ampersands."
	first, err := RenderJSON(result, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderJSON returned error: %v", err)
	}
	second, err := RenderJSON(result, RenderOptions{})
	if err != nil {
		t.Fatalf("second RenderJSON returned error: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("JSON output must be deterministic")
	}
	if !bytes.HasSuffix(first, []byte("\n")) {
		t.Fatal("JSON output must end with a newline")
	}
	if !strings.Contains(string(first), "<angles>") {
		t.Error("JSON should not HTML-escape content")
	}
	var decoded review.ReviewResult
	if err := json.Unmarshal(first, &decoded); err != nil {
		t.Fatalf("output is not valid JSON: %v", err)
	}
	if decoded.Status != result.Status || decoded.Verdict != result.Verdict {
		t.Errorf("decoded status/verdict = %q/%q", decoded.Status, decoded.Verdict)
	}
	if decoded.Summary != result.Summary {
		t.Errorf("decoded summary = %q", decoded.Summary)
	}
	if len(decoded.Findings) != 1 || decoded.Findings[0] != result.Findings[0] {
		t.Errorf("decoded findings = %+v", decoded.Findings)
	}
	if len(decoded.Limitations) != 1 || decoded.Limitations[0] != result.Limitations[0] {
		t.Errorf("decoded limitations = %v", decoded.Limitations)
	}
	if decoded.Markdown != result.Markdown {
		t.Errorf("decoded markdown = %q", decoded.Markdown)
	}
	if len(decoded.Attempts) != 1 || decoded.Attempts[0].Backend != "fake" {
		t.Errorf("decoded attempts = %+v", decoded.Attempts)
	}

	// A pass without completed attempts is normalized to comment without
	// mutating the caller's result.
	unsafe := review.ReviewResult{Status: review.StatusCompleted, Verdict: review.VerdictPass}
	data, err := RenderJSON(unsafe, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderJSON unsafe pass: %v", err)
	}
	var decodedUnsafe review.ReviewResult
	if err := json.Unmarshal(data, &decodedUnsafe); err != nil {
		t.Fatal(err)
	}
	if decodedUnsafe.Verdict != review.VerdictComment {
		t.Errorf("unsafe pass rendered as %q, want comment", decodedUnsafe.Verdict)
	}
	if unsafe.Verdict != review.VerdictPass {
		t.Error("caller result was mutated")
	}

	// A complete unqualified pass keeps its verdict.
	completePass := review.ReviewResult{
		Status:   review.StatusCompleted,
		Verdict:  review.VerdictPass,
		Attempts: []review.Attempt{{Status: review.StatusCompleted, Verdict: review.VerdictPass}},
	}
	data, err = RenderJSON(completePass, RenderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &decodedUnsafe); err != nil {
		t.Fatal(err)
	}
	if decodedUnsafe.Verdict != review.VerdictPass {
		t.Errorf("complete pass rendered as %q", decodedUnsafe.Verdict)
	}
}

func TestRenderMarkdownSectionsRetentionAndNoDuplicateVerdict(t *testing.T) {
	result := sampleResult()
	out, err := RenderMarkdown(result, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderMarkdown returned error: %v", err)
	}
	again, err := RenderMarkdown(result, RenderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if out != again {
		t.Fatal("Markdown output must be deterministic")
	}
	if !strings.HasPrefix(out, "# FreshAyes Review\n") {
		t.Fatalf("unexpected Markdown header: %q", firstLine(out))
	}
	for _, want := range []string{
		"- **Status:** completed",
		"- **Verdict:** changes_requested",
		"## Summary\n\nOne issue found in widget handling.",
		"## Findings",
		"- **[HIGH]** `internal/widget/widget.go:10-12` — Widget is closed twice.",
		"**Recommendation:** Track closure with sync.Once.",
		"## Limitations",
		"- Skipped large binary fixture.",
		"## Attempts",
		"`fake` / `p/m`: completed, verdict changes_requested (1250ms) — completed",
		"## Review\n\n# Review\n\nOriginal **Markdown**.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("Markdown missing %q\n%s", want, out)
		}
	}
	if got, want := strings.Count(out, "Review verdict:"), strings.Count(result.Markdown, "Review verdict:"); got != want {
		t.Errorf("rendered Markdown added or removed verdict lines: got %d want %d", got, want)
	}
	if !strings.HasSuffix(out, "\n") {
		t.Error("Markdown output must end with a newline")
	}
}

func TestRenderMarkdownEmptyResultSections(t *testing.T) {
	result := review.ReviewResult{
		Status:  review.StatusCompleted,
		Verdict: review.VerdictComment,
	}
	out, err := RenderMarkdown(result, RenderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "## Summary") || strings.Contains(out, "## Attempts") || strings.Contains(out, "## Review") {
		t.Errorf("unexpected empty sections:\n%s", out)
	}
	if !strings.Contains(out, "No structured findings.") || !strings.Contains(out, "No limitations reported.") {
		t.Errorf("missing empty-section text:\n%s", out)
	}
}

func TestRenderRedactsPrivateDetails(t *testing.T) {
	secret := "sk-abcdefgh1234567890"
	bearer := "Bearer tok_abcdef123456"
	basicCredential := "dXNlcjpwYXNzd29yZA=="
	tokenCredential := "tok_secretCredential987"
	password := "password=hunter2222"
	privateKey := "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----"
	privateName := "internal-secret-project"
	custom := RedactFunc(func(value string) string {
		return strings.ReplaceAll(value, privateName, "[custom-redacted]")
	})

	result := sampleResult()
	result.Summary = "Found " + secret + " and " + privateName + "."
	result.Findings[0].Description = "Token " + bearer + " leaked."
	result.Findings[0].Recommendation = "Remove " + password + " and key:\n" + privateKey
	result.Limitations = []string{"Could not inspect " + password + " or Authorization: Basic " + basicCredential}
	result.Attempts[0].Reason = "used " + secret + " and Authorization: Token " + tokenCredential
	result.Markdown = "# Review\n\n" + bearer + "\n" + privateKey +
		"\nProxy-Authorization: Basic " + basicCredential +
		"\nAuthorization: Token " + tokenCredential +
		"\nReview verdict: REQUEST_CHANGES\n"

	opts := RenderOptions{Redactor: custom}
	jsonOut, err := RenderJSON(result, opts)
	if err != nil {
		t.Fatal(err)
	}
	mdOut, err := RenderMarkdown(result, opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, rendered := range []string{string(jsonOut), mdOut} {
		for _, leaked := range []string{secret, "tok_abcdef123456", basicCredential, tokenCredential, "hunter2222", "MIIEowIBAAKCAQEA", privateName} {
			if strings.Contains(rendered, leaked) {
				t.Errorf("rendered output leaked %q:\n%s", leaked, rendered)
			}
		}
		if !strings.Contains(rendered, "[custom-redacted]") {
			t.Errorf("custom redactor was not applied:\n%s", rendered)
		}
		if !strings.Contains(rendered, "[REDACTED]") && !strings.Contains(rendered, "[REDACTED PRIVATE KEY]") {
			t.Errorf("built-in redaction was not applied:\n%s", rendered)
		}
	}
	if !strings.Contains(result.Summary, secret) || !strings.Contains(result.Markdown, bearer) {
		t.Error("renderer mutated the caller's result")
	}
}

func TestRenderErrorsAndWriterPurity(t *testing.T) {
	invalid := sampleResult()
	invalid.Findings[0].Location.Path = ""
	if _, err := RenderJSON(invalid, RenderOptions{}); err == nil {
		t.Fatal("expected validation error for invalid finding")
	}
	if _, err := RenderMarkdown(invalid, RenderOptions{}); err == nil {
		t.Fatal("expected validation error for invalid finding")
	}

	var buf bytes.Buffer
	if err := Render(&buf, invalid, FormatJSON, RenderOptions{}); err == nil {
		t.Fatal("expected error")
	}
	if buf.Len() != 0 {
		t.Fatalf("partial output written on error: %q", buf.String())
	}
	if err := Render(&buf, sampleResult(), Format("yaml"), RenderOptions{}); err == nil {
		t.Fatal("expected unknown format error")
	} else if !errors.Is(err, review.ErrInvalidRequest) {
		t.Errorf("unknown format error = %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("partial output written on unknown format: %q", buf.String())
	}
	if err := Render(nil, sampleResult(), FormatJSON, RenderOptions{}); err == nil {
		t.Fatal("expected nil writer error")
	}
	if err := Render(failingWriter{}, sampleResult(), FormatJSON, RenderOptions{}); err == nil {
		t.Fatal("expected writer error")
	} else if review.ErrorClassOf(err) != review.ClassInternal {
		t.Errorf("writer error class = %q", review.ErrorClassOf(err))
	}

	for _, format := range []Format{FormatJSON, FormatMarkdown} {
		var out bytes.Buffer
		if err := Render(&out, sampleResult(), format, RenderOptions{}); err != nil {
			t.Fatalf("Render %s: %v", format, err)
		}
		if out.Len() == 0 {
			t.Fatalf("Render %s wrote nothing", format)
		}
	}
}

func TestRenderStdoutPurity(t *testing.T) {
	var buffer bytes.Buffer
	stdout := captureStdout(t, func() {
		if err := Render(&buffer, sampleResult(), FormatJSON, RenderOptions{}); err != nil {
			t.Fatalf("Render returned error: %v", err)
		}
		if err := Render(&buffer, sampleResult(), FormatMarkdown, RenderOptions{}); err != nil {
			t.Fatalf("Render returned error: %v", err)
		}
	})
	if stdout != "" {
		t.Fatalf("renderer wrote to stdout: %q", stdout)
	}
	if buffer.Len() == 0 {
		t.Fatal("renderer wrote nothing to the supplied writer")
	}
}

func TestParseFormat(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  Format
	}{
		{"", FormatMarkdown},
		{"markdown", FormatMarkdown},
		{"MD", FormatMarkdown},
		{" JSON ", FormatJSON},
	} {
		got, err := ParseFormat(tc.input)
		if err != nil {
			t.Errorf("ParseFormat(%q): %v", tc.input, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseFormat(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
	if _, err := ParseFormat("xml"); err == nil {
		t.Fatal("expected error for unsupported format")
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, io.ErrShortWrite
}

func firstLine(value string) string {
	if idx := strings.IndexByte(value, '\n'); idx >= 0 {
		return value[:idx]
	}
	return value
}

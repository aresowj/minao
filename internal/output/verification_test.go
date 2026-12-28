package output

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func extendedFinding() review.Finding {
	return review.Finding{
		Severity:           review.SeverityHigh,
		Location:           review.Location{Path: "internal/widget/widget.go", StartLine: 10, EndLine: 12},
		Description:        "Widget is closed twice.",
		Evidence:           "close call at line 11 is reachable after cleanup",
		Impact:             "double close panics the worker loop",
		Confidence:         review.ConfidenceMedium,
		Remediation:        "guard close with sync.Once",
		VerificationStatus: review.VerificationStatusVerified,
	}
}

func TestParseResponseExtendedFindingFieldsReuseEnvelope(t *testing.T) {
	env := Envelope{
		Verdict:  "changes_requested",
		Summary:  "One verified issue.",
		Findings: []review.Finding{extendedFinding()},
	}
	env.Findings[0].Confidence = review.Confidence(" HIGH ")
	env.Findings[0].VerificationStatus = review.VerificationStatus(" VERIFIED ")
	data, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	result, err := ParseResponse("```minao-review\n"+string(data)+"\n```", ParseOptions{})
	if err != nil {
		t.Fatalf("ParseResponse: %v", err)
	}
	if len(result.Findings) != 1 {
		t.Fatalf("findings = %+v", result.Findings)
	}
	got := result.Findings[0]
	if got.Evidence != "close call at line 11 is reachable after cleanup" ||
		got.Impact != "double close panics the worker loop" ||
		got.Confidence != review.ConfidenceHigh ||
		got.Remediation != "guard close with sync.Once" ||
		got.VerificationStatus != review.VerificationStatusVerified {
		t.Fatalf("extended finding = %+v", got)
	}

	for _, raw := range []string{
		`{"verdict":"comment","findings":[{"severity":"high","location":{"path":"a.go"},"description":"x","confidence":"certain"}]}`,
		`{"verdict":"comment","findings":[{"severity":"high","location":{"path":"a.go"},"description":"x","verification_status":"approved"}]}`,
	} {
		_, err := ParseResponse(raw, ParseOptions{})
		if err == nil || !errors.Is(err, ErrMalformedResponse) {
			t.Fatalf("ParseResponse(%s) err = %v, want malformed", raw, err)
		}
	}
}

func TestRenderJSONStripsInternalCandidateID(t *testing.T) {
	target := extendedFinding()
	target.CandidateID = "candidate-0"
	untargeted := extendedFinding()
	untargeted.Location.Path = "internal/other/other.go"
	untargeted.Description = "Untargeted low-severity issue."
	untargeted.Severity = review.SeverityLow
	untargeted.CandidateID = "candidate-injected"
	result := review.ReviewResult{
		Status:   review.StatusCompleted,
		Verdict:  review.VerdictChangesRequested,
		Summary:  "Verified issue.",
		Findings: []review.Finding{target, untargeted},
		Attempts: []review.Attempt{{Backend: "fake", Status: review.StatusCompleted, Verdict: review.VerdictChangesRequested}},
	}
	jsonOut, err := RenderJSON(result, RenderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(jsonOut), "candidate_id") {
		t.Fatalf("JSON leaked internal candidate_id: %s", jsonOut)
	}
	if result.Findings[1].CandidateID != "candidate-injected" {
		t.Fatal("RenderJSON mutated caller findings")
	}
}

func TestRenderExtendedFindingFieldsAndRedaction(t *testing.T) {
	secret := "sk-abcdefgh1234567890"
	result := review.ReviewResult{
		Status:           review.StatusCompleted,
		Verdict:          review.VerdictChangesRequested,
		Summary:          "Verified issue.",
		Findings:         []review.Finding{extendedFinding()},
		Attempts:         []review.Attempt{{Backend: "fake", Status: review.StatusCompleted, Verdict: review.VerdictChangesRequested}},
		VerificationMode: review.VerificationModeStandard,
	}
	result.Findings[0].Evidence = "found token " + secret
	jsonOut, err := RenderJSON(result, RenderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(jsonOut), secret) {
		t.Fatalf("JSON leaked secret: %s", jsonOut)
	}
	var decoded review.ReviewResult
	if err := json.Unmarshal(jsonOut, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.VerificationMode != review.VerificationModeStandard {
		t.Fatalf("verification mode = %q", decoded.VerificationMode)
	}
	if decoded.Findings[0].VerificationStatus != review.VerificationStatusVerified ||
		decoded.Findings[0].Remediation != "guard close with sync.Once" ||
		decoded.Findings[0].Impact != "double close panics the worker loop" {
		t.Fatalf("decoded finding = %+v", decoded.Findings[0])
	}

	mdOut, err := RenderMarkdown(result, RenderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"**Evidence:**", "**Impact:** double close panics the worker loop",
		"**Confidence:** medium", "**Remediation:** guard close with sync.Once",
		"**Verification:** verified",
	} {
		if !strings.Contains(mdOut, want) {
			t.Errorf("markdown missing %q:\n%s", want, mdOut)
		}
	}
	if strings.Contains(mdOut, secret) {
		t.Fatalf("markdown leaked secret:\n%s", mdOut)
	}
	if bytes.Contains(jsonOut, []byte(secret)) {
		t.Fatal("JSON leaked secret")
	}
}

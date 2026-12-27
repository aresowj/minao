package verify

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func fullFinding(path string, line int, description string) review.Finding {
	return review.Finding{
		Severity:           review.SeverityHigh,
		Location:           review.Location{Path: path, StartLine: line, EndLine: line},
		Description:        description,
		Evidence:           "pinned material shows the defective line",
		Impact:             "requests fail with a nil dereference",
		Confidence:         review.ConfidenceHigh,
		Remediation:        "add a nil guard before use",
		VerificationStatus: review.VerificationStatusCandidate,
	}
}

func fileMaterial(path string, lines int) review.ReviewContext {
	text := strings.Repeat("line\n", lines)
	return review.ReviewContext{Text: []review.LabeledText{{Label: path, Text: text}}}
}

func diffMaterial() review.ReviewContext {
	diff := "diff --git a/internal/widget/widget.go b/internal/widget/widget.go\n" +
		"--- a/internal/widget/widget.go\n" +
		"+++ b/internal/widget/widget.go\n" +
		"@@ -1,2 +1,4 @@\n" +
		" line1\n" +
		"+line2\n" +
		"+line3\n" +
		" line4\n"
	return review.ReviewContext{
		Text: []review.LabeledText{
			{Label: "git:changed-files", Text: "internal/widget/widget.go"},
			{Label: "git:diff", Text: diff},
		},
		Git: &review.GitScope{
			BaseSHA: "1111111111111111111111111111111111111111",
			HeadSHA: "2222222222222222222222222222222222222222",
		},
	}
}

func TestDeterministicValidateChecksPinnedMaterialAndPreservesConcerns(t *testing.T) {
	t.Run("valid file finding is deterministic", func(t *testing.T) {
		findings, limitations := DeterministicValidate([]review.Finding{
			fullFinding("sample.go", 2, "nil dereference"),
		}, fileMaterial("sample.go", 4))
		if len(limitations) != 0 {
			t.Fatalf("limitations = %v", limitations)
		}
		if findings[0].VerificationStatus != review.VerificationStatusDeterministic {
			t.Fatalf("status = %q", findings[0].VerificationStatus)
		}
	})

	t.Run("missing detail and unreachable line remain unverified", func(t *testing.T) {
		missing := fullFinding("sample.go", 2, "missing evidence")
		missing.Evidence = ""
		missing.Impact = ""
		missing.Remediation = ""
		missing.Confidence = ""
		outOfRange := fullFinding("sample.go", 99, "line too large")
		unknownPath := fullFinding("other.go", 1, "unknown path")
		findings, limitations := DeterministicValidate(
			[]review.Finding{missing, outOfRange, unknownPath},
			fileMaterial("sample.go", 4),
		)
		for i, finding := range findings {
			if finding.VerificationStatus != review.VerificationStatusUnverified {
				t.Fatalf("finding[%d] status = %q, want unverified", i, finding.VerificationStatus)
			}
		}
		if findings[0].Confidence != review.ConfidenceUnknown {
			t.Fatalf("missing confidence = %q, want unknown", findings[0].Confidence)
		}
		joined := strings.Join(limitations, "\n")
		for _, want := range []string{
			"evidence is missing", "impact is missing", "remediation is missing",
			"outside the pinned file", "absent from pinned material",
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("limitations missing %q: %v", want, limitations)
			}
		}
	})

	t.Run("diff scope validates changed lines and rejects out of scope", func(t *testing.T) {
		inScope := fullFinding("internal/widget/widget.go", 2, "changed line")
		unchanged := fullFinding("internal/widget/widget.go", 1, "unchanged context line")
		otherFile := fullFinding("other.go", 1, "outside changed files")
		findings, limitations := DeterministicValidate(
			[]review.Finding{inScope, unchanged, otherFile},
			diffMaterial(),
		)
		if findings[0].VerificationStatus != review.VerificationStatusDeterministic {
			t.Fatalf("changed line status = %q", findings[0].VerificationStatus)
		}
		for _, i := range []int{1, 2} {
			if findings[i].VerificationStatus != review.VerificationStatusUnverified {
				t.Fatalf("finding[%d] status = %q", i, findings[i].VerificationStatus)
			}
		}
		joined := strings.Join(limitations, "\n")
		if !strings.Contains(joined, "not in the changed lines") || !strings.Contains(joined, "absent from pinned material") {
			t.Fatalf("limitations = %v", limitations)
		}
	})

	t.Run("workspace file validates line reachability", func(t *testing.T) {
		workspace := t.TempDir()
		if err := os.MkdirAll(filepath.Join(workspace, "pkg"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workspace, "pkg", "a.go"), []byte("one\ntwo\nthree\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		material := review.ReviewContext{
			Workspace: workspace,
			Text:      []review.LabeledText{{Label: "git:changed-files", Text: "pkg/a.go"}},
		}
		okFinding := fullFinding("pkg/a.go", 3, "reachable")
		badFinding := fullFinding("pkg/a.go", 9, "out of range")
		findings, limitations := DeterministicValidate(
			[]review.Finding{okFinding, badFinding},
			material,
		)
		if findings[0].VerificationStatus != review.VerificationStatusDeterministic {
			t.Fatalf("reachable status = %q", findings[0].VerificationStatus)
		}
		if findings[1].VerificationStatus != review.VerificationStatusUnverified {
			t.Fatalf("out of range status = %q", findings[1].VerificationStatus)
		}
		if len(limitations) != 1 || !strings.Contains(limitations[0], "outside the pinned file") {
			t.Fatalf("limitations = %v", limitations)
		}
	})
}

func TestDeduplicateMergesDuplicatesAndKeepsDistinctFindings(t *testing.T) {
	a := fullFinding("a.go", 2, "nil map write in handler")
	a.Severity = review.SeverityMedium
	b := fullFinding("a.go", 2, "nil map write in handler path")
	b.Severity = review.SeverityHigh
	b.Evidence = "second specialist confirms the same nil map write"
	c := fullFinding("a.go", 2, "unrelated secret exposure in logger")
	d := fullFinding("b.go", 2, "nil map write in handler")
	out := Deduplicate([]review.Finding{a, b, c, d})
	if len(out) != 3 {
		t.Fatalf("deduplicated length = %d, want 3: %+v", len(out), out)
	}
	if out[0].Severity != review.SeverityHigh {
		t.Fatalf("merged severity = %q, want high", out[0].Severity)
	}
	if !strings.Contains(out[0].Evidence, "second specialist") || !strings.Contains(out[0].Evidence, "pinned material") {
		t.Fatalf("merged evidence = %q", out[0].Evidence)
	}
	if out[1].Description != c.Description || out[2].Location.Path != "b.go" {
		t.Fatalf("unexpected ordering/content: %+v", out)
	}
}

func TestMergeVerificationStatusesAndPreservesUnresolved(t *testing.T) {
	findings := []review.Finding{
		fullFinding("a.go", 2, "verified issue"),
		fullFinding("a.go", 3, "refuted issue"),
		fullFinding("a.go", 4, "missing verifier decision"),
		fullFinding("a.go", 5, "low severity deterministic"),
	}
	findings[3].Severity = review.SeverityLow
	findings[3].VerificationStatus = review.VerificationStatusDeterministic
	verified := fullFinding("a.go", 2, "verified issue")
	verified.VerificationStatus = review.VerificationStatusVerified
	verified.Evidence = "verifier confirmed the defect"
	refuted := fullFinding("a.go", 3, "refuted issue")
	refuted.VerificationStatus = review.VerificationStatusRefuted
	refuted.Evidence = "guard exists in pinned caller"
	updated, refutedCount, unresolved := MergeVerification(findings, []int{0, 1, 2}, []review.Finding{verified, refuted})
	if refutedCount != 1 || unresolved != 1 {
		t.Fatalf("refuted=%d unresolved=%d", refutedCount, unresolved)
	}
	if updated[0].VerificationStatus != review.VerificationStatusVerified || !strings.Contains(updated[0].Evidence, "verifier confirmed the defect") {
		t.Fatalf("verified finding = %+v", updated[0])
	}
	if updated[1].VerificationStatus != review.VerificationStatusRefuted {
		t.Fatalf("refuted finding = %+v", updated[1])
	}
	if updated[2].VerificationStatus != review.VerificationStatusUnverified {
		t.Fatalf("missing decision = %+v", updated[2])
	}
	if updated[3].VerificationStatus != review.VerificationStatusDeterministic {
		t.Fatalf("non-target finding changed: %+v", updated[3])
	}
	filtered := FilterRefuted(updated)
	if len(filtered) != 3 {
		t.Fatalf("filtered length = %d, want 3", len(filtered))
	}
	for _, finding := range filtered {
		if finding.VerificationStatus == review.VerificationStatusRefuted {
			t.Fatalf("filter kept refuted finding: %+v", finding)
		}
	}

	// An uncertain verifier decision preserves the concern with its status.
	uncertain := fullFinding("a.go", 4, "missing verifier decision")
	uncertain.VerificationStatus = review.VerificationStatusUncertain
	updated, _, unresolved = MergeVerification(findings, []int{2}, []review.Finding{uncertain})
	if unresolved != 0 || updated[2].VerificationStatus != review.VerificationStatusUncertain {
		t.Fatalf("uncertain merge updated=%+v unresolved=%d", updated[2], unresolved)
	}

	// Invalid verifier statuses never confirm a finding.
	invalid := fullFinding("a.go", 2, "verified issue")
	invalid.VerificationStatus = review.VerificationStatus("approved")
	updated, _, unresolved = MergeVerification(findings, []int{0}, []review.Finding{invalid})
	if unresolved != 1 || updated[0].VerificationStatus != review.VerificationStatusUnverified {
		t.Fatalf("invalid status merge updated=%+v unresolved=%d", updated[0], unresolved)
	}
}

func TestMergeVerificationRequiresVerifierEvidenceAndConfidence(t *testing.T) {
	candidate := fullFinding("a.go", 2, "candidate issue")
	noEvidence := fullFinding("a.go", 2, "candidate issue")
	noEvidence.VerificationStatus = review.VerificationStatusVerified
	noEvidence.Evidence = ""
	lowConfidence := fullFinding("a.go", 2, "candidate issue")
	lowConfidence.VerificationStatus = review.VerificationStatusVerified
	lowConfidence.Evidence = "verified without confidence"
	lowConfidence.Confidence = ""
	refutedNoEvidence := fullFinding("a.go", 2, "candidate issue")
	refutedNoEvidence.VerificationStatus = review.VerificationStatusRefuted
	refutedNoEvidence.Evidence = ""

	for _, tc := range []struct {
		name   string
		output review.Finding
	}{
		{"verified without verifier evidence", noEvidence},
		{"verified without verifier confidence", lowConfidence},
		{"refuted without counterevidence", refutedNoEvidence},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated, refuted, unresolved := MergeVerification([]review.Finding{candidate}, []int{0}, []review.Finding{tc.output})
			if refuted != 0 || unresolved != 1 || updated[0].VerificationStatus != review.VerificationStatusUnverified {
				t.Fatalf("updated=%+v refuted=%d unresolved=%d", updated[0], refuted, unresolved)
			}
		})
	}
}

func TestCandidateSelectionCapAndJSON(t *testing.T) {
	findings := make([]review.Finding, 0, MaxVerificationCandidates+2)
	for i := 0; i < MaxVerificationCandidates+1; i++ {
		findings = append(findings, fullFinding("a.go", i+1, "significant issue"))
	}
	findings = append(findings, func() review.Finding {
		f := fullFinding("a.go", 99, "low issue")
		f.Severity = review.SeverityLow
		return f
	}())
	targets, overflow := CandidateIndices(findings)
	if len(targets) != MaxVerificationCandidates || len(overflow) != 1 || overflow[0] != MaxVerificationCandidates {
		t.Fatalf("targets=%d overflow=%v", len(targets), overflow)
	}
	payload, err := CandidatesJSON(findings, targets[:2])
	if err != nil {
		t.Fatal(err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatalf("candidate JSON invalid: %v\n%s", err, payload)
	}
	if len(decoded) != 2 || decoded[0]["index"].(float64) != 0 || decoded[0]["candidate_id"] != "candidate-0" ||
		decoded[0]["verification_status"] != "candidate" {
		t.Fatalf("candidate JSON = %s", payload)
	}
}

func TestDeterministicValidateHugeLineRangeDoesNotHang(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	inScope := fullFinding("internal/widget/widget.go", 2, "huge but in-scope range")
	inScope.Location.EndLine = maxInt
	findings, limitations := DeterministicValidate([]review.Finding{inScope}, diffMaterial())
	if len(limitations) != 0 || findings[0].VerificationStatus != review.VerificationStatusDeterministic {
		t.Fatalf("in-scope huge range findings=%+v limitations=%v", findings, limitations)
	}
	outOfScope := fullFinding("internal/widget/widget.go", 99, "huge out-of-scope range")
	outOfScope.Location.EndLine = maxInt
	findings, limitations = DeterministicValidate([]review.Finding{outOfScope}, diffMaterial())
	if findings[0].VerificationStatus != review.VerificationStatusUnverified || len(limitations) != 1 ||
		!strings.Contains(limitations[0], "not in the changed lines") {
		t.Fatalf("out-of-scope huge range findings=%+v limitations=%v", findings, limitations)
	}
}

func TestVerificationIdentityMatchingRequiresUniqueIdentity(t *testing.T) {
	t.Run("explicit candidate ids match reordered and dropped outputs", func(t *testing.T) {
		findings := []review.Finding{
			fullFinding("a.go", 2, "nil map write in handler"),
			fullFinding("a.go", 2, "secret leaked in error log"),
			fullFinding("a.go", 2, "resource leak on error path"),
		}
		verifiedA := fullFinding("a.go", 2, "nil map write in handler")
		verifiedA.CandidateID = "candidate-0"
		verifiedA.VerificationStatus = review.VerificationStatusVerified
		verifiedA.Evidence = "verifier confirmed candidate 0"
		refutedC := fullFinding("a.go", 2, "resource leak on error path")
		refutedC.CandidateID = "candidate-2"
		refutedC.VerificationStatus = review.VerificationStatusRefuted
		refutedC.Evidence = "close happens in defer for candidate 2"
		updated, refuted, unresolved := MergeVerification(findings, []int{0, 1, 2}, []review.Finding{refutedC, verifiedA})
		if refuted != 1 || unresolved != 1 {
			t.Fatalf("refuted=%d unresolved=%d", refuted, unresolved)
		}
		if updated[0].VerificationStatus != review.VerificationStatusVerified || updated[0].CandidateID != "" {
			t.Fatalf("candidate 0 = %+v", updated[0])
		}
		if updated[1].VerificationStatus != review.VerificationStatusUnverified {
			t.Fatalf("dropped candidate 1 = %+v", updated[1])
		}
		if updated[2].VerificationStatus != review.VerificationStatusRefuted {
			t.Fatalf("candidate 2 = %+v", updated[2])
		}
	})

	t.Run("reordered outputs without ids match distinct descriptions uniquely", func(t *testing.T) {
		findings := []review.Finding{
			fullFinding("a.go", 2, "nil map write in handler"),
			fullFinding("a.go", 2, "secret leaked in error log"),
		}
		secretRefuted := fullFinding("a.go", 2, "secret leaked in error log")
		secretRefuted.VerificationStatus = review.VerificationStatusRefuted
		secretRefuted.Evidence = "logger redacts secrets"
		mapVerified := fullFinding("a.go", 2, "nil map write in handler")
		mapVerified.VerificationStatus = review.VerificationStatusVerified
		mapVerified.Evidence = "nil map confirmed"
		updated, refuted, unresolved := MergeVerification(findings, []int{0, 1}, []review.Finding{secretRefuted, mapVerified})
		if refuted != 1 || unresolved != 0 {
			t.Fatalf("refuted=%d unresolved=%d", refuted, unresolved)
		}
		if updated[0].VerificationStatus != review.VerificationStatusVerified {
			t.Fatalf("candidate 0 = %+v", updated[0])
		}
		if updated[1].VerificationStatus != review.VerificationStatusRefuted {
			t.Fatalf("candidate 1 = %+v", updated[1])
		}
	})

	t.Run("overlapping ambiguous outputs stay unverified", func(t *testing.T) {
		findings := []review.Finding{
			fullFinding("a.go", 2, "nil map write in handler"),
			fullFinding("a.go", 2, "nil map write in handler path"),
		}
		ambiguous := fullFinding("a.go", 2, "nil map write in handler")
		ambiguous.VerificationStatus = review.VerificationStatusRefuted
		ambiguous.Evidence = "counterevidence that could belong to either candidate"
		updated, refuted, unresolved := MergeVerification(findings, []int{0, 1}, []review.Finding{ambiguous})
		if refuted != 0 || unresolved != 2 {
			t.Fatalf("ambiguous match refuted=%d unresolved=%d", refuted, unresolved)
		}
		for i, finding := range updated {
			if finding.VerificationStatus != review.VerificationStatusUnverified {
				t.Fatalf("candidate %d = %+v", i, finding)
			}
		}
	})

	t.Run("unknown or duplicate candidate ids never fall back", func(t *testing.T) {
		findings := []review.Finding{fullFinding("a.go", 2, "nil map write in handler")}
		wrongID := fullFinding("a.go", 2, "nil map write in handler")
		wrongID.CandidateID = "candidate-99"
		wrongID.VerificationStatus = review.VerificationStatusRefuted
		wrongID.Evidence = "belongs to another candidate"
		updated, refuted, unresolved := MergeVerification(findings, []int{0}, []review.Finding{wrongID})
		if refuted != 0 || unresolved != 1 || updated[0].VerificationStatus != review.VerificationStatusUnverified {
			t.Fatalf("wrong id refuted=%d unresolved=%d finding=%+v", refuted, unresolved, updated[0])
		}
		duplicateA := fullFinding("a.go", 2, "nil map write in handler")
		duplicateA.CandidateID = "candidate-0"
		duplicateA.VerificationStatus = review.VerificationStatusVerified
		duplicateA.Evidence = "duplicate a"
		duplicateB := duplicateA
		duplicateB.VerificationStatus = review.VerificationStatusRefuted
		duplicateB.Evidence = "duplicate b"
		updated, refuted, unresolved = MergeVerification(findings, []int{0}, []review.Finding{duplicateA, duplicateB})
		if refuted != 0 || unresolved != 1 || updated[0].VerificationStatus != review.VerificationStatusUnverified {
			t.Fatalf("duplicate id refuted=%d unresolved=%d finding=%+v", refuted, unresolved, updated[0])
		}
	})

	t.Run("no positional fallback across paths", func(t *testing.T) {
		findings := []review.Finding{fullFinding("a.go", 2, "nil map write in handler")}
		wrongPlace := fullFinding("b.go", 2, "nil map write in handler")
		wrongPlace.VerificationStatus = review.VerificationStatusRefuted
		wrongPlace.Evidence = "wrong path counterevidence"
		updated, refuted, unresolved := MergeVerification(findings, []int{0}, []review.Finding{wrongPlace})
		if refuted != 0 || unresolved != 1 || updated[0].VerificationStatus != review.VerificationStatusUnverified {
			t.Fatalf("wrong place refuted=%d unresolved=%d finding=%+v", refuted, unresolved, updated[0])
		}
	})
}

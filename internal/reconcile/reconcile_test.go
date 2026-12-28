package reconcile

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aresowj/minao/internal/review"
)

func fixedNow(step int) func() time.Time {
	base := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	return func() time.Time { return base.Add(time.Duration(step) * time.Minute) }
}

func testFinding(path string, line int, severity review.Severity, description string) review.Finding {
	return review.Finding{
		Severity:       severity,
		Location:       review.Location{Path: path, StartLine: line, EndLine: line + 1},
		Description:    description,
		Recommendation: "Fix " + description,
	}
}

func completed(findings ...review.Finding) review.ReviewResult {
	return review.ReviewResult{
		Status:             review.StatusCompleted,
		Verdict:            review.VerdictChangesRequested,
		Findings:           findings,
		StructuredFindings: true,
		Attempts:           []review.Attempt{{Status: review.StatusCompleted, Verdict: review.VerdictChangesRequested}},
	}
}

func testScope() Scope {
	return Scope{Repository: "/home/tester/private-repo", Kind: ScopeKindLocal, Name: "changes"}
}

func reconcile(t *testing.T, prior State, scope Scope, now func() time.Time, obs Observation) Outcome {
	t.Helper()
	outcome, err := (Reconciler{Now: now}).Reconcile(prior, scope, obs)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return outcome
}

func TestFingerprintStableAcrossLinesSeverityAndDeduplicates(t *testing.T) {
	a := testFinding("src/a.go", 10, review.SeverityHigh, "Missing timeout in request loop.")
	b := testFinding("src/a.go", 42, review.SeverityLow, "missing timeout in request loop")
	c := testFinding("src/b.go", 10, review.SeverityHigh, "Missing timeout in request loop.")
	if Fingerprint(a) != Fingerprint(b) {
		t.Fatalf("fingerprint changed across line/severity: %s != %s", Fingerprint(a), Fingerprint(b))
	}
	if Fingerprint(a) == Fingerprint(c) {
		t.Fatal("different paths must not share identity")
	}
	if !validFindingID(Fingerprint(a)) {
		t.Fatalf("unexpected id format %q", Fingerprint(a))
	}
	dup1 := testFinding("src/a.go", 10, review.SeverityMedium, "Missing timeout in request loop.")
	dup2 := testFinding("src/a.go", 12, review.SeverityHigh, "Missing timeout in request loop")
	scope := testScope()
	outcome := reconcile(t, State{}, scope, fixedNow(0), Observation{Result: completed(dup1, dup2), Target: "tree-1"})
	if len(outcome.State.Records) != 1 || len(outcome.Result.Findings) != 1 {
		t.Fatalf("dedupe records=%d findings=%d", len(outcome.State.Records), len(outcome.Result.Findings))
	}
	got := outcome.State.Records[0]
	if got.Status != StatusNew || got.Finding.Severity != review.SeverityHigh {
		t.Fatalf("merged record = %+v", got)
	}
	if outcome.Result.Findings[0].ID != got.ID || outcome.Result.Findings[0].State != string(StatusNew) {
		t.Fatalf("result metadata = %+v", outcome.Result.Findings[0])
	}
}

func TestReconcileLifecycleConfirmedAddressedVerifiedReopened(t *testing.T) {
	scope := testScope()
	finding := testFinding("src/a.go", 10, review.SeverityHigh, "Unchecked nil response.")

	// First observation -> new.
	first := reconcile(t, State{}, scope, fixedNow(0), Observation{Result: completed(finding), Target: "tree-1"})
	record := first.State.Records[0]
	if record.Status != StatusNew {
		t.Fatalf("first state = %s", record.Status)
	}
	if !first.Report.Findings[0].Blocking || first.Report.Counts.Blockers != 1 {
		t.Fatalf("new finding not blocking: %+v", first.Report)
	}

	// Same finding at a shifted line, same target -> confirmed.
	moved := finding
	moved.Location.StartLine = 30
	moved.Location.EndLine = 31
	second := reconcile(t, first.State, scope, fixedNow(1), Observation{Result: completed(moved), Target: "tree-1"})
	if got := second.State.Records[0]; got.Status != StatusConfirmed || got.ID != record.ID {
		t.Fatalf("second state = %+v", got)
	}

	// Full review of a newer target without the finding -> addressed.
	third := reconcile(t, second.State, scope, fixedNow(2), Observation{Result: completed(), Target: "tree-2"})
	if got := third.State.Records[0]; got.Status != StatusAddressed {
		t.Fatalf("third state = %s", got.Status)
	}
	if len(third.Result.Findings) != 0 {
		t.Fatalf("addressed finding leaked into current findings: %+v", third.Result.Findings)
	}

	// Another newer target with still no finding -> verified.
	fourth := reconcile(t, third.State, scope, fixedNow(3), Observation{Result: completed(), Target: "tree-3"})
	if got := fourth.State.Records[0]; got.Status != StatusVerified {
		t.Fatalf("fourth state = %s", got.Status)
	}

	// Finding returns -> reopened.
	fifth := reconcile(t, fourth.State, scope, fixedNow(4), Observation{Result: completed(finding), Target: "tree-4"})
	if got := fifth.State.Records[0]; got.Status != StatusReopened || got.ID != record.ID {
		t.Fatalf("fifth state = %+v", got)
	}
}

func TestReconcilePreservesUnresolvedBlockersWithoutStructuredEvidence(t *testing.T) {
	scope := testScope()
	finding := testFinding("src/a.go", 10, review.SeverityHigh, "Missing timeout in client call.")
	first := reconcile(t, State{}, scope, fixedNow(0), Observation{Result: completed(finding), Target: "tree-1"})

	// Plain Markdown result: no structured findings. It must not mark fixed.
	plain := review.ReviewResult{
		Status:   review.StatusCompleted,
		Verdict:  review.VerdictPass,
		Markdown: "Looks fine.\n\nReview verdict: APPROVE\n",
		Attempts: []review.Attempt{{Status: review.StatusCompleted, Verdict: review.VerdictPass}},
	}
	second := reconcile(t, first.State, scope, fixedNow(1), Observation{Result: plain, Target: "tree-2"})
	if got := second.State.Records[0]; got.Status != StatusNew {
		t.Fatalf("plain prose changed state to %s", got.Status)
	}
	if len(second.Result.Findings) != 1 || second.Result.Findings[0].ID != first.State.Records[0].ID {
		t.Fatalf("blocker not preserved: %+v", second.Result.Findings)
	}
	if second.Result.Verdict == review.VerdictPass {
		t.Fatal("preserved blocker must prevent approval")
	}
	if !strings.Contains(strings.Join(second.Result.Limitations, " "), "structured findings") {
		t.Fatalf("missing limitation: %v", second.Result.Limitations)
	}

	// Incremental structured review without evidence/update must also preserve.
	incremental := reconcile(t, second.State, scope, fixedNow(2), Observation{Result: completed(), Target: "tree-3", Incremental: true})
	if got := incremental.State.Records[0]; got.Status != StatusNew {
		t.Fatalf("incremental absence changed state to %s", got.Status)
	}
	if len(incremental.Result.Findings) != 1 {
		t.Fatalf("incremental absence dropped blocker: %+v", incremental.Result.Findings)
	}

	// Unchanged target full review absence is suspicious and preserved as unresolved.
	unchanged := reconcile(t, first.State, scope, fixedNow(3), Observation{Result: completed(), Target: "tree-1"})
	if unchanged.State.Records[0].Status != StatusNew || len(unchanged.Result.Findings) != 1 {
		t.Fatalf("unchanged-target absence closed finding: %+v findings=%+v", unchanged.State.Records, unchanged.Result.Findings)
	}
}

func TestReconcileExplicitUpdatesAndAttemptedFix(t *testing.T) {
	scope := testScope()
	finding := testFinding("src/a.go", 10, review.SeverityHigh, "Widget is never closed.")
	first := reconcile(t, State{}, scope, fixedNow(0), Observation{Result: completed(finding), Target: "tree-1"})
	id := first.State.Records[0].ID

	// Model addresses it on a changed target, then verifies on an attempted fix.
	addressedResult := completed()
	addressedResult.FindingUpdates = []review.FindingUpdate{{ID: id, Status: string(StatusAddressed), Evidence: "checks now close widget"}}
	second := reconcile(t, first.State, scope, fixedNow(1), Observation{Result: addressedResult, Target: "tree-2"})
	if got := second.State.Records[0]; got.Status != StatusAddressed {
		t.Fatalf("addressed state = %s", got.Status)
	}
	verifiedResult := completed()
	verifiedResult.FindingUpdates = []review.FindingUpdate{{ID: id, Status: string(StatusVerified)}}
	third := reconcile(t, second.State, scope, fixedNow(2), Observation{Result: verifiedResult, Target: "tree-2"})
	if got := third.State.Records[0]; got.Status != StatusVerified {
		t.Fatalf("verified state = %s", got.Status)
	}
	// Unknown IDs are ignored and reported as a limitation, never create records.
	unknown := completed()
	unknown.FindingUpdates = []review.FindingUpdate{{ID: "f-0000000000000000", Status: string(StatusVerified)}}
	fourth := reconcile(t, third.State, scope, fixedNow(3), Observation{Result: unknown, Target: "tree-3"})
	if len(fourth.State.Records) != 1 {
		t.Fatalf("unknown update created record: %+v", fourth.State.Records)
	}
	if !strings.Contains(strings.Join(fourth.Report.Limitations, " "), "unknown id") {
		t.Fatalf("missing limitation: %v", fourth.Report.Limitations)
	}
}

func TestFeedbackSuppressesBlockingAndIsExplicitOnly(t *testing.T) {
	scope := testScope()
	finding := testFinding("src/a.go", 10, review.SeverityHigh, "User-controlled redirect is intentional.")
	first := reconcile(t, State{}, scope, fixedNow(0), Observation{Result: completed(finding), Target: "tree-1"})
	id := first.State.Records[0].ID
	fed, err := SetFeedback(scope, first.State, id, FeedbackAcceptedRisk, "Tracked in SEC-42", false, fixedNow(1)())
	if err != nil {
		t.Fatal(err)
	}
	if fed.Records[0].Feedback == nil || fed.Records[0].Feedback.Kind != FeedbackAcceptedRisk {
		t.Fatalf("feedback = %+v", fed.Records[0].Feedback)
	}
	second := reconcile(t, fed, scope, fixedNow(2), Observation{Result: completed(finding), Target: "tree-1"})
	if second.State.Records[0].Feedback == nil {
		t.Fatal("feedback was lost on reconcile")
	}
	if second.Report.Counts.Blockers != 0 || second.Report.Counts.Suppressed != 1 {
		t.Fatalf("counts = %+v", second.Report.Counts)
	}
	if second.Result.Verdict != review.VerdictComment {
		t.Fatalf("suppressed finding verdict = %s", second.Result.Verdict)
	}
	if second.Result.Findings[0].Feedback != string(FeedbackAcceptedRisk) {
		t.Fatalf("result feedback = %+v", second.Result.Findings[0])
	}
	cleared, err := SetFeedback(scope, fed, id, "", "", true, fixedNow(3)())
	if err != nil || cleared.Records[0].Feedback != nil {
		t.Fatalf("clear feedback = %+v err=%v", cleared.Records, err)
	}
	if _, err := SetFeedback(scope, fed, "f-0000000000000000", FeedbackFalsePositive, "", false, fixedNow(4)()); err == nil {
		t.Fatal("unknown id feedback should fail")
	}
}

func TestTransferSafeRelativeDedupAndPreservesDestinationFeedback(t *testing.T) {
	srcScope := Scope{Repository: "/repo", Kind: ScopeKindLocal, Name: "changes"}
	dstScope := Scope{Repository: "owner/name", Kind: ScopeKindPR, Name: "42"}
	okFinding := testFinding("src/a.go", 10, review.SeverityHigh, "Missing auth check.")
	first := reconcile(t, State{}, srcScope, fixedNow(0), Observation{Result: completed(okFinding), Target: "t1"})
	// Add unsafe records directly only for transfer safety test; make valid sealed state.
	dst := NewState(dstScope)
	dst.Target = "head"
	dst.UpdatedAt = nowString(fixedNow(1)())
	if err := dst.Seal(); err != nil {
		t.Fatal(err)
	}

	merged, report, err := MergeTransfer(dst, first.State, dstScope, fixedNow(1)(), false)
	if err != nil {
		t.Fatal(err)
	}
	if report.Imported != 1 || len(merged.Records) != 1 || merged.Records[0].Origin != "local_transfer" {
		t.Fatalf("transfer = %+v report=%+v", merged.Records, report)
	}
	if merged.Records[0].LastTarget != "" {
		t.Fatalf("transferred finding should remain unverified until PR review: %+v", merged.Records[0])
	}
	// Give destination record explicit false-positive feedback; second transfer must dedup and keep it.
	id := merged.Records[0].ID
	withFeedback, err := SetFeedback(dstScope, merged, id, FeedbackFalsePositive, "Generated code", false, fixedNow(2)())
	if err != nil {
		t.Fatal(err)
	}
	again, report2, err := MergeTransfer(withFeedback, first.State, dstScope, fixedNow(3)(), false)
	if err != nil {
		t.Fatal(err)
	}
	if report2.Deduplicated != 1 || len(again.Records) != 1 {
		t.Fatalf("dedup report=%+v records=%d", report2, len(again.Records))
	}
	if again.Records[0].Feedback == nil || again.Records[0].Feedback.Kind != FeedbackFalsePositive {
		t.Fatalf("destination feedback overwritten: %+v", again.Records[0].Feedback)
	}
	// Unsafe path is skipped.
	if safeRepositoryPath("/etc/passwd") || safeRepositoryPath("../x") || safeRepositoryPath("C:/tmp/x") {
		t.Fatal("unsafe path accepted")
	}
	if !safeRepositoryPath("src/a.go") {
		t.Fatal("safe relative path rejected")
	}
}

func TestStoreIsolationPrivacyPermissionsBoundsAndCorruption(t *testing.T) {
	root := t.TempDir()
	scopeA := Scope{Repository: "/home/tester/private-org/secret-repo", Kind: ScopeKindLocal, Name: "changes"}
	scopeB := Scope{Repository: "/home/tester/private-org/secret-repo", Kind: ScopeKindLocal, Name: "staged"}
	storeA, err := NewStore(root, scopeA)
	if err != nil {
		t.Fatal(err)
	}
	storeB, err := NewStore(root, scopeB)
	if err != nil {
		t.Fatal(err)
	}
	if storeA.Path() == storeB.Path() {
		t.Fatal("scopes must use isolated state files")
	}
	for _, leaked := range []string{"secret-repo", "private-org", "tester"} {
		if strings.Contains(storeA.Path(), leaked) {
			t.Fatalf("state path leaks %q: %s", leaked, storeA.Path())
		}
	}
	finding := testFinding("src/a.go", 10, review.SeverityHigh, "Leaked token sk-abcdefgh1234567890 in log.")
	finding.Description = "Leaked token sk-abcdefgh1234567890 in log."
	outcome := reconcile(t, State{}, scopeA, fixedNow(0), Observation{Result: completed(finding), Target: "t1"})
	if err := storeA.Save(outcome.State); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(storeA.Path())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("state permissions = %o, want private", info.Mode().Perm())
		}
		dirInfo, err := os.Stat(filepath.Dir(storeA.Path()))
		if err != nil || dirInfo.Mode().Perm()&0o077 != 0 {
			t.Fatalf("state dir permissions = %v err=%v", dirInfo.Mode().Perm(), err)
		}
	}
	raw, _ := os.ReadFile(storeA.Path())
	if strings.Contains(string(raw), "sk-abcdefgh1234567890") {
		t.Fatal("state stored unredacted credential-shaped text")
	}
	if strings.Contains(string(raw), "/home/tester") {
		t.Fatal("state stored raw repository path")
	}
	loaded, exists, err := storeA.Load()
	if err != nil || !exists || len(loaded.Records) != 1 {
		t.Fatalf("Load = %+v exists=%v err=%v", loaded, exists, err)
	}
	if _, exists, err := storeB.Load(); err != nil || exists {
		t.Fatalf("other scope Load exists=%v err=%v", exists, err)
	}
	// Tamper state and verify rejection.
	tampered := strings.Replace(string(raw), `"status": "new"`, `"status": "verified"`, 1)
	if err := os.WriteFile(storeA.Path(), []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := storeA.Load(); err == nil {
		t.Fatal("tampered state was accepted")
	}
	// Symlink state is rejected.
	storeSym, _ := NewStore(t.TempDir(), scopeA)
	if err := os.MkdirAll(filepath.Dir(storeSym.Path()), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target.json")
	_ = os.WriteFile(target, raw, 0o600)
	if err := os.Symlink(target, storeSym.Path()); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, _, err := storeSym.Load(); err == nil {
		t.Fatal("symlink state was accepted")
	}
}

func TestStoreBoundsDropVerifiedBeforeActive(t *testing.T) {
	root := t.TempDir()
	scope := Scope{Repository: "/repo", Kind: ScopeKindLocal, Name: "changes"}
	store, _ := NewStore(root, scope)
	findings := []review.Finding{
		testFinding("src/a.go", 1, review.SeverityHigh, "Unchecked nil pointer dereference in parser."),
		testFinding("src/b.go", 2, review.SeverityHigh, "SQL query interpolates user identifier directly."),
		testFinding("src/c.go", 3, review.SeverityHigh, "File handle never closed on error path."),
		testFinding("src/d.go", 4, review.SeverityHigh, "Race condition mutating shared cache map."),
		testFinding("src/e.go", 5, review.SeverityHigh, "Redirect target allows arbitrary origin leak."),
	}
	outcome := reconcile(t, State{}, scope, fixedNow(0), Observation{Result: completed(findings...), Target: "t1"})
	// Mark one record verified and one addressed manually via updates.
	verifiedID := outcome.State.Records[0].ID
	result := completed()
	result.FindingUpdates = []review.FindingUpdate{{ID: verifiedID, Status: string(StatusVerified)}}
	// target must differ or prior addressed; first mark addressed.
	step1 := outcome.State
	step1Result := completed()
	step1Result.FindingUpdates = []review.FindingUpdate{{ID: verifiedID, Status: string(StatusAddressed)}}
	o2 := reconcile(t, step1, scope, fixedNow(1), Observation{Result: step1Result, Target: "t2"})
	o3 := reconcile(t, o2.State, scope, fixedNow(2), Observation{Result: result, Target: "t2"})
	if err := store.Save(o3.State); err != nil {
		t.Fatal(err)
	}
	loaded, _, err := store.Load()
	if err != nil || len(loaded.Records) != 5 {
		t.Fatalf("save/load = %d err=%v", len(loaded.Records), err)
	}
	// Corrupt oversized file is rejected before decode.
	big := make([]byte, MaxStateBytes+1)
	if err := os.WriteFile(store.Path(), big, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Load(); err == nil {
		t.Fatal("oversized state accepted")
	}
}

func TestCheckpointRoundTripScopeBoundAndSanitized(t *testing.T) {
	scope := Scope{Repository: "owner/name", Kind: ScopeKindPR, Name: "42"}
	finding := testFinding("src/a.go", 10, review.SeverityHigh, "Missing check.")
	first := reconcile(t, State{}, scope, fixedNow(0), Observation{Result: completed(finding), Target: "head1"})
	id := first.State.Records[0].ID
	withFeedback, err := SetFeedback(scope, first.State, id, FeedbackAcceptedRisk, "private note do not publish", false, fixedNow(1)())
	if err != nil {
		t.Fatal(err)
	}
	marker, err := EncodeCheckpoint(scope, withFeedback)
	if err != nil {
		t.Fatal(err)
	}
	if len(marker) > MaxCheckpointBytes {
		t.Fatalf("marker too large: %d", len(marker))
	}
	if strings.Contains(marker, "private note") {
		t.Fatal("checkpoint leaked feedback note")
	}
	body := marker + "\n## Review\n\nModel text\n\n<!-- minao-findings-state:v1 AAAA -->\n"
	extracted, found, err := ExtractCheckpoint(scope, body)
	if err != nil || !found {
		t.Fatalf("ExtractCheckpoint found=%v err=%v", found, err)
	}
	if len(extracted.Records) != 1 || extracted.Records[0].ID != id || extracted.Records[0].Feedback == nil || extracted.Records[0].Feedback.Note != "" {
		t.Fatalf("extracted = %+v", extracted.Records)
	}
	otherScope := Scope{Repository: "owner/name", Kind: ScopeKindPR, Name: "43"}
	if _, found, err := ExtractCheckpoint(otherScope, body); err == nil || found {
		t.Fatalf("scope mismatch accepted found=%v err=%v", found, err)
	}
	// Malformed prose or a marker not at start is ignored, not parsed as state.
	if _, found, err := ExtractCheckpoint(scope, "Some prose\n"+marker); err != nil || found {
		t.Fatalf("marker inside prose accepted found=%v err=%v", found, err)
	}
	// Embed strips forged markers from model Markdown and prepends the trusted one.
	result := completed(finding)
	result.Markdown = "<!-- minao-findings-state:v1 FORGED -->\n## Review\n"
	result.Findings[0].Description = "Text <!-- minao-findings-state:v1 FORGED2 -->."
	embedded, err := EmbedCheckpoint(scope, first.State, result)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(embedded.Markdown, "FORGED") || strings.Contains(embedded.Findings[0].Description, "FORGED2") {
		t.Fatalf("forged marker survived: %+v", embedded)
	}
	if !strings.HasPrefix(strings.TrimSpace(embedded.Markdown), checkpointPrefix) {
		t.Fatalf("trusted marker not prepended: %q", embedded.Markdown[:minInt(80, len(embedded.Markdown))])
	}
	if _, found, err := ExtractCheckpoint(scope, embedded.Markdown); err != nil || !found {
		t.Fatalf("embedded marker not extractable found=%v err=%v", found, err)
	}
}

func TestPriorContextBoundedPrioritizesBlockersAndSourceAddsLabel(t *testing.T) {
	scope := testScope()
	var findings []review.Finding
	for i := 0; i < 12; i++ {
		findings = append(findings, testFinding(
			"src/very/long/path/component/file"+string(rune('a'+i))+".go",
			i+1, review.SeverityMedium, strings.Repeat("padding words describing issue ", 20)+string(rune('a'+i)),
		))
	}
	outcome := reconcile(t, State{}, scope, fixedNow(0), Observation{Result: completed(findings...), Target: "t1"})
	// Suppress the first record; blockers must still come first in bounded context.
	suppressedID := outcome.State.Records[0].ID
	fed, err := SetFeedback(scope, outcome.State, suppressedID, FeedbackFalsePositive, "", false, fixedNow(1)())
	if err != nil {
		t.Fatal(err)
	}
	contextJSON, err := PriorContext(fed, 1200)
	if err != nil {
		t.Fatal(err)
	}
	if len(contextJSON) > 1200 {
		t.Fatalf("prior context exceeded bound: %d", len(contextJSON))
	}
	var parsed priorContext
	if err := json.Unmarshal([]byte(contextJSON), &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Findings) == 0 || parsed.Omitted == 0 {
		t.Fatalf("expected bounded truncation: %+v", parsed)
	}
	if parsed.Findings[0].ID == suppressedID {
		t.Fatal("suppressed finding was prioritised over blockers")
	}

	source := Source{
		Base:  staticSource{context: review.ReviewContext{Text: []review.LabeledText{{Label: "git:diff", Text: "+x"}}}},
		Prior: fed,
	}
	collected, err := source.Collect(context.Background(), review.ReviewRequest{ID: "r", Subject: "s", Instructions: "i"})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, block := range collected.Text {
		if block.Label == "findings:prior" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing findings:prior block: %+v", collected.Text)
	}
}

type staticSource struct {
	context review.ReviewContext
	err     error
}

func (s staticSource) Collect(context.Context, review.ReviewRequest) (review.ReviewContext, error) {
	return s.context, s.err
}

func TestAdjustVerdictDerivesBlockingFromReconciledState(t *testing.T) {
	scope := testScope()
	finding := testFinding("src/a.go", 10, review.SeverityHigh, "Missing timeout in outbound call.")
	first := reconcile(t, State{}, scope, fixedNow(0), Observation{Result: completed(finding), Target: "tree-1"})
	id := first.State.Records[0].ID

	// A high finding must produce a blocking verdict even if the backend says comment.
	commentResult := completed(finding)
	commentResult.Verdict = review.VerdictComment
	commented := reconcile(t, State{}, scope, fixedNow(1), Observation{Result: commentResult, Target: "tree-1"})
	if commented.Result.Verdict != review.VerdictChangesRequested {
		t.Fatalf("comment backend with high finding verdict = %q", commented.Result.Verdict)
	}

	// Accept risk turns the verdict non-blocking, leaving LastVerdict=comment.
	fed, err := SetFeedback(scope, first.State, id, FeedbackAcceptedRisk, "", false, fixedNow(2)())
	if err != nil {
		t.Fatal(err)
	}
	suppressed := reconcile(t, fed, scope, fixedNow(3), Observation{Result: completed(finding), Target: "tree-1"})
	if suppressed.Result.Verdict != review.VerdictComment || suppressed.State.LastVerdict != string(review.VerdictComment) {
		t.Fatalf("suppressed verdict/state = %q/%q", suppressed.Result.Verdict, suppressed.State.LastVerdict)
	}

	// Clear feedback; an incremental review that cannot re-verify still blocks
	// from state even though prior LastVerdict was comment.
	cleared, err := SetFeedback(scope, suppressed.State, id, "", "", true, fixedNow(4)())
	if err != nil {
		t.Fatal(err)
	}
	incrementalAbsent := completed()
	incrementalAbsent.Verdict = review.VerdictComment
	restored := reconcile(t, cleared, scope, fixedNow(5), Observation{Result: incrementalAbsent, Target: "tree-2", Incremental: true})
	if restored.Result.Verdict != review.VerdictChangesRequested {
		t.Fatalf("restored blocker verdict = %q", restored.Result.Verdict)
	}
	if len(restored.Result.Findings) != 1 || restored.Result.Findings[0].ID != id {
		t.Fatalf("preserved blocker missing: %+v", restored.Result.Findings)
	}
	if restored.Report.Counts.Blockers != 1 {
		t.Fatalf("blocker count = %+v", restored.Report.Counts)
	}

	// A medium finding on a fresh PR ledger with no LastVerdict also blocks.
	prScope := Scope{Repository: "owner/name", Kind: ScopeKindPR, Name: "42"}
	medium := testFinding("src/b.go", 3, review.SeverityMedium, "Unbounded queue growth in worker.")
	reportResult := completed(medium)
	reportResult.Verdict = review.VerdictComment
	prOutcome := reconcile(t, State{}, prScope, fixedNow(6), Observation{Result: reportResult, Target: "head-1"})
	if prOutcome.Result.Verdict != review.VerdictChangesRequested {
		t.Fatalf("medium PR finding verdict = %q", prOutcome.Result.Verdict)
	}
}

func TestTransferredFindingsTransitionOnFirstPRAuthoritativeReview(t *testing.T) {
	localScope := Scope{Repository: "/repo", Kind: ScopeKindLocal, Name: "changes"}
	prScope := Scope{Repository: "owner/name", Kind: ScopeKindPR, Name: "42"}
	finding := testFinding("src/a.go", 10, review.SeverityHigh, "Missing validation before write.")
	local := reconcile(t, State{}, localScope, fixedNow(0), Observation{Result: completed(finding), Target: "local-target"})
	id := local.State.Records[0].ID
	dst := NewState(prScope)
	if err := dst.Seal(); err != nil {
		t.Fatal(err)
	}
	transferred, _, err := MergeTransfer(dst, local.State, prScope, fixedNow(1)(), false)
	if err != nil {
		t.Fatal(err)
	}
	if got := transferred.Records[0]; got.LastTarget != "" || got.Origin != "local_transfer" {
		t.Fatalf("transferred record = %+v", got)
	}

	// Full first PR review omitting the transferred finding moves it to addressed.
	omitted := completed()
	omitted.Verdict = review.VerdictComment
	first := reconcile(t, transferred, prScope, fixedNow(2), Observation{Result: omitted, Target: "head-1"})
	if got := first.State.Records[0]; got.Status != StatusAddressed {
		t.Fatalf("first PR omission state = %s, want addressed", got.Status)
	}
	if len(first.Result.Findings) != 0 {
		t.Fatalf("addressed transferred finding leaked: %+v", first.Result.Findings)
	}

	// Explicit verification on the first PR review is accepted.
	verifiedResult := completed()
	verifiedResult.Verdict = review.VerdictComment
	verifiedResult.FindingUpdates = []review.FindingUpdate{{ID: id, Status: string(StatusVerified), Evidence: "checked current head"}}
	explicit := reconcile(t, transferred, prScope, fixedNow(3), Observation{Result: verifiedResult, Target: "head-1"})
	if got := explicit.State.Records[0]; got.Status != StatusVerified {
		t.Fatalf("explicit first PR verification state = %s, want verified", got.Status)
	}

	// Incremental first PR review cannot close it by omission and still blocks
	// from empty destination LastVerdict.
	incResult := completed()
	incResult.Verdict = review.VerdictComment
	incremental := reconcile(t, transferred, prScope, fixedNow(4), Observation{Result: incResult, Target: "head-1", Incremental: true})
	if got := incremental.State.Records[0]; got.Status != StatusNew {
		t.Fatalf("incremental first PR omission state = %s, want preserved new", got.Status)
	}
	if incremental.Result.Verdict != review.VerdictChangesRequested || len(incremental.Result.Findings) != 1 {
		t.Fatalf("incremental transferred blocker result = %+v", incremental.Result)
	}
}

func TestMergeTransferCumulativeBudgetAcrossSources(t *testing.T) {
	prScope := Scope{Repository: "owner/name", Kind: ScopeKindPR, Name: "7"}
	localA := Scope{Repository: "/repo", Kind: ScopeKindLocal, Name: "changes"}
	localB := Scope{Repository: "/repo", Kind: ScopeKindLocal, Name: "staged"}
	srcA := reconcile(t, State{}, localA, fixedNow(0), Observation{Result: completed(
		testFinding("src/a.go", 1, review.SeverityHigh, "Missing auth check on admin route."),
		testFinding("src/b.go", 2, review.SeverityHigh, "Path traversal in archive extraction."),
		testFinding("src/c.go", 3, review.SeverityHigh, "Secret token written to logs."),
	), Target: "a"})
	srcB := reconcile(t, State{}, localB, fixedNow(0), Observation{Result: completed(
		testFinding("src/d.go", 1, review.SeverityHigh, "Unbounded memory allocation in decoder."),
		testFinding("src/e.go", 2, review.SeverityHigh, "Race condition updating shared counter."),
		testFinding("src/f.go", 3, review.SeverityHigh, "Redirect follows untrusted host."),
	), Target: "b"})
	dst := NewState(prScope)
	if err := dst.Seal(); err != nil {
		t.Fatal(err)
	}
	merged, report1, err := MergeTransferWithBudget(dst, srcA.State, prScope, fixedNow(1)(), false, 2)
	if err != nil {
		t.Fatal(err)
	}
	if report1.Imported != 2 || report1.Skipped != 1 {
		t.Fatalf("first transfer report = %+v", report1)
	}
	merged, report2, err := MergeTransferWithBudget(merged, srcB.State, prScope, fixedNow(2)(), false, 2-report1.Imported)
	if err != nil {
		t.Fatal(err)
	}
	if report2.Imported != 0 || report2.Skipped != 3 || len(merged.Records) != 2 {
		t.Fatalf("second transfer report = %+v records=%d", report2, len(merged.Records))
	}
	if total := report1.Imported + report2.Imported; total > 2 {
		t.Fatalf("cumulative imports = %d, budget 2", total)
	}
}

func TestAdjustVerdictSynchronizesMarkdownVerdict(t *testing.T) {
	scope := testScope()
	finding := testFinding("src/a.go", 10, review.SeverityHigh, "Missing timeout in outbound call.")

	// A backend comment verdict is forced to changes_requested with a blocker;
	// the Markdown verdict line must agree with the reconciled verdict.
	result := completed(finding)
	result.Verdict = review.VerdictComment
	result.Markdown = "## Review\n\nBlocking issue.\n\nReview verdict: COMMENT\n"
	forced := reconcile(t, State{}, scope, fixedNow(0), Observation{Result: result, Target: "tree-1"})
	if forced.Result.Verdict != review.VerdictChangesRequested {
		t.Fatalf("forced verdict = %q", forced.Result.Verdict)
	}
	if !strings.Contains(forced.Result.Markdown, "Review verdict: REQUEST_CHANGES") ||
		strings.Contains(forced.Result.Markdown, "Review verdict: COMMENT") {
		t.Fatalf("forced Markdown verdict not synchronized: %q", forced.Result.Markdown)
	}

	// Accepted risk suppresses the blocker; the model's REQUEST_CHANGES line
	// must be rewritten to the downgraded comment verdict.
	id := forced.State.Records[0].ID
	fed, err := SetFeedback(scope, forced.State, id, FeedbackAcceptedRisk, "", false, fixedNow(1)())
	if err != nil {
		t.Fatal(err)
	}
	downgrade := completed(finding)
	downgrade.Verdict = review.VerdictChangesRequested
	downgrade.Markdown = "## Review\n\nRisk accepted.\n\nReview verdict: REQUEST_CHANGES\n"
	suppressed := reconcile(t, fed, scope, fixedNow(2), Observation{Result: downgrade, Target: "tree-1"})
	if suppressed.Result.Verdict != review.VerdictComment {
		t.Fatalf("downgraded verdict = %q", suppressed.Result.Verdict)
	}
	if !strings.Contains(suppressed.Result.Markdown, "Review verdict: COMMENT") ||
		strings.Contains(suppressed.Result.Markdown, "Review verdict: REQUEST_CHANGES") {
		t.Fatalf("downgraded Markdown verdict not synchronized: %q", suppressed.Result.Markdown)
	}
}

func TestStoreSavePrunesVerifiedAtRecordBoundAndRejectsActiveOverflow(t *testing.T) {
	scope := Scope{Repository: "/repo", Kind: ScopeKindLocal, Name: "changes"}
	store, err := NewStore(t.TempDir(), scope)
	if err != nil {
		t.Fatal(err)
	}
	baseTime := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	state := NewState(scope)
	for i := 0; i <= MaxRecords+5; i++ {
		status := StatusVerified
		if i < 4 {
			status = StatusNew
		}
		state.Records = append(state.Records, Record{
			ID:        fmt.Sprintf("f-%016x", i),
			Finding:   testFinding(fmt.Sprintf("src/file%03d.go", i), 1, review.SeverityMedium, fmt.Sprintf("Issue number %03d needs a fix.", i)),
			Status:    status,
			Origin:    "review",
			UpdatedAt: baseTime.Add(time.Duration(i) * time.Second).Format(time.RFC3339),
		})
	}
	if err := store.Save(state); err != nil {
		t.Fatalf("Save over cap with verified records: %v", err)
	}
	loaded, exists, err := store.Load()
	if err != nil || !exists {
		t.Fatalf("Load exists=%v err=%v", exists, err)
	}
	if len(loaded.Records) != MaxRecords {
		t.Fatalf("loaded records = %d, want %d", len(loaded.Records), MaxRecords)
	}
	active, verified := 0, 0
	seen := make(map[string]bool, len(loaded.Records))
	for _, record := range loaded.Records {
		seen[record.ID] = true
		if record.Status.Active() {
			active++
		}
		if record.Status == StatusVerified {
			verified++
		}
	}
	if active != 4 || verified != MaxRecords-4 {
		t.Fatalf("active=%d verified=%d after pruning", active, verified)
	}
	if seen["f-0000000000000004"] || !seen["f-000000000000000a"] {
		t.Fatalf("oldest verified records were not pruned first: %+v", seen)
	}

	overflow := NewState(scope)
	for i := 0; i <= MaxRecords; i++ {
		overflow.Records = append(overflow.Records, Record{
			ID:        fmt.Sprintf("f-%016x", i),
			Finding:   testFinding(fmt.Sprintf("active/file%03d.go", i), 1, review.SeverityHigh, fmt.Sprintf("Active issue %03d.", i)),
			Status:    StatusNew,
			Origin:    "review",
			UpdatedAt: baseTime.Add(time.Duration(i) * time.Second).Format(time.RFC3339),
		})
	}
	if err := store.Save(overflow); err == nil || !strings.Contains(err.Error(), "record bound") {
		t.Fatalf("Save active overflow error = %v, want record bound failure", err)
	}
	stillLoaded, exists, err := store.Load()
	if err != nil || !exists || len(stillLoaded.Records) != MaxRecords {
		t.Fatalf("failed save overwrote state: exists=%v records=%d err=%v", exists, len(stillLoaded.Records), err)
	}
}

func TestCheckpointEncodingUsesHexPayload(t *testing.T) {
	scope := Scope{Repository: "owner/name", Kind: ScopeKindPR, Name: "42"}
	finding := testFinding("src/a.go", 10, review.SeverityHigh, "Missing authorization check.")
	outcome := reconcile(t, State{}, scope, fixedNow(0), Observation{Result: completed(finding), Target: "head-1"})
	marker, err := EncodeCheckpoint(scope, outcome.State)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(marker, checkpointPrefix) || !strings.HasSuffix(marker, checkpointSuffix) {
		t.Fatalf("unexpected marker framing: %q", marker)
	}
	payload := strings.TrimSuffix(strings.TrimPrefix(marker, checkpointPrefix), checkpointSuffix)
	if payload == "" {
		t.Fatal("empty checkpoint payload")
	}
	for _, r := range payload {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			t.Fatalf("checkpoint payload contains non-hex rune %q: %q", r, payload)
		}
	}
	if _, found, err := ExtractCheckpoint(scope, marker+"\n## Review\n"); err != nil || !found {
		t.Fatalf("hex checkpoint round trip found=%v err=%v", found, err)
	}
}

func TestAdjustVerdictSynchronizesEqualAndPredowngradedMarkdown(t *testing.T) {
	scope := testScope()
	finding := testFinding("src/a.go", 10, review.SeverityHigh, "Missing timeout in outbound call.")

	// The verdict field already equals the reconciled blocker verdict, but the
	// model Markdown disagrees and must still be synchronized.
	equal := completed(finding)
	equal.Verdict = review.VerdictChangesRequested
	equal.Markdown = "## Review\n\nBlocking issue.\n\nReview verdict: COMMENT\n"
	equalOutcome := reconcile(t, State{}, scope, fixedNow(0), Observation{Result: equal, Target: "tree-1"})
	if equalOutcome.Result.Verdict != review.VerdictChangesRequested {
		t.Fatalf("equal verdict = %q", equalOutcome.Result.Verdict)
	}
	if !strings.Contains(equalOutcome.Result.Markdown, "Review verdict: REQUEST_CHANGES") ||
		strings.Contains(equalOutcome.Result.Markdown, "Review verdict: COMMENT") {
		t.Fatalf("equal-verdict Markdown not synchronized: %q", equalOutcome.Result.Markdown)
	}

	// A result already downgraded to comment before reconciliation still needs
	// its Markdown APPROVE line rewritten.
	predowngraded := review.ReviewResult{
		Status:             review.StatusCompleted,
		Verdict:            review.VerdictComment,
		StructuredFindings: true,
		Markdown:           "## Review\n\nApproval was downgraded.\n\nReview verdict: APPROVE\n",
	}
	commentOutcome := reconcile(t, State{}, scope, fixedNow(1), Observation{Result: predowngraded, Target: "tree-2"})
	if commentOutcome.Result.Verdict != review.VerdictComment {
		t.Fatalf("pre-downgraded verdict = %q", commentOutcome.Result.Verdict)
	}
	if !strings.Contains(commentOutcome.Result.Markdown, "Review verdict: COMMENT") ||
		strings.Contains(commentOutcome.Result.Markdown, "Review verdict: APPROVE") {
		t.Fatalf("pre-downgraded Markdown not synchronized: %q", commentOutcome.Result.Markdown)
	}
}

func TestSyncVerdictLinePreservesProseAndFencedBlocks(t *testing.T) {
	scope := testScope()
	finding := testFinding("src/a.go", 10, review.SeverityHigh, "Missing timeout in outbound call.")
	result := completed(finding)
	result.Verdict = review.VerdictChangesRequested
	result.Markdown = strings.Join([]string{
		"## Review",
		"",
		"The CLI checks Review verdict: labels in prose.",
		"",
		"```json",
		`{"markdown":"Review verdict: COMMENT"}`,
		"```",
		"",
		"Review verdict: APPROVE",
		"",
	}, "\n")
	outcome := reconcile(t, State{}, scope, fixedNow(0), Observation{Result: result, Target: "tree-1"})
	md := outcome.Result.Markdown
	for _, preserved := range []string{
		"The CLI checks Review verdict: labels in prose.",
		`{"markdown":"Review verdict: COMMENT"}`,
	} {
		if !strings.Contains(md, preserved) {
			t.Fatalf("preserved content lost %q: %q", preserved, md)
		}
	}
	if !strings.Contains(md, "Review verdict: REQUEST_CHANGES") || strings.Contains(md, "Review verdict: APPROVE") {
		t.Fatalf("standalone verdict not rewritten: %q", md)
	}
	if strings.Count(md, "Review verdict: REQUEST_CHANGES") != 1 {
		t.Fatalf("expected exactly one canonical verdict line: %q", md)
	}

	// With no standalone verdict line, prose and fenced JSON must remain intact
	// and the canonical line is appended.
	noStandalone := review.ReviewResult{
		Status:             review.StatusCompleted,
		Verdict:            review.VerdictComment,
		StructuredFindings: true,
		Markdown: strings.Join([]string{
			"## Review",
			"",
			"```json",
			`{"markdown":"Review verdict: REQUEST_CHANGES"}`,
			"```",
			"",
			"Prose mentions Review verdict: labels.",
			"",
		}, "\n"),
	}
	outcome = reconcile(t, State{}, scope, fixedNow(1), Observation{Result: noStandalone, Target: "tree-2"})
	md = outcome.Result.Markdown
	if !strings.Contains(md, `{"markdown":"Review verdict: REQUEST_CHANGES"}`) ||
		!strings.Contains(md, "Prose mentions Review verdict: labels.") {
		t.Fatalf("fenced or prose content corrupted: %q", md)
	}
	if !strings.HasSuffix(strings.TrimSpace(md), "Review verdict: COMMENT") {
		t.Fatalf("canonical verdict was not appended: %q", md)
	}

	// Conflicting standalone verdict lines collapse to one canonical line.
	conflicting := review.ReviewResult{
		Status:             review.StatusCompleted,
		Verdict:            review.VerdictComment,
		StructuredFindings: true,
		Markdown:           "## Review\n\nReview verdict: APPROVE\nReview verdict: REQUEST_CHANGES\n",
	}
	outcome = reconcile(t, State{}, scope, fixedNow(2), Observation{Result: conflicting, Target: "tree-3"})
	if got := strings.Count(outcome.Result.Markdown, "Review verdict:"); got != 1 ||
		!strings.Contains(outcome.Result.Markdown, "Review verdict: COMMENT") {
		t.Fatalf("conflicting verdict lines not collapsed: %q", outcome.Result.Markdown)
	}
}

func TestCheckpointExtractAcceptsLegacyBase64V1Marker(t *testing.T) {
	scope := Scope{Repository: "owner/name", Kind: ScopeKindPR, Name: "42"}
	finding := testFinding("src/a.go", 10, review.SeverityHigh, "Missing authorization check.")
	outcome := reconcile(t, State{}, scope, fixedNow(0), Observation{Result: completed(finding), Target: "head-1"})
	data, err := json.Marshal(outcome.State)
	if err != nil {
		t.Fatal(err)
	}
	legacy := checkpointPrefix + base64.RawURLEncoding.EncodeToString(data) + checkpointSuffix
	extracted, found, err := ExtractCheckpoint(scope, legacy+"\n## Review\n")
	if err != nil || !found {
		t.Fatalf("legacy base64 v1 checkpoint found=%v err=%v", found, err)
	}
	if len(extracted.Records) != 1 || extracted.Records[0].ID != outcome.State.Records[0].ID {
		t.Fatalf("legacy checkpoint records = %+v", extracted.Records)
	}
}

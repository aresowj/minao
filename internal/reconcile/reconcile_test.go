package reconcile

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aresowj/minao/internal/review"
)

func testFinding(path string, line int, severity review.Severity, description string) review.Finding {
	return review.Finding{
		Severity:       severity,
		Location:       review.Location{Path: path, StartLine: line, EndLine: line},
		Description:    description,
		Recommendation: "Fix " + description,
	}
}

func TestStableIdentityDeduplicatesAndReusesPriorID(t *testing.T) {
	first := testFinding("src/a.go", 10, review.SeverityMedium, "Missing timeout in request loop.")
	shifted := testFinding("src/a.go", 42, review.SeverityHigh, "missing timeout in request loop")
	shifted.Recommendation = "Add a bounded context timeout to the request loop."
	if Fingerprint(first) != Fingerprint(shifted) {
		t.Fatalf("fingerprint changed across line/severity: %s != %s", Fingerprint(first), Fingerprint(shifted))
	}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	records := Deduplicate(nil, []review.Finding{first, shifted}, now)
	if len(records) != 1 {
		t.Fatalf("deduplicated records = %d, want 1", len(records))
	}
	if records[0].ID != Fingerprint(first) || records[0].Finding.Severity != review.SeverityHigh {
		t.Fatalf("merged record = %+v", records[0])
	}
	if records[0].Finding.Recommendation != shifted.Recommendation {
		t.Fatalf("richer recommendation was not retained: %+v", records[0].Finding)
	}

	reworded := testFinding("src/a.go", 30, review.SeverityHigh, "Request loop is missing a timeout.")
	reused := Deduplicate(records, []review.Finding{reworded}, now.Add(time.Minute))
	if len(reused) != 1 || reused[0].ID != records[0].ID {
		t.Fatalf("reworded finding did not reuse stable ID: %+v", reused)
	}

	// Explicit line references inside descriptions do not change identity.
	lineA := testFinding("src/a.go", 10, review.SeverityHigh, "Error at line 100 in parser.")
	lineB := testFinding("src/a.go", 80, review.SeverityHigh, "Error at lines 100-120 in parser.")
	if Fingerprint(lineA) != Fingerprint(lineB) {
		t.Fatalf("line references in description changed fingerprint: %s != %s", Fingerprint(lineA), Fingerprint(lineB))
	}
	pathLineA := testFinding("src/a.go", 10, review.SeverityHigh, "Error at src/a.go:100 in parser.")
	pathLineB := testFinding("src/a.go", 10, review.SeverityHigh, "Error at src/a.go:200 in parser.")
	if Fingerprint(pathLineA) != Fingerprint(pathLineB) {
		t.Fatalf("path line suffix changed fingerprint: %s != %s", Fingerprint(pathLineA), Fingerprint(pathLineB))
	}
	http500 := testFinding("src/a.go", 10, review.SeverityHigh, "Request failed with HTTP 500.")
	http400 := testFinding("src/a.go", 10, review.SeverityHigh, "Request failed with HTTP 400.")
	if Fingerprint(http500) == Fingerprint(http400) {
		t.Fatal("meaningful non-line digits were stripped from fingerprint")
	}
	portA := testFinding("src/a.go", 10, review.SeverityHigh, "Connection to localhost:8080 lacks timeout.")
	portB := testFinding("src/a.go", 10, review.SeverityHigh, "Connection to localhost:9090 lacks timeout.")
	if Fingerprint(portA) == Fingerprint(portB) {
		t.Fatal("host port numbers were stripped from fingerprint")
	}
	dottedA := testFinding("src/a.go", 10, review.SeverityHigh, "Connection to api.example.com:8080 lacks timeout.")
	dottedB := testFinding("src/a.go", 10, review.SeverityHigh, "Connection to api.example.com:9090 lacks timeout.")
	if Fingerprint(dottedA) == Fingerprint(dottedB) {
		t.Fatal("dotted host port numbers were stripped from fingerprint")
	}
	fileA := testFinding("src/a.go", 10, review.SeverityHigh, "Failure at main.go:10.")
	fileB := testFinding("src/a.go", 10, review.SeverityHigh, "Failure at main.go:20.")
	if Fingerprint(fileA) != Fingerprint(fileB) {
		t.Fatal("recognized file extension line suffix was not normalized")
	}
	tldA := testFinding("src/a.go", 10, review.SeverityHigh, "Connection to api.example.sh:8080 lacks timeout.")
	tldB := testFinding("src/a.go", 10, review.SeverityHigh, "Connection to api.example.sh:9090 lacks timeout.")
	if Fingerprint(tldA) == Fingerprint(tldB) {
		t.Fatal("hostname with TLD-overlapping extension had port stripped")
	}
	tldPyA := testFinding("src/a.go", 10, review.SeverityHigh, "Connection to api.py:8080 lacks timeout.")
	tldPyB := testFinding("src/a.go", 10, review.SeverityHigh, "Connection to api.py:9090 lacks timeout.")
	if Fingerprint(tldPyA) == Fingerprint(tldPyB) {
		t.Fatal("single-dot hostname ending in .py had port stripped")
	}
	multiA := testFinding("src/a.go", 10, review.SeverityHigh, "Connection to api.example.go:8080 lacks timeout.")
	multiB := testFinding("src/a.go", 10, review.SeverityHigh, "Connection to api.example.go:9090 lacks timeout.")
	if Fingerprint(multiA) == Fingerprint(multiB) {
		t.Fatal("multi-dot hostname had port stripped")
	}
	timeA := testFinding("src/a.go", 10, review.SeverityHigh, "Timeout observed at 10:30.")
	timeB := testFinding("src/a.go", 10, review.SeverityHigh, "Timeout observed at 10:45.")
	if Fingerprint(timeA) == Fingerprint(timeB) {
		t.Fatal("timestamp digits were stripped from fingerprint")
	}
	levelA := testFinding("src/a.go", 10, review.SeverityHigh, "Log level L2 is emitted twice.")
	levelB := testFinding("src/a.go", 10, review.SeverityHigh, "Log level L3 is emitted twice.")
	if Fingerprint(levelA) == Fingerprint(levelB) {
		t.Fatal("bare L<digits> reference was normalized as a line reference")
	}
}

func TestMergeDuplicateCombinesEffectiveLineRanges(t *testing.T) {
	single := testFinding("src/a.go", 10, review.SeverityHigh, "Missing check.")
	single.Location.EndLine = 0
	earlier := testFinding("src/a.go", 5, review.SeverityMedium, "Missing check.")
	earlier.Location.EndLine = 7
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	records := Deduplicate(nil, []review.Finding{single, earlier}, now)
	if len(records) != 1 || records[0].Finding.Location.StartLine != 5 || records[0].Finding.Location.EndLine != 10 {
		t.Fatalf("merged location = %+v, want 5-10", records[0].Finding.Location)
	}
}

func TestMergePreviousAndUpdateStatePreserveUnresolvedFindings(t *testing.T) {
	scope := Scope{Repository: "/repo", Name: "changes"}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	first := testFinding("src/a.go", 10, review.SeverityHigh, "Missing authorization check.")
	second := testFinding("src/b.go", 20, review.SeverityMedium, "Unbounded worker queue growth.")
	prior := NewState(scope)
	prior.Target = "target-1"
	prior.Findings = Deduplicate(nil, []review.Finding{first, second}, now)

	provided := []review.PreviousFinding{{
		Severity:       review.SeverityHigh,
		Location:       first.Location,
		Description:    first.Description,
		Recommendation: first.Recommendation,
		Status:         review.PreviousFindingAddressed,
		Evidence:       "Authorization check added.",
	}}
	merged := MergePrevious(prior.Findings, provided)
	if len(merged) != 2 {
		t.Fatalf("merged previous findings = %d, want 2", len(merged))
	}
	preserved := false
	for _, finding := range merged {
		if finding.Description == second.Description && finding.Status == review.PreviousFindingUnclear {
			preserved = true
		}
	}
	if !preserved {
		t.Fatalf("unreported prior finding was not preserved as unclear: %+v", merged)
	}

	updated := UpdateState(scope, prior, "target-2", false, nil, merged, now.Add(time.Minute))
	if updated.Target != "target-2" {
		t.Fatalf("target = %q", updated.Target)
	}
	if len(updated.Findings) != 1 || updated.Findings[0].Finding.Description != second.Description {
		t.Fatalf("updated active findings = %+v", updated.Findings)
	}
	// Explicitly addressing the remaining finding clears active state.
	cleared := UpdateState(scope, updated, "target-3", false, nil, []review.PreviousFinding{{
		Severity:       review.SeverityMedium,
		Location:       second.Location,
		Description:    second.Description,
		Recommendation: second.Recommendation,
		Status:         review.PreviousFindingAddressed,
	}}, now.Add(2*time.Minute))
	if len(cleared.Findings) != 0 {
		t.Fatalf("addressed finding remained active: %+v", cleared.Findings)
	}
}

func TestStorePrivateBoundedCorruptionAndList(t *testing.T) {
	root := t.TempDir()
	scope := Scope{Repository: "/home/tester/secret-repo", Name: "changes"}
	other := Scope{Repository: "/home/tester/secret-repo", Name: "staged"}
	store, err := NewStore(root, scope)
	if err != nil {
		t.Fatal(err)
	}
	otherStore, err := NewStore(root, other)
	if err != nil {
		t.Fatal(err)
	}
	if store.Path() == otherStore.Path() {
		t.Fatal("local scopes share a state file")
	}
	for _, leaked := range []string{"secret-repo", "tester"} {
		if strings.Contains(store.Path(), leaked) {
			t.Fatalf("state path leaks %q: %s", leaked, store.Path())
		}
	}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	finding := testFinding("src/a.go", 10, review.SeverityHigh, "Leaked token sk-abcdefgh1234567890 in log.")
	state := NewState(scope)
	state.Target = "target-1"
	state.UpdatedAt = nowString(now)
	state.Findings = Deduplicate(nil, []review.Finding{finding}, now)
	if err := store.Save(state); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("state permissions = %o, want private", info.Mode().Perm())
		}
		dirInfo, err := os.Stat(filepath.Dir(store.Path()))
		if err != nil || dirInfo.Mode().Perm()&0o077 != 0 {
			t.Fatalf("state dir permissions = %v err=%v", dirInfo.Mode().Perm(), err)
		}
	}
	raw, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sk-abcdefgh1234567890") {
		t.Fatal("state stored unredacted credential-shaped text")
	}
	if strings.Contains(string(raw), "/home/tester") {
		t.Fatal("state stored raw repository path")
	}
	loaded, exists, err := store.Load()
	if err != nil || !exists || len(loaded.Findings) != 1 {
		t.Fatalf("Load = %+v exists=%v err=%v", loaded, exists, err)
	}
	if _, exists, err := otherStore.Load(); err != nil || exists {
		t.Fatalf("other scope Load exists=%v err=%v", exists, err)
	}
	listed, err := ListRepository(root, scope.Repository)
	if err != nil || len(listed) != 1 || listed[0].Name != "changes" {
		t.Fatalf("ListRepository = %+v err=%v", listed, err)
	}

	// Overflow fails explicitly and leaves the previous state unchanged.
	overflow := NewState(scope)
	for i := 0; i <= MaxRecords; i++ {
		overflow.Findings = append(overflow.Findings, Record{
			ID:        fmt.Sprintf("f-%016x", i),
			Finding:   testFinding(fmt.Sprintf("src/%03d.go", i), 1, review.SeverityHigh, fmt.Sprintf("Active issue %03d.", i)),
			UpdatedAt: nowString(now),
		})
	}
	if err := store.Save(overflow); err == nil || !strings.Contains(err.Error(), "record bound") {
		t.Fatalf("overflow Save error = %v, want record bound failure", err)
	}
	stillLoaded, exists, err := store.Load()
	if err != nil || !exists || len(stillLoaded.Findings) != 1 {
		t.Fatalf("failed save overwrote state: exists=%v findings=%d err=%v", exists, len(stillLoaded.Findings), err)
	}

	// Corrupt and tampered state is rejected.
	if err := os.WriteFile(store.Path(), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Load(); err == nil {
		t.Fatal("corrupt state was accepted")
	}
	tampered := strings.Replace(string(raw), `"name": "changes"`, `"name": "staged"`, 1)
	if err := os.WriteFile(store.Path(), []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Load(); err == nil {
		t.Fatal("mismatched scope state was accepted")
	}
}

func TestReportForStateSortsBySeverity(t *testing.T) {
	scope := Scope{Repository: "/repo", Name: "changes"}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	state := NewState(scope)
	state.Target = "t1"
	state.Findings = Deduplicate(nil, []review.Finding{
		testFinding("src/low.go", 1, review.SeverityLow, "Low issue."),
		testFinding("src/high.go", 2, review.SeverityHigh, "High issue."),
	}, now)
	report := ReportForState(scope, state)
	if len(report.Findings) != 2 || report.Findings[0].Severity != review.SeverityHigh {
		t.Fatalf("report order = %+v", report.Findings)
	}
	if !strings.Contains(RenderReportMarkdown(report), "src/high.go") {
		t.Fatalf("markdown missing finding: %+v", report)
	}
}

func TestStoreUpdateSerializesConcurrentWriters(t *testing.T) {
	root := t.TempDir()
	scope := Scope{Repository: "/repo", Name: "changes"}
	store, err := NewStore(root, scope)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	findingA := testFinding("src/a.go", 1, review.SeverityHigh, "First concurrent finding.")
	findingB := testFinding("src/b.go", 1, review.SeverityHigh, "Second concurrent finding.")
	update := func(finding review.Finding) error {
		_, err := store.Update(func(current State) (State, error) {
			preserved := MergePrevious(current.Findings, nil)
			return UpdateState(scope, current, "target", false, []review.Finding{finding}, preserved, now), nil
		})
		return err
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, finding := range []review.Finding{findingA, findingB} {
		wg.Add(1)
		go func(f review.Finding) {
			defer wg.Done()
			errs <- update(f)
		}(finding)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Update: %v", err)
		}
	}
	loaded, exists, err := store.Load()
	if err != nil || !exists || len(loaded.Findings) != 2 {
		t.Fatalf("state after concurrent updates = %+v exists=%v err=%v", loaded.Findings, exists, err)
	}
}

func TestStoreAdvisoryLockIgnoresStaleLockFile(t *testing.T) {
	root := t.TempDir()
	scope := Scope{Repository: "/repo", Name: "changes"}
	store, err := NewStore(root, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateDir(store.Root); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateDir(store.repositoryDir()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.lockPath(), []byte("abandoned"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Minute)
	if err := os.Chtimes(store.lockPath(), old, old); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	const writers = 6
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		finding := testFinding(fmt.Sprintf("src/file%d.go", i), 1, review.SeverityHigh, fmt.Sprintf("Recovered finding %d after stale lock.", i))
		wg.Add(1)
		go func(f review.Finding) {
			defer wg.Done()
			_, err := store.Update(func(current State) (State, error) {
				preserved := MergePrevious(current.Findings, nil)
				return UpdateState(scope, current, "target", false, []review.Finding{f}, preserved, now), nil
			})
			errs <- err
		}(finding)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Update with stale lock file: %v", err)
		}
	}
	loaded, exists, err := store.Load()
	if err != nil || !exists || len(loaded.Findings) != writers {
		t.Fatalf("state after stale lock file = %+v exists=%v err=%v", len(loaded.Findings), exists, err)
	}
}
func TestStoreLockContentionFailsBounded(t *testing.T) {
	root := t.TempDir()
	scope := Scope{Repository: "/repo", Name: "changes"}
	store, err := NewStore(root, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateDir(store.Root); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateDir(store.repositoryDir()); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(store.lockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := lockFileExclusive(lock); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unlockFile(lock) }()
	oldTimeout := findingLockTimeout
	findingLockTimeout = 100 * time.Millisecond
	defer func() { findingLockTimeout = oldTimeout }()
	start := time.Now()
	err = store.Save(NewState(scope))
	if err == nil || !strings.Contains(err.Error(), "timed out waiting for finding state lock") {
		t.Fatalf("Save while lock held error = %v, want bounded timeout", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("lock contention waited too long: %v", elapsed)
	}
}

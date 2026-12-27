package review

import (
	"errors"
	"testing"
)

func TestCoverageCompleteDistinguishesExclusionsFromGaps(t *testing.T) {
	if !(Coverage{Selected: 3, Reviewed: 3, Excluded: 2}).Complete() {
		t.Fatal("deliberate exclusions must not make complete coverage fail")
	}
	for _, coverage := range []Coverage{
		{Selected: 3, Reviewed: 2},
		{Selected: 3, Reviewed: 3, Failed: 1},
		{Selected: 3, Reviewed: 2, Truncated: 1},
	} {
		if coverage.Complete() || !coverage.HasGaps() {
			t.Fatalf("coverage %+v must report a gap", coverage)
		}
	}
	if err := (Coverage{Selected: -1}).Validate(); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("negative coverage error = %v", err)
	}
}

func TestIncompleteCoveragePreventsApprovalAndPassValidation(t *testing.T) {
	result := ReviewResult{
		Status:   StatusCompleted,
		Verdict:  VerdictPass,
		Attempts: []Attempt{{Status: StatusCompleted, Verdict: VerdictPass}},
		Coverage: &Coverage{Selected: 2, Reviewed: 1, Truncated: 1},
	}
	if result.Approved() {
		t.Fatal("incomplete coverage must not approve")
	}
	if err := result.Validate(); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("pass with incomplete coverage error = %v", err)
	}
	normalized := result.Normalize()
	if normalized.Verdict != VerdictComment || normalized.Approved() {
		t.Fatalf("normalized = %+v", normalized)
	}
	if normalized.Coverage == nil || normalized.Coverage.Truncated != 1 {
		t.Fatalf("coverage lost in normalize: %+v", normalized.Coverage)
	}
	pass := ReviewResult{
		Status:   StatusCompleted,
		Verdict:  VerdictPass,
		Attempts: []Attempt{{Status: StatusCompleted, Verdict: VerdictPass}},
		Coverage: &Coverage{Selected: 2, Reviewed: 2, Excluded: 1},
	}
	if !pass.Approved() {
		t.Fatal("complete coverage with deliberate exclusion should approve")
	}
	if err := pass.Validate(); err != nil {
		t.Fatalf("complete pass validation = %v", err)
	}
}

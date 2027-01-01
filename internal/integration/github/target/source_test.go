package target

import (
	"strings"
	"testing"

	gitinput "github.com/aresowj/minao/internal/input/git"
	"github.com/aresowj/minao/internal/review"
)

func TestChangesContextCarriesStructuredRenameAndDeletion(t *testing.T) {
	changes := gitinput.ChangeSet{
		Files: []string{"pkg/session.go", "db/migrations/001_init.sql"},
		Changes: []gitinput.Change{
			{Status: "R100", OldPath: "internal/auth/session.go", Path: "pkg/session.go"},
			{Status: "D", Path: "db/migrations/001_init.sql"},
		},
	}
	collected := changesContext(changes)
	if err := collected.Validate(); err != nil {
		t.Fatalf("changesContext invalid: %v", err)
	}
	if len(collected.Changes) != 2 {
		t.Fatalf("changes = %+v", collected.Changes)
	}
	if collected.Changes[0].Status != "R100" || collected.Changes[0].OldPath != "internal/auth/session.go" || collected.Changes[0].Path != "pkg/session.go" {
		t.Fatalf("rename change = %+v", collected.Changes[0])
	}
	if collected.Changes[1].Status != "D" || collected.Changes[1].Path != "db/migrations/001_init.sql" {
		t.Fatalf("deletion change = %+v", collected.Changes[1])
	}
}

func TestChangesContextPreservesChangeTruncationLimitation(t *testing.T) {
	changes := gitinput.ChangeSet{
		Changes: []gitinput.Change{{
			Status: "A",
			Path:   strings.Repeat("x", review.MaxChangedPathBytes+1),
		}},
	}
	collected := changesContext(changes)
	if err := collected.Validate(); err != nil {
		t.Fatalf("changesContext invalid with omitted oversized path: %v", err)
	}
	if len(collected.Changes) != 0 || len(collected.Limitations) != 1 ||
		!strings.Contains(collected.Limitations[0], "invalid or oversized") {
		t.Fatalf("changes context = %+v", collected)
	}
}

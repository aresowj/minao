package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func TestLocalCollectExposesStructuredChangesForRenameAndDelete(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo(t)
	repo.commit(map[string]string{
		"internal/auth/session.go": "package auth\n",
		"db/migrations/001.sql":    "-- init\n",
		"keep.txt":                 "keep\n",
	}, "base")
	if err := os.MkdirAll(filepath.Join(repo.dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	repo.run("mv", "internal/auth/session.go", "pkg/session.go")
	repo.removeFile("db/migrations/001.sql")
	repo.writeFile("keep.txt", "changed\n")

	source, err := NewLocalSource(LocalOptions{RepoDir: repo.dir, Mode: LocalChanges})
	if err != nil {
		t.Fatal(err)
	}
	collected, err := source.Collect(ctx, review.ReviewRequest{})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if err := collected.Validate(); err != nil {
		t.Fatalf("context invalid: %v", err)
	}
	var rename, deleted, modified bool
	for _, change := range collected.Changes {
		switch {
		case change.Path == "pkg/session.go" && change.OldPath == "internal/auth/session.go" && strings.HasPrefix(change.Status, "R"):
			rename = true
		case change.Path == "db/migrations/001.sql" && change.Status == "D":
			deleted = true
		case change.Path == "keep.txt" && change.Status == "M":
			modified = true
		}
	}
	if !rename || !deleted || !modified {
		t.Fatalf("structured changes = %+v (rename=%v delete=%v modify=%v)", collected.Changes, rename, deleted, modified)
	}
}

func TestReviewChangesBoundsMetadataAndReportsLimitations(t *testing.T) {
	changes := make([]Change, 0, review.MaxReviewChanges+3)
	changes = append(changes, Change{Status: "A", Path: strings.Repeat("x", review.MaxChangedPathBytes+1)})
	for i := 0; i < review.MaxReviewChanges+2; i++ {
		changes = append(changes, Change{Status: "M", Path: fmt.Sprintf("dir/file-%05d.go", i)})
	}
	got, limitations := ChangeSet{Changes: changes}.ReviewChanges()
	if len(got) != review.MaxReviewChanges {
		t.Fatalf("retained changes = %d, want %d", len(got), review.MaxReviewChanges)
	}
	if len(limitations) != 2 ||
		!strings.Contains(limitations[0], "invalid or oversized") ||
		!strings.Contains(limitations[1], "truncated") {
		t.Fatalf("limitations = %v", limitations)
	}
	if !strings.Contains(limitations[1], "truncated at 10000 entries; 2 entries") {
		t.Fatalf("truncation limitation = %q", limitations[1])
	}
	ctx := review.ReviewContext{
		Text:        []review.LabeledText{{Label: "git:changed-files", Text: "dir/file-00000.go"}},
		Changes:     got,
		Limitations: limitations,
	}
	if err := ctx.Validate(); err != nil {
		t.Fatalf("bounded review context invalid: %v", err)
	}

	small, smallLimitations := ChangeSet{Changes: []Change{
		{Status: "M", Path: "keep.go"},
		{Status: "A", Path: strings.Repeat("x", review.MaxChangedPathBytes+1)},
		{Status: "M", Path: "bad\x00path"},
	}}.ReviewChanges()
	if len(small) != 1 || small[0].Path != "keep.go" {
		t.Fatalf("small bounded changes = %+v", small)
	}
	if len(smallLimitations) != 1 || !strings.Contains(smallLimitations[0], "omitted 2 invalid or oversized") {
		t.Fatalf("small limitations = %v", smallLimitations)
	}
}

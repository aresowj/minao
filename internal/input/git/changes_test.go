package git

import (
	"context"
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

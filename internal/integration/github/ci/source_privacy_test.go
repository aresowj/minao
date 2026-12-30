package ci

import (
	"context"
	"strings"
	"testing"

	gitinput "github.com/aresowj/minao/internal/input/git"
	"github.com/aresowj/minao/internal/review"
)

func TestCIScopeSourceRedactsPreviousReviewAndTitle(t *testing.T) {
	const secret = "synthetic-pr-secret-753"
	source := &ciScopeSource{
		title:          "Fix API_KEY=" + secret,
		previousReview: "Previous review noted TOKEN=" + secret,
		scope: gitinput.ScopeResult{
			Mode:            gitinput.ScopeIncremental,
			BaseSHA:         strings.Repeat("b", 40),
			HeadSHA:         strings.Repeat("c", 40),
			LastReviewedSHA: strings.Repeat("a", 40),
			Changes: gitinput.ChangeSet{
				Files: []string{"src/app.go"},
				Diff:  "diff --git a/src/app.go b/src/app.go\n+API_KEY=[REDACTED]\n",
			},
		},
	}
	collected, err := source.Collect(context.Background(), review.ReviewRequest{})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	for _, block := range collected.Text {
		if strings.Contains(block.Text, secret) {
			t.Fatalf("block %q leaked secret: %q", block.Label, block.Text)
		}
	}
	joined := strings.Join(collected.Limitations, "\n")
	if strings.Contains(joined, secret) || !strings.Contains(joined, "redacted sensitive content in the previous AI review body") || !strings.Contains(joined, "redacted sensitive content in pull request title") {
		t.Fatalf("limitations = %q", joined)
	}
}

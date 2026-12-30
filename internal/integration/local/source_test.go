package local

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/input/material"
	"github.com/aresowj/minao/internal/review"
)

type stubInputSource struct {
	collected review.ReviewContext
	err       error
	calls     int
}

func (s *stubInputSource) Collect(_ context.Context, _ review.ReviewRequest) (review.ReviewContext, error) {
	s.calls++
	if s.err != nil {
		return review.ReviewContext{}, s.err
	}
	return s.collected, nil
}

func sourceRequest() review.ReviewRequest {
	return review.ReviewRequest{
		ID:           "req-source",
		Subject:      "source test",
		Instructions: "review source",
	}
}

func TestWorkspaceSourceAttachesWorkspaceAndPropagatesErrors(t *testing.T) {
	base := &stubInputSource{collected: review.ReviewContext{
		Text: []review.LabeledText{{Label: "git:changed-files", Text: "a.go"}},
	}}
	source := workspaceSource{base: base, workspace: "/private/worktree"}
	collected, err := source.Collect(context.Background(), sourceRequest())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if collected.Workspace != "/private/worktree" || len(collected.Text) != 1 || collected.Git != nil {
		t.Fatalf("workspace collection = %+v", collected)
	}
	if err := collected.Validate(); err != nil {
		t.Fatalf("collection invalid: %v", err)
	}
	if base.calls != 1 {
		t.Fatalf("base calls = %d", base.calls)
	}

	sentinel := errors.New("collect failed")
	failing := workspaceSource{base: &stubInputSource{err: sentinel}, workspace: "/private/worktree"}
	if _, err := failing.Collect(context.Background(), sourceRequest()); !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want sentinel", err)
	}
}

func TestWrapAttachmentsCombinesAndValidatesSources(t *testing.T) {
	root := t.TempDir()
	imagePath := filepath.Join(root, "pixel.png")
	writeLocalPNG(t, imagePath)

	base := &stubInputSource{collected: review.ReviewContext{
		Text:        []review.LabeledText{{Label: "a.txt", Text: "body"}},
		Limitations: []string{"skipped one entry"},
	}}
	wrapped := wrapAttachments(base, []string{imagePath}, material.DefaultLimits())
	collected, err := wrapped.Collect(context.Background(), sourceRequest())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if err := collected.Validate(); err != nil {
		t.Fatalf("collected invalid: %v", err)
	}
	if len(collected.Text) != 1 || len(collected.Attachments) != 1 || collected.Attachments[0].MediaType != "image/png" {
		t.Fatalf("combined collection = %+v", collected)
	}
	if len(collected.Limitations) != 1 || collected.Limitations[0] != "skipped one entry" {
		t.Fatalf("base limitations = %v", collected.Limitations)
	}

	badPath := filepath.Join(root, "bad.png")
	writeLocalFile(t, badPath, []byte("not an image"))
	bad := wrapAttachments(&stubInputSource{collected: review.ReviewContext{
		Text: []review.LabeledText{{Label: "a.txt", Text: "body"}},
	}}, []string{badPath}, material.DefaultLimits())
	if _, err := bad.Collect(context.Background(), sourceRequest()); !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("malformed attachment error = %v", err)
	}

	if _, err := os.Stat(imagePath); err != nil {
		t.Fatalf("attachment source modified input: %v", err)
	}
}

func TestWrapAttachmentsNoopAndBaseErrors(t *testing.T) {
	base := &stubInputSource{collected: review.ReviewContext{Text: []review.LabeledText{{Label: "a", Text: "b"}}}}
	if got := wrapAttachments(base, nil, material.DefaultLimits()); got != base {
		t.Fatalf("empty attachments wrapped source: %T", got)
	}
	sentinel := errors.New("base failed")
	failing := wrapAttachments(&stubInputSource{err: sentinel}, []string{"ignored.png"}, material.DefaultLimits())
	if _, err := failing.Collect(context.Background(), sourceRequest()); !errors.Is(err, sentinel) {
		t.Fatalf("base error = %v, want sentinel", err)
	}
}

func TestWrapAttachmentsAllFilteredPreservesBaseContextAndLimitations(t *testing.T) {
	root := t.TempDir()
	secretImage := filepath.Join(root, "secrets", "shot.png")
	writeLocalPNG(t, secretImage)

	base := &stubInputSource{collected: review.ReviewContext{
		Text: []review.LabeledText{{Label: "a.txt", Text: "body"}},
	}}
	wrapped := wrapAttachments(base, []string{secretImage}, material.DefaultLimits())
	collected, err := wrapped.Collect(context.Background(), sourceRequest())
	if err != nil {
		t.Fatalf("Collect with all-filtered attachments: %v", err)
	}
	if len(collected.Text) != 1 || len(collected.Attachments) != 0 {
		t.Fatalf("combined collection = %+v", collected)
	}
	limitations := strings.Join(collected.Limitations, "\n")
	if strings.Contains(limitations, "synthetic") ||
		!strings.Contains(limitations, "skipped secret directory attachment") {
		t.Fatalf("limitations = %q", limitations)
	}
	if err := collected.Validate(); err != nil {
		t.Fatalf("combined collection invalid: %v", err)
	}
}

package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func materialSpec() TargetSpec {
	return TargetSpec{Kind: TargetKindMaterial, Material: &MaterialTarget{Inputs: []string{"a.txt"}}}
}

func changeSpec(integration string) TargetSpec {
	return TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{
		IntegrationID: integration, Host: "forge.example.test", Project: "group/sub/project", ChangeID: "17",
	}}
}

func TestNewTargetCatalogRejectsInvalidDefinitions(t *testing.T) {
	preparer := &stubTargetPreparer{}
	cases := []struct {
		name        string
		definitions []TargetDefinition
		want        string
	}{
		{
			name:        "invalid integration",
			definitions: []TargetDefinition{{IntegrationID: "", Kind: TargetKindMaterial, Preparer: preparer}},
			want:        "invalid integration ID",
		},
		{
			name:        "invalid integration whitespace",
			definitions: []TargetDefinition{{IntegrationID: "bad local", Kind: TargetKindMaterial, Preparer: preparer}},
			want:        "invalid integration ID",
		},
		{
			name:        "padded integration ID",
			definitions: []TargetDefinition{{IntegrationID: " local ", Kind: TargetKindMaterial, Preparer: preparer}},
			want:        "invalid integration ID",
		},
		{
			name:        "reserved local change integration",
			definitions: []TargetDefinition{{IntegrationID: LocalIntegrationID, Kind: TargetKindChange, Preparer: preparer}},
			want:        "reserved",
		},
		{
			name:        "invalid kind",
			definitions: []TargetDefinition{{IntegrationID: "local", Kind: TargetKind("bogus"), Preparer: preparer}},
			want:        "invalid target kind",
		},
		{
			name:        "missing preparer",
			definitions: []TargetDefinition{{IntegrationID: "local", Kind: TargetKindMaterial}},
			want:        "no preparer",
		},
		{
			name: "duplicate key",
			definitions: []TargetDefinition{
				{IntegrationID: "local", Kind: TargetKindMaterial, Preparer: preparer},
				{IntegrationID: "local", Kind: TargetKindMaterial, Preparer: preparer},
			},
			want: "duplicate definition",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			catalog, err := NewTargetCatalog(tc.definitions...)
			if err == nil || catalog != nil {
				t.Fatalf("NewTargetCatalog = %v, %v; want nil, error", catalog, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err, tc.want)
			}
		})
	}
}

func TestTargetCatalogDispatchesByIntegrationAndKind(t *testing.T) {
	materialPreparer := &stubTargetPreparer{prepared: &PreparedTarget{
		Request: review.ReviewRequest{ID: "req", Subject: "sub", Instructions: "text"},
	}}
	gitPreparer := &stubTargetPreparer{prepared: &PreparedTarget{
		Request: review.ReviewRequest{ID: "req", Subject: "sub", Instructions: "text"},
	}}
	githubPreparer := &stubTargetPreparer{prepared: &PreparedTarget{
		Request: review.ReviewRequest{ID: "req", Subject: "sub", Instructions: "text"},
	}}
	catalog, err := NewTargetCatalog(
		TargetDefinition{IntegrationID: LocalIntegrationID, Kind: TargetKindMaterial, Preparer: materialPreparer},
		TargetDefinition{IntegrationID: LocalIntegrationID, Kind: TargetKindGit, Preparer: gitPreparer},
		TargetDefinition{IntegrationID: "github", Kind: TargetKindChange, Preparer: githubPreparer},
	)
	if err != nil {
		t.Fatalf("NewTargetCatalog: %v", err)
	}
	ctx := context.Background()
	opts := PrepareOptions{RequestID: "req-1", Instructions: "intent"}

	material := materialSpec()
	prepared, err := catalog.Prepare(ctx, material, opts)
	if err != nil {
		t.Fatalf("Prepare(material): %v", err)
	}
	if prepared == nil || materialPreparer.calls != 1 || materialPreparer.target.Kind != TargetKindMaterial ||
		materialPreparer.opts.RequestID != "req-1" {
		t.Fatalf("material dispatch = %+v calls=%d target=%+v opts=%+v", prepared, materialPreparer.calls, materialPreparer.target, materialPreparer.opts)
	}
	git := TargetSpec{Kind: TargetKindGit, Git: &GitTarget{Mode: GitModeChanges}}
	if _, err := catalog.Prepare(ctx, git, opts); err != nil {
		t.Fatalf("Prepare(git): %v", err)
	}
	if gitPreparer.calls != 1 || materialPreparer.calls != 1 {
		t.Fatalf("git dispatch counts material=%d git=%d", materialPreparer.calls, gitPreparer.calls)
	}
	change := changeSpec("github")
	if _, err := catalog.Lookup(change); err != nil {
		t.Fatalf("Lookup(github): %v", err)
	}
	if got, err := catalog.LookupKey("github", TargetKindChange); err != nil || got != githubPreparer {
		t.Fatalf("LookupKey(github): %v, %v", got, err)
	}
	if _, err := catalog.LookupKey("gitlab", TargetKindChange); !errors.Is(err, review.ErrUnsupported) {
		t.Fatalf("LookupKey(unknown) error = %v, want unsupported", err)
	}
	if _, err := catalog.Prepare(ctx, change, opts); err != nil {
		t.Fatalf("Prepare(github): %v", err)
	}
	if githubPreparer.calls != 1 || githubPreparer.target.Change.Project != "group/sub/project" {
		t.Fatalf("github dispatch count=%d target=%+v", githubPreparer.calls, githubPreparer.target)
	}

	if _, err := catalog.Prepare(ctx, changeSpec("gitlab"), opts); !errors.Is(err, review.ErrUnsupported) {
		t.Fatalf("unknown integration error = %v, want unsupported", err)
	}
	if _, err := catalog.Prepare(ctx, TargetSpec{}, opts); !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("invalid spec error = %v, want invalid request", err)
	}
	if _, err := catalog.Prepare(ctx, TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{
		IntegrationID: "github", Host: "github.com", Project: "owner/repo", ChangeID: "1",
	}}, opts); err != nil {
		t.Fatalf("Prepare(nested github): %v", err)
	}
}

func TestTargetCatalogIsInstanceOwnedAndRejectsBadResults(t *testing.T) {
	preparer := &stubTargetPreparer{prepared: &PreparedTarget{}}
	catalog, err := NewTargetCatalog(TargetDefinition{
		IntegrationID: LocalIntegrationID, Kind: TargetKindMaterial, Preparer: preparer,
	})
	if err != nil {
		t.Fatalf("NewTargetCatalog: %v", err)
	}
	other, err := NewTargetCatalog()
	if err != nil {
		t.Fatalf("NewTargetCatalog(empty): %v", err)
	}
	if _, err := catalog.Prepare(context.Background(), materialSpec(), PrepareOptions{RequestID: "req"}); err != nil {
		t.Fatalf("catalog Prepare: %v", err)
	}
	if _, err := other.Prepare(context.Background(), materialSpec(), PrepareOptions{RequestID: "req"}); !errors.Is(err, review.ErrUnsupported) {
		t.Fatalf("independent empty catalog error = %v, want unsupported", err)
	}

	var nilCatalog *TargetCatalog
	if _, err := nilCatalog.Prepare(context.Background(), materialSpec(), PrepareOptions{}); !errors.Is(err, review.ErrUnsupported) {
		t.Fatalf("nil catalog error = %v, want unsupported", err)
	}

	emptyResult, err := NewTargetCatalog(TargetDefinition{
		IntegrationID: LocalIntegrationID, Kind: TargetKindMaterial, Preparer: &stubTargetPreparer{},
	})
	if err != nil {
		t.Fatalf("NewTargetCatalog(empty result): %v", err)
	}
	if _, err := emptyResult.Prepare(context.Background(), materialSpec(), PrepareOptions{}); !errors.Is(err, review.ErrInternal) {
		t.Fatalf("nil prepared result error = %v, want internal", err)
	}

	failing := errors.New("prepare failed")
	failingCatalog, err := NewTargetCatalog(TargetDefinition{
		IntegrationID: LocalIntegrationID, Kind: TargetKindMaterial, Preparer: &stubTargetPreparer{err: failing},
	})
	if err != nil {
		t.Fatalf("NewTargetCatalog(failing): %v", err)
	}
	if _, err := failingCatalog.Prepare(context.Background(), materialSpec(), PrepareOptions{}); !errors.Is(err, failing) {
		t.Fatalf("preparer failure = %v, want original error", err)
	}
}

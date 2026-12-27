package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/review"
)

func TestTargetSpecValidatesTaggedUnion(t *testing.T) {
	valid := []TargetSpec{
		{Kind: TargetKindMaterial, Material: &MaterialTarget{Inputs: []string{"report.md"}}},
		{Kind: TargetKindMaterial, Material: &MaterialTarget{Attachments: []string{"diagram.png"}}},
		{Kind: TargetKindGit, Git: &GitTarget{Mode: GitModeChanges}},
		{Kind: TargetKindGit, Git: &GitTarget{Mode: GitModeStaged, Attachments: []string{"shot.png"}}},
		{Kind: TargetKindGit, Git: &GitTarget{Mode: GitModeBase, Base: "main"}},
		{Kind: TargetKindChange, Change: &ChangeTarget{
			IntegrationID: "github", Host: "github.com", Project: "owner/repo", ChangeID: "42",
		}},
		{Kind: TargetKindChange, Change: &ChangeTarget{
			IntegrationID: "fixture", Host: "forge.example.test", Project: "group/sub/project", ChangeID: "MR-17",
		}},
		{Kind: TargetKindChange, Change: &ChangeTarget{
			IntegrationID: "github", Host: "github.com:8443", Project: "owner/repo", ChangeID: "42",
		}},
		{Kind: TargetKindChange, Change: &ChangeTarget{
			IntegrationID: "github", Host: "[::1]", Project: "owner/repo", ChangeID: "42",
		}},
		{Kind: TargetKindChange, Change: &ChangeTarget{
			IntegrationID: "github", Host: "[::1]:8443", Project: "owner/repo", ChangeID: "42",
		}},
		{Kind: TargetKindChange, Change: &ChangeTarget{
			IntegrationID: "github", Host: "[2001:db8::1]:443", Project: "owner/repo", ChangeID: "42",
		}},
	}
	for i, target := range valid {
		if err := target.Validate(); err != nil {
			t.Fatalf("valid target %d (%+v): %v", i, target, err)
		}
	}
	if got := (TargetSpec{Kind: TargetKindMaterial}).IntegrationID(); got != LocalIntegrationID {
		t.Fatalf("material integration = %q", got)
	}
	if got := (TargetSpec{Kind: TargetKindGit}).IntegrationID(); got != LocalIntegrationID {
		t.Fatalf("git integration = %q", got)
	}
	if got := valid[6].IntegrationID(); got != "fixture" {
		t.Fatalf("change integration = %q", got)
	}

	invalid := []struct {
		name   string
		target TargetSpec
	}{
		{"zero", TargetSpec{}},
		{"unknown kind", TargetSpec{Kind: "forge", Material: &MaterialTarget{Inputs: []string{"a"}}}},
		{"missing kind match", TargetSpec{Kind: TargetKindMaterial, Git: &GitTarget{Mode: GitModeChanges}}},
		{"no member", TargetSpec{Kind: TargetKindMaterial}},
		{"multiple members", TargetSpec{
			Kind:     TargetKindMaterial,
			Material: &MaterialTarget{Inputs: []string{"a"}},
			Git:      &GitTarget{Mode: GitModeChanges},
		}},
		{"empty material", TargetSpec{Kind: TargetKindMaterial, Material: &MaterialTarget{}}},
		{"empty material input", TargetSpec{Kind: TargetKindMaterial, Material: &MaterialTarget{Inputs: []string{""}}}},
		{"NUL material input", TargetSpec{Kind: TargetKindMaterial, Material: &MaterialTarget{Inputs: []string{"a\x00b"}}}},
		{"empty attachment", TargetSpec{Kind: TargetKindMaterial, Material: &MaterialTarget{Attachments: []string{"  "}}}},
		{"invalid git mode", TargetSpec{Kind: TargetKindGit, Git: &GitTarget{Mode: "range"}}},
		{"base requires base", TargetSpec{Kind: TargetKindGit, Git: &GitTarget{Mode: GitModeBase}}},
		{"base rejects option", TargetSpec{Kind: TargetKindGit, Git: &GitTarget{Mode: GitModeBase, Base: "--help"}}},
		{"changes rejects base", TargetSpec{Kind: TargetKindGit, Git: &GitTarget{Mode: GitModeChanges, Base: "main"}}},
		{"git NUL attachment", TargetSpec{Kind: TargetKindGit, Git: &GitTarget{Mode: GitModeChanges, Attachments: []string{"a\x00b"}}}},
		{"change missing integration", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{Host: "github.com", Project: "a/b", ChangeID: "1"}}},
		{"change invalid integration", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "bad/id", Host: "github.com", Project: "a/b", ChangeID: "1"}}},
		{"change reserved local integration", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "local", Host: "github.com", Project: "a/b", ChangeID: "1"}}},
		{"change padded local integration", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: " local ", Host: "github.com", Project: "a/b", ChangeID: "1"}}},
		{"change missing host", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Project: "a/b", ChangeID: "1"}}},
		{"change host scheme", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "https://github.com", Project: "a/b", ChangeID: "1"}}},
		{"change untrimmed host", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: " github.com ", Project: "a/b", ChangeID: "1"}}},
		{"change host userinfo", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "github.com@evil.example", Project: "a/b", ChangeID: "1"}}},
		{"change host query", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "github.com?x=1", Project: "a/b", ChangeID: "1"}}},
		{"change host fragment", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "github.com#fragment", Project: "a/b", ChangeID: "1"}}},
		{"change host escape", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "github.com\x1b", Project: "a/b", ChangeID: "1"}}},
		{"change host bad port", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "github.com:99999", Project: "a/b", ChangeID: "1"}}},
		{"change host zero port", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "github.com:0", Project: "a/b", ChangeID: "1"}}},
		{"change host signed port", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "github.com:+443", Project: "a/b", ChangeID: "1"}}},
		{"change host negative port", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "github.com:-443", Project: "a/b", ChangeID: "1"}}},
		{"change host option-like", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "--help", Project: "a/b", ChangeID: "1"}}},
		{"change host leading hyphen", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "-x", Project: "a/b", ChangeID: "1"}}},
		{"change host trailing hyphen", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "example.com-", Project: "a/b", ChangeID: "1"}}},
		{"change host label leading hyphen", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "example.-com", Project: "a/b", ChangeID: "1"}}},
		{"change host underscore", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "example_host", Project: "a/b", ChangeID: "1"}}},
		{"change host double dot", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "example..com", Project: "a/b", ChangeID: "1"}}},
		{"change host trailing dot", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "example.com.", Project: "a/b", ChangeID: "1"}}},
		{"change ipv6 empty brackets", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "[]", Project: "a/b", ChangeID: "1"}}},
		{"change ipv6 missing bracket", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "[::1", Project: "a/b", ChangeID: "1"}}},
		{"change ipv6 trailing junk", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "[::1]junk", Project: "a/b", ChangeID: "1"}}},
		{"change ipv6 empty port", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "[::1]:", Project: "a/b", ChangeID: "1"}}},
		{"change ipv6 signed port", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "[::1]:+80", Project: "a/b", ChangeID: "1"}}},
		{"change ipv6 zero port", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "[::1]:0", Project: "a/b", ChangeID: "1"}}},
		{"change missing project", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "github.com", ChangeID: "1"}}},
		{"change option change ID", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "github.com", Project: "a/b", ChangeID: "--pr"}}},
		{"change NUL project", TargetSpec{Kind: TargetKindChange, Change: &ChangeTarget{IntegrationID: "github", Host: "github.com", Project: "a\x00b", ChangeID: "1"}}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.target.Validate()
			if err == nil {
				t.Fatal("expected validation error")
			}
			if !errors.Is(err, review.ErrInvalidRequest) {
				t.Fatalf("error = %v, class %s", err, review.ErrorClassOf(err))
			}
		})
	}
}

func TestPrepareOptionsAndReviewRequestRequireTrustedIdentity(t *testing.T) {
	if err := (PrepareOptions{RequestID: "req-1"}).Validate(); err != nil {
		t.Fatalf("valid options: %v", err)
	}
	for _, opts := range []PrepareOptions{
		{},
		{RequestID: "   "},
		{RequestID: "req\n1"},
		{RequestID: "req", Instructions: "bad\x00text"},
		{RequestID: "req", Reviewers: []string{"@alice", ""}},
	} {
		if err := opts.Validate(); !errors.Is(err, review.ErrInvalidRequest) {
			t.Fatalf("Validate(%+v) = %v, want invalid request", opts, err)
		}
	}

	metadata := map[string]string{"input_mode": "material"}
	request, err := BuildReviewRequest(PrepareOptions{RequestID: "  req-2  "}, "org/repo", "Title", "Subject", metadata, "Default intent")
	if err != nil {
		t.Fatalf("BuildReviewRequest: %v", err)
	}
	if request.ID != "req-2" || request.Repository != "org/repo" || request.Title != "Title" ||
		request.Subject != "Subject" || request.Instructions != "Default intent" {
		t.Fatalf("request = %+v", request)
	}
	metadata["input_mode"] = "mutated"
	if request.Metadata["input_mode"] != "material" {
		t.Fatalf("metadata was not copied: %v", request.Metadata)
	}
	custom, err := BuildReviewRequest(PrepareOptions{
		RequestID: "req-3", Instructions: "  Trusted custom intent  ",
	}, "", "", "Subject", nil, "Default intent")
	if err != nil {
		t.Fatalf("BuildReviewRequest(custom): %v", err)
	}
	if custom.Instructions != "Trusted custom intent" {
		t.Fatalf("custom instructions = %q", custom.Instructions)
	}
	if _, err := BuildReviewRequest(PrepareOptions{}, "", "", "Subject", nil, "Default"); !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("missing request ID error = %v", err)
	}
	if _, err := BuildReviewRequest(PrepareOptions{RequestID: "req"}, "", "", "Subject", nil, "  "); !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("missing instructions error = %v", err)
	}
	if _, err := BuildReviewRequest(PrepareOptions{RequestID: "req"}, "", "", "", nil, "Default"); !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("missing subject error = %v", err)
	}
}

type stubTargetPreparer struct {
	calls      int
	target     TargetSpec
	opts       PrepareOptions
	prepared   *PreparedTarget
	err        error
	closeCalls *int
}

func (p *stubTargetPreparer) Prepare(ctx context.Context, target TargetSpec, opts PrepareOptions) (*PreparedTarget, error) {
	p.calls++
	p.target = target
	p.opts = opts
	if p.err != nil {
		return p.prepared, p.err
	}
	return p.prepared, nil
}

func TestPreparedTargetCloseAndFixDefaults(t *testing.T) {
	var nilTarget *PreparedTarget
	if err := nilTarget.Close(); err != nil {
		t.Fatalf("nil Close: %v", err)
	}
	if nilTarget.FixEnabled() {
		t.Fatal("nil target reports fix enabled")
	}
	target := &PreparedTarget{
		Request: review.ReviewRequest{ID: "req", Subject: "sub", Instructions: "text"},
	}
	if target.Snapshot != nil || target.FixGrant != (policy.FixGrant{}) {
		t.Fatalf("unexpected workspace/fix state: %+v", target)
	}
	if target.FixEnabled() {
		t.Fatal("zero target reports fix enabled")
	}
	if err := target.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := target.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// A zero PreparedTarget with only a request remains usable after Close.
	if strings.TrimSpace(target.Request.Instructions) == "" {
		t.Fatal("request was cleared by Close")
	}
}

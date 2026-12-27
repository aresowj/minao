package review

import (
	"errors"
	"strings"
	"testing"
)

func validChangesContext() ReviewContext {
	return ReviewContext{
		Text: []LabeledText{{Label: "diff", Text: "+line"}},
		Changes: []ChangedFile{
			{Status: "M", Path: "services/payments/charge.go"},
			{Status: "R100", Path: "pkg/session.go", OldPath: "internal/auth/session.go"},
			{Status: "D", Path: "db/migrations/001_init.sql"},
		},
	}
}

func TestReviewContextChangedFilesValidateAndRoundTrip(t *testing.T) {
	ctx := validChangesContext()
	if err := ctx.Validate(); err != nil {
		t.Fatalf("valid changes context rejected: %v", err)
	}
	bad := []struct {
		name string
		ctx  func() ReviewContext
		want string
	}{
		{"empty path", func() ReviewContext {
			c := validChangesContext()
			c.Changes = []ChangedFile{{Status: "A", Path: " "}}
			return c
		}, "path is required"},
		{"NUL path", func() ReviewContext {
			c := validChangesContext()
			c.Changes = []ChangedFile{{Status: "A", Path: "a\x00b"}}
			return c
		}, "contains NUL"},
		{"long path", func() ReviewContext {
			c := validChangesContext()
			c.Changes = []ChangedFile{{Status: "A", Path: strings.Repeat("a", MaxChangedPathBytes+1)}}
			return c
		}, "too long"},
		{"NUL old path", func() ReviewContext {
			c := validChangesContext()
			c.Changes = []ChangedFile{{Status: "R100", Path: "a", OldPath: "b\x00c"}}
			return c
		}, "old_path"},
		{"bad status", func() ReviewContext {
			c := validChangesContext()
			c.Changes = []ChangedFile{{Status: "A\nB", Path: "a"}}
			return c
		}, "status is invalid"},
		{"too many changes", func() ReviewContext {
			c := validChangesContext()
			c.Changes = make([]ChangedFile, MaxReviewChanges+1)
			for i := range c.Changes {
				c.Changes[i] = ChangedFile{Status: "A", Path: "a"}
			}
			return c
		}, "at most 10000"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.ctx().Validate()
			if err == nil || !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() = %v, want ErrInvalidRequest containing %q", err, tc.want)
			}
		})
	}
}

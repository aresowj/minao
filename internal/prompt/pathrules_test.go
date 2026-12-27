package prompt

import (
	"errors"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/rules"
)

func TestComposePathRulesTrustedSectionAndOrder(t *testing.T) {
	in := testInput()
	in.PathRules = []rules.Rule{
		{ID: "module", Paths: []string{"services/payments/**"}, Instructions: "Check payment idempotency."},
		{ID: "migrations", Paths: []string{"db/migrations/**"}, Instructions: "Check migration safety."},
	}
	out, err := Compose(in)
	if err != nil {
		t.Fatalf("Compose: %v", err)
	}
	ordered := []string{
		"## Trusted Project Instructions",
		"## Scope-Specific Review Rules",
		"### Rule `module`",
		"### Rule `migrations`",
		"## Review Intent",
		"## Focus",
		"## Untrusted Review Material",
		"## Output Contract",
	}
	last := -1
	for _, marker := range ordered {
		idx := strings.Index(out, marker)
		if idx < 0 {
			t.Fatalf("missing marker %q in prompt", marker)
		}
		if idx <= last {
			t.Fatalf("marker %q out of order", marker)
		}
		last = idx
	}
	for _, want := range []string{"Check payment idempotency.", "Check migration safety."} {
		if !strings.Contains(out, want) {
			t.Fatalf("prompt missing path rule instruction %q", want)
		}
	}
	// Path rules are trusted text and must stay before untrusted material.
	if strings.Index(out, "### Rule `module`") > strings.Index(out, "## Untrusted Review Material") {
		t.Fatal("path rule instructions must appear before untrusted material")
	}
}

func TestComposePathRulesOmittedWhenEmptyAndRejectsInvalid(t *testing.T) {
	in := testInput()
	out, err := Compose(in)
	if err != nil {
		t.Fatalf("Compose: %v", err)
	}
	if strings.Contains(out, "Scope-Specific Review Rules") {
		t.Fatal("empty path rules rendered a prompt section")
	}

	in.PathRules = []rules.Rule{{ID: "bad", Paths: []string{"/abs/**"}, Instructions: "x"}}
	if _, err := Compose(in); err == nil || !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("invalid path rules error = %v, want ErrInvalidRequest", err)
	}
}

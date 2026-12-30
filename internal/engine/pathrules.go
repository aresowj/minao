package engine

import (
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/rules"
)

// MatchPathRules returns the trusted path-specific review rules that apply to
// the collected changed-file metadata. Dry-run previews, live engine runs,
// and CI prepare/action paths share this matcher; it returns rules only and
// never retains per-hit target paths.
func MatchPathRules(ruleList []rules.Rule, changes []review.ChangedFile) []rules.Rule {
	converted := make([]rules.Change, 0, len(changes))
	for _, change := range changes {
		converted = append(converted, rules.Change{
			Status:  change.Status,
			Path:    change.Path,
			OldPath: change.OldPath,
		})
	}
	return rules.Match(ruleList, converted)
}

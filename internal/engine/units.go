package engine

import (
	"strings"

	"github.com/aresowj/minao/internal/review"
)

func unitFileKey(u review.ReviewUnit) string {
	if value := strings.TrimSpace(u.Path); value != "" {
		return value
	}
	if value := strings.TrimSpace(u.Label); value != "" {
		return value
	}
	return strings.TrimSpace(u.ID)
}

func unitSourceLabel(u review.ReviewUnit) string {
	if value := strings.TrimSpace(u.SourceLabel); value != "" {
		return value
	}
	return strings.TrimSpace(u.Label)
}

func textBlocksByLabel(blocks []review.LabeledText) map[string]string {
	out := make(map[string]string, len(blocks))
	for _, block := range blocks {
		if existing, ok := out[block.Label]; ok && existing != "" {
			out[block.Label] = existing + "\n" + block.Text
		} else {
			out[block.Label] = block.Text
		}
	}
	return out
}

func unitRepresentedInText(unit review.ReviewUnit, blocks map[string]string) bool {
	if block, ok := blocks[unit.Label]; ok && strings.TrimSpace(block) != "" {
		if block == unit.Text || strings.Contains(block, unit.Text) {
			return true
		}
	}
	if source := unitSourceLabel(unit); source != "" {
		if block, ok := blocks[source]; ok && strings.TrimSpace(block) != "" {
			path := strings.TrimSpace(unit.Path)
			if path == "" || strings.Contains(block, path) || strings.Contains(block, pathEscapedForDiff(path)) {
				return true
			}
		}
	}
	return false
}

func pathEscapedForDiff(value string) string {
	// Git may quote paths containing unusual characters in diff headers; the
	// path still appears verbatim in most cases. Keep the check conservative.
	return strings.ReplaceAll(value, "\\", "/")
}

// materialForUnbatchedExecution renders unit-only evidence into Text blocks so
// the single-pass execution path receives bounded diff evidence even when the
// legacy joined diff string was omitted for size. Units already represented in
// existing Text blocks are not duplicated.
func materialForUnbatchedExecution(material review.ReviewContext) review.ReviewContext {
	out := cloneReviewContext(material)
	if len(out.Units) == 0 {
		return out
	}
	blocks := textBlocksByLabel(out.Text)
	for _, unit := range out.Units {
		if unitRepresentedInText(unit, blocks) {
			continue
		}
		out.Text = append(out.Text, review.LabeledText{Label: unit.Label, Text: unit.Text})
		blocks[unit.Label] = unit.Text
	}
	return out
}

func deriveSingleCoverage(material review.ReviewContext, completed bool) review.Coverage {
	var coverage review.Coverage
	if material.Coverage != nil {
		coverage = *material.Coverage
	} else if len(material.Units) > 0 {
		files := map[string]bool{}
		for _, unit := range material.Units {
			files[unitFileKey(unit)] = true
		}
		coverage.Selected = len(files) + len(material.Attachments)
	} else {
		coverage.Selected = len(material.Text) + len(material.Attachments)
	}
	if coverage.Selected < 0 {
		coverage.Selected = 0
	}
	if completed {
		coverage.Reviewed = coverage.Selected - coverage.Failed - coverage.Truncated
		if coverage.Reviewed < 0 {
			coverage.Reviewed = 0
		}
	} else {
		coverage.Reviewed = 0
		coverage.Failed = coverage.Selected - coverage.Truncated
		if coverage.Failed < 0 {
			coverage.Failed = 0
		}
	}
	return coverage
}

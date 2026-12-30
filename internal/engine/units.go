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

// executionMaterial adds units only when the collector omitted their source
// block. A joined Git diff represents all its hunks, including quoted paths.
func executionMaterial(material review.ReviewContext) review.ReviewContext {
	out := cloneReviewContext(material)
	if len(out.Units) == 0 {
		return out
	}
	present := make(map[string]bool, len(out.Text))
	for _, block := range out.Text {
		present[block.Label] = block.Text != ""
	}
	for _, unit := range out.Units {
		if present[unit.Label] || present[unit.SourceLabel] {
			continue
		}
		out.Text = append(out.Text, review.LabeledText{Label: unit.Label, Text: unit.Text})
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

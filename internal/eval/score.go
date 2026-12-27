package eval

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

const unknownDimension = "unknown"

// ScoreOptions configures deterministic matching and optional thresholds.
type ScoreOptions struct {
	// LineTolerance treats an overlapping expected range expanded by this many
	// lines as an accurate location. Zero requires an overlap with the exact
	// labeled range.
	LineTolerance int
	// Thresholds optionally applies regression thresholds to the summary.
	Thresholds *Thresholds
}

// Score replays and scores saved reports against the labeled corpus. Scoring
// is deterministic: reports, expected labels, and reported findings are
// processed in stable order.
func Score(corpus *Corpus, reports []Report, opts ScoreOptions) (*Result, error) {
	if corpus == nil {
		return nil, errors.New("eval: corpus is required")
	}
	if len(reports) == 0 {
		return nil, errors.New("eval: at least one saved report is required")
	}
	if opts.LineTolerance < 0 {
		return nil, errors.New("eval: line tolerance must not be negative")
	}
	if opts.Thresholds != nil {
		if err := ValidateThresholds(opts.Thresholds); err != nil {
			return nil, err
		}
	}
	ordered := append([]Report(nil), reports...)
	for _, report := range ordered {
		if _, ok := CaseByID(corpus, report.CaseID); !ok {
			return nil, fmt.Errorf("eval: report %q references unknown case %q", report.SourcePath, report.CaseID)
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].SourcePath != ordered[j].SourcePath {
			return ordered[i].SourcePath < ordered[j].SourcePath
		}
		return ordered[i].CaseID < ordered[j].CaseID
	})

	cases := make([]CaseResult, 0, len(ordered))
	for _, report := range ordered {
		corpusCase, _ := CaseByID(corpus, report.CaseID)
		cases = append(cases, scoreCase(corpusCase, report, opts.LineTolerance))
	}
	summary := aggregateCases(cases)
	comparisons := compareDimensions(cases)
	result := &Result{
		SchemaVersion: SchemaVersion,
		Corpus: CorpusInfo{
			Name:        corpus.Name,
			Description: corpus.Description,
			Cases:       len(corpus.Cases),
		},
		Summary:     summary,
		Comparisons: comparisons,
		Cases:       cases,
	}
	if opts.Thresholds != nil {
		report := EvaluateThresholds(summary, opts.Thresholds)
		result.Thresholds = &report
	}
	return result, nil
}

func scoreCase(c Case, report Report, lineTolerance int) CaseResult {
	result := report.Result
	metadata := report.Metadata
	if strings.TrimSpace(metadata.Mode) == "" {
		metadata.Mode = c.Mode
	}
	findings := result.Findings
	refs := make([]FindingRef, len(findings))
	for i, finding := range findings {
		endLine := finding.Location.EndLine
		if endLine <= 0 {
			endLine = finding.Location.StartLine
		}
		refs[i] = FindingRef{
			Index:       i,
			Severity:    string(finding.Severity),
			Path:        finding.Location.Path,
			StartLine:   finding.Location.StartLine,
			EndLine:     endLine,
			Description: finding.Description,
		}
	}

	incomplete := result.Status != review.StatusCompleted
	assigned := make([]bool, len(findings))
	matchForExpected := make([]int, len(c.ExpectedFindings))
	for i := range matchForExpected {
		matchForExpected[i] = -1
	}
	matches := make([]Match, 0, len(c.ExpectedFindings))
	unmatchedExpected := make([]string, 0, len(c.ExpectedFindings))
	if incomplete {
		// A failed or skipped report is not a completed review: its findings
		// cannot earn matching credit, and every expected finding stays missed.
		for _, expected := range c.ExpectedFindings {
			unmatchedExpected = append(unmatchedExpected, expected.ID)
		}
	} else {
		for expectedIndex, expected := range c.ExpectedFindings {
			bestIndex := -1
			bestAccurate := false
			bestDistance := 0
			bestRank := 0
			for findingIndex, finding := range findings {
				if assigned[findingIndex] || !findingMatchesExpected(finding, expected) {
					continue
				}
				accurate, distance := locationMatch(finding, expected, lineTolerance)
				rank := distance
				if distance < 0 {
					rank = math.MaxInt / 2
				}
				if bestIndex == -1 || rank < bestRank || (rank == bestRank && findingIndex < bestIndex) {
					bestIndex = findingIndex
					bestAccurate = accurate
					bestDistance = distance
					bestRank = rank
				}
			}
			if bestIndex == -1 {
				unmatchedExpected = append(unmatchedExpected, expected.ID)
				continue
			}
			assigned[bestIndex] = true
			matchForExpected[expectedIndex] = bestIndex
			matches = append(matches, Match{
				ExpectedID:       expected.ID,
				Finding:          refs[bestIndex],
				LocationAccurate: bestAccurate,
				LineDistance:     bestDistance,
			})
		}
	}

	seenSignatures := make(map[string]bool, len(findings))
	duplicates := make([]FindingRef, 0)
	falsePositives := make([]FindingRef, 0)
	for findingIndex, finding := range findings {
		signature := findingSignature(finding)
		exactDuplicate := seenSignatures[signature]
		seenSignatures[signature] = true
		if assigned[findingIndex] {
			continue
		}
		if exactDuplicate || matchesMatchedLabel(finding, c.ExpectedFindings, matchForExpected) {
			duplicates = append(duplicates, refs[findingIndex])
			continue
		}
		falsePositives = append(falsePositives, refs[findingIndex])
	}

	metrics := Metrics{
		Cases:             1,
		ExpectedFindings:  len(c.ExpectedFindings),
		CriticalFindings:  countCritical(c.ExpectedFindings),
		ReportedFindings:  len(findings),
		MatchedFindings:   len(matches),
		FalsePositives:    len(falsePositives),
		DuplicateFindings: len(duplicates),
		FalseApprovals:    0,
	}
	for _, match := range matches {
		if expected, ok := expectedFindingByID(c.ExpectedFindings, match.ExpectedID); ok && expected.Critical() {
			metrics.CriticalMatched++
		}
	}
	if incomplete {
		metrics.IncompleteRuns = 1
	}
	metrics.Precision = ratioOrOne(metrics.MatchedFindings, metrics.ReportedFindings+metrics.IncompleteRuns)
	metrics.Recall = ratioOrOne(metrics.MatchedFindings, metrics.ExpectedFindings+metrics.IncompleteRuns)
	if metrics.CriticalFindings > 0 {
		metrics.CriticalRecall = ratio(metrics.CriticalMatched, metrics.CriticalFindings)
	}
	if metrics.MatchedFindings > 0 {
		accurate := 0
		for _, match := range matches {
			if match.LocationAccurate {
				accurate++
			}
		}
		metrics.LocationAccuracy = ratio(accurate, metrics.MatchedFindings)
	}

	falseApproval := detectFalseApproval(c, result)
	if falseApproval {
		metrics.FalseApprovals = 1
	}
	if metadata.Fix != nil && metadata.Fix.Attempted && metadata.Fix.Success != nil {
		metrics.FixAttempts = 1
		if *metadata.Fix.Success {
			metrics.FixSuccesses = 1
		}
		metrics.FixSuccessRate = ratio(metrics.FixSuccesses, metrics.FixAttempts)
	}
	if metadata.LatencyMS != nil {
		value := float64(*metadata.LatencyMS)
		metrics.LatencySamples = 1
		metrics.LatencyP95MS = &value
	}
	metrics.Tokens = tokenMetrics([]CaseResult{{Run: RunSummary{Tokens: metadata.Tokens}, Metrics: Metrics{MatchedFindings: metrics.MatchedFindings}}})
	metrics.Cost = costMetrics([]CaseResult{{Run: RunSummary{CostUSD: metadata.CostUSD}, Metrics: Metrics{MatchedFindings: metrics.MatchedFindings}}})
	missing := missingMetadata(metadata)
	if len(missing) > 0 {
		metrics.MissingData = make(map[string]int, len(missing))
		for _, field := range missing {
			metrics.MissingData[field]++
		}
	}

	dimensions := Dimensions{
		Provider:        valueOrUnknown(metadata.Provider),
		Model:           valueOrUnknown(metadata.Model),
		PromptVersion:   valueOrUnknown(metadata.PromptVersion),
		ContextStrategy: valueOrUnknown(metadata.ContextStrategy),
		Mode:            valueOrUnknown(metadata.Mode),
	}
	runSummary := RunSummary{
		Provider:        metadata.Provider,
		Model:           metadata.Model,
		PromptVersion:   metadata.PromptVersion,
		ContextStrategy: metadata.ContextStrategy,
		Mode:            metadata.Mode,
		LatencyMS:       metadata.LatencyMS,
		Tokens:          metadata.Tokens,
		CostUSD:         metadata.CostUSD,
		Fix:             metadata.Fix,
	}
	return CaseResult{
		CaseID:            c.ID,
		Title:             c.Title,
		Mode:              c.Mode,
		Source:            c.Source,
		ReportPath:        report.SourcePath,
		ExpectedVerdict:   string(c.ExpectedVerdict),
		Status:            string(result.Status),
		Verdict:           string(result.Verdict),
		Dimensions:        dimensions,
		Run:               runSummary,
		Metrics:           metrics,
		Matches:           matches,
		UnmatchedExpected: unmatchedExpected,
		FalsePositives:    falsePositives,
		Duplicates:        duplicates,
		FalseApproval:     falseApproval,
		MissingData:       missing,
	}
}

func detectFalseApproval(c Case, result review.ReviewResult) bool {
	if result.Status != review.StatusCompleted {
		return true
	}
	if result.Verdict != review.VerdictPass {
		return false
	}
	if !c.Clean || len(c.ExpectedFindings) > 0 || c.ExpectedVerdict != review.VerdictPass {
		return true
	}
	if len(result.Findings) > 0 || len(result.Limitations) > 0 {
		return true
	}
	return false
}

func findingMatchesExpected(finding review.Finding, expected ExpectedFinding) bool {
	if !pathMatches(expected.Path, finding.Location.Path) {
		return false
	}
	text := strings.ToLower(finding.Description + " " + finding.Recommendation)
	for _, keyword := range expected.Keywords {
		if strings.Contains(text, strings.ToLower(strings.TrimSpace(keyword))) {
			return true
		}
	}
	return false
}

func pathMatches(expected, actual string) bool {
	expectedPath := normalizeRepoPath(expected)
	actualPath := normalizeRepoPath(actual)
	if expectedPath == "" || actualPath == "" {
		return false
	}
	if expectedPath == actualPath {
		return true
	}
	// Accept absolute or repository-prefixed reported paths when the expected
	// relative path is a complete path suffix.
	return strings.HasSuffix(actualPath, "/"+expectedPath)
}

func normalizeRepoPath(value string) string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(value), "\\", "/")
	cleaned = strings.TrimPrefix(cleaned, "./")
	cleaned = strings.TrimLeft(cleaned, "/")
	if cleaned == "" {
		return ""
	}
	parts := strings.Split(cleaned, "/")
	stack := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		stack = append(stack, part)
	}
	return strings.Join(stack, "/")
}

func locationMatch(finding review.Finding, expected ExpectedFinding, tolerance int) (bool, int) {
	actualStart := finding.Location.StartLine
	if actualStart <= 0 {
		return false, -1
	}
	actualEnd := finding.Location.EndLine
	if actualEnd < actualStart {
		actualEnd = actualStart
	}
	var gap int
	switch {
	case actualEnd < expected.StartLine:
		gap = expected.StartLine - actualEnd
	case actualStart > expected.EndLine:
		gap = actualStart - expected.EndLine
	default:
		gap = 0
	}
	return gap <= tolerance, gap
}

func findingSignature(finding review.Finding) string {
	end := finding.Location.EndLine
	if end < finding.Location.StartLine {
		end = finding.Location.StartLine
	}
	description := strings.Join(strings.Fields(strings.ToLower(finding.Description)), " ")
	return fmt.Sprintf("%s|%d|%d|%s", normalizeRepoPath(finding.Location.Path), finding.Location.StartLine, end, description)
}

func matchesMatchedLabel(finding review.Finding, expected []ExpectedFinding, matchForExpected []int) bool {
	for i, label := range expected {
		if matchForExpected[i] >= 0 && findingMatchesExpected(finding, label) {
			return true
		}
	}
	return false
}

func expectedFindingByID(expected []ExpectedFinding, id string) (ExpectedFinding, bool) {
	for _, finding := range expected {
		if finding.ID == id {
			return finding, true
		}
	}
	return ExpectedFinding{}, false
}

func countCritical(expected []ExpectedFinding) int {
	count := 0
	for _, finding := range expected {
		if finding.Critical() {
			count++
		}
	}
	return count
}

func ratio(numerator, denominator int) *float64 {
	if denominator == 0 {
		return nil
	}
	value := float64(numerator) / float64(denominator)
	return &value
}

func ratioOrOne(numerator, denominator int) *float64 {
	if denominator == 0 {
		value := 1.0
		return &value
	}
	return ratio(numerator, denominator)
}

func valueOrUnknown(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return unknownDimension
	}
	return value
}

func aggregateCases(cases []CaseResult) Metrics {
	metrics := Metrics{Cases: len(cases)}
	var (
		accurateMatches  int
		latencies        []float64
		matchedForTokens int
		matchedForCost   int
	)
	for _, item := range cases {
		metrics.ExpectedFindings += item.Metrics.ExpectedFindings
		metrics.CriticalFindings += item.Metrics.CriticalFindings
		metrics.ReportedFindings += item.Metrics.ReportedFindings
		metrics.MatchedFindings += item.Metrics.MatchedFindings
		metrics.FalsePositives += item.Metrics.FalsePositives
		metrics.DuplicateFindings += item.Metrics.DuplicateFindings
		metrics.CriticalMatched += item.Metrics.CriticalMatched
		metrics.FalseApprovals += item.Metrics.FalseApprovals
		metrics.IncompleteRuns += item.Metrics.IncompleteRuns
		metrics.FixAttempts += item.Metrics.FixAttempts
		metrics.FixSuccesses += item.Metrics.FixSuccesses
		for _, match := range item.Matches {
			if match.LocationAccurate {
				accurateMatches++
			}
		}
		if item.Run.LatencyMS != nil {
			latencies = append(latencies, float64(*item.Run.LatencyMS))
		}
		if item.Run.Tokens != nil {
			matchedForTokens += item.Metrics.MatchedFindings
		}
		if item.Run.CostUSD != nil {
			matchedForCost += item.Metrics.MatchedFindings
		}
		for field, count := range item.Metrics.MissingData {
			if metrics.MissingData == nil {
				metrics.MissingData = make(map[string]int)
			}
			metrics.MissingData[field] += count
		}
	}
	metrics.Precision = ratioOrOne(metrics.MatchedFindings, metrics.ReportedFindings+metrics.IncompleteRuns)
	metrics.Recall = ratioOrOne(metrics.MatchedFindings, metrics.ExpectedFindings+metrics.IncompleteRuns)
	if metrics.CriticalFindings > 0 {
		metrics.CriticalRecall = ratio(metrics.CriticalMatched, metrics.CriticalFindings)
	}
	if metrics.MatchedFindings > 0 {
		metrics.LocationAccuracy = ratio(accurateMatches, metrics.MatchedFindings)
	}
	if metrics.FixAttempts > 0 {
		metrics.FixSuccessRate = ratio(metrics.FixSuccesses, metrics.FixAttempts)
	}
	if len(latencies) > 0 {
		sort.Float64s(latencies)
		rank := int(math.Ceil(0.95 * float64(len(latencies))))
		if rank < 1 {
			rank = 1
		}
		if rank > len(latencies) {
			rank = len(latencies)
		}
		value := latencies[rank-1]
		metrics.LatencySamples = len(latencies)
		metrics.LatencyP95MS = &value
	}
	metrics.Tokens = tokenMetrics(cases)
	metrics.Cost = costMetrics(cases)
	return metrics
}

func tokenMetrics(cases []CaseResult) TokenMetrics {
	metrics := TokenMetrics{Note: "no saved report supplied token usage"}
	matched := 0
	for _, item := range cases {
		if item.Run.Tokens == nil {
			continue
		}
		metrics.Available = true
		metrics.RunsWithData++
		metrics.InputTokens += item.Run.Tokens.Input
		metrics.OutputTokens += item.Run.Tokens.Output
		metrics.TotalTokens += item.Run.Tokens.NormalizedTotal()
		matched += item.Metrics.MatchedFindings
	}
	if !metrics.Available {
		return metrics
	}
	if matched == 0 {
		metrics.Note = "no valid findings in runs with token usage"
		return metrics
	}
	metrics.Note = ""
	value := float64(metrics.TotalTokens) / float64(matched)
	metrics.PerValidFinding = &value
	return metrics
}

func costMetrics(cases []CaseResult) CostMetrics {
	metrics := CostMetrics{Note: "no saved report supplied cost_usd"}
	matched := 0
	for _, item := range cases {
		if item.Run.CostUSD == nil {
			continue
		}
		metrics.Available = true
		metrics.RunsWithData++
		metrics.TotalUSD += *item.Run.CostUSD
		matched += item.Metrics.MatchedFindings
	}
	if !metrics.Available {
		return metrics
	}
	if matched == 0 {
		metrics.Note = "no valid findings in runs with cost data"
		return metrics
	}
	metrics.Note = ""
	value := metrics.TotalUSD / float64(matched)
	metrics.PerValidFinding = &value
	return metrics
}

func compareDimensions(cases []CaseResult) map[string]map[string]Metrics {
	dimensions := map[string]func(Dimensions) string{
		DimensionProvider:        func(d Dimensions) string { return d.Provider },
		DimensionModel:           func(d Dimensions) string { return d.Model },
		DimensionPromptVersion:   func(d Dimensions) string { return d.PromptVersion },
		DimensionMode:            func(d Dimensions) string { return d.Mode },
		DimensionContextStrategy: func(d Dimensions) string { return d.ContextStrategy },
	}
	comparisons := make(map[string]map[string]Metrics, len(dimensions))
	for name, key := range dimensions {
		groups := make(map[string][]CaseResult)
		for _, item := range cases {
			value := valueOrUnknown(key(item.Dimensions))
			groups[value] = append(groups[value], item)
		}
		metricsByValue := make(map[string]Metrics, len(groups))
		for value, group := range groups {
			metricsByValue[value] = aggregateCases(group)
		}
		comparisons[name] = metricsByValue
	}
	return comparisons
}

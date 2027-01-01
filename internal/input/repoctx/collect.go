package repoctx

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/input/privacy"
	"github.com/aresowj/minao/internal/review"
)

type anchor struct {
	line int // 1-based in the related file
}

type fileMatch struct {
	path    string
	anchors []anchor
}

type categorySpec struct {
	name string
	cap  int
}

var categoryOrder = []categorySpec{
	{name: "test", cap: 4},
	{name: "config", cap: 4},
}

func categoryLabel(name string) string {
	switch name {
	case "test":
		return "related test"
	case "config":
		return "related config or schema"
	default:
		return name
	}
}

type collector struct {
	req                        Request
	limits                     Limits
	tree                       FileTree
	limitations                []string
	limSeen                    map[string]bool
	snippetLineByteTruncations int
}

func (c *collector) addLimitation(message string) {
	message = sanitizeOneLine(message)
	if message == "" || c.limSeen[message] || len(c.limitations) >= defaultMaxLimitations {
		return
	}
	c.limSeen[message] = true
	c.limitations = append(c.limitations, truncateUTF8Bytes(message, 400))
}

func collect(ctx context.Context, req Request, limits Limits) Result {
	c := &collector{
		req:     req,
		limits:  limits,
		tree:    req.Tree,
		limSeen: make(map[string]bool),
	}
	treeLabel := truncateUTF8Bytes(sanitizeOneLine(req.Tree.Label()), 160)
	if treeLabel == "" {
		treeLabel = "repository snapshot"
	}

	changedSet := make(map[string]bool)
	var changed []string
	skippedSensitive := 0
	for _, raw := range req.ChangedFiles {
		cleaned, ok := CleanPath(raw)
		if !ok || SensitivePath(cleaned) != "" || req.Policy.Excluded(cleaned, false) {
			skippedSensitive++
			continue
		}
		if changedSet[cleaned] {
			continue
		}
		changedSet[cleaned] = true
		changed = append(changed, cleaned)
	}
	sort.Strings(changed)
	if len(changed) > limits.MaxChangedFiles {
		c.addLimitation(fmt.Sprintf("repository context analyzed only the first %d of %d changed files", limits.MaxChangedFiles, len(changed)))
		changed = changed[:limits.MaxChangedFiles]
	}
	if skippedSensitive > 0 {
		c.addLimitation(fmt.Sprintf("skipped %d sensitive or excluded changed path(s) while collecting repository context", skippedSensitive))
	}
	analyzedChanged := len(changed)

	result := Result{}
	coverage := func(selectedCounts map[string]int, omitted map[string]int, unavailable map[string]int, note string, listTruncated bool, maxTextBytes int64) {
		var lines []string
		lines = append(lines, "Repository context source: "+treeLabel)
		lines = append(lines, fmt.Sprintf("Analyzed changed files: %d", analyzedChanged))
		var countParts []string
		var missing []string
		for _, cat := range categoryOrder {
			count := selectedCounts[cat.name]
			countParts = append(countParts, fmt.Sprintf("%s %d", cat.name, count))
			if count == 0 {
				missing = append(missing, cat.name)
			}
		}
		lines = append(lines, "Included related files: "+strings.Join(countParts, ", "))
		if len(missing) > 0 {
			lines = append(lines, "No related context found for: "+strings.Join(missing, ", "))
		}
		if c.snippetLineByteTruncations > 0 {
			lines = append(lines, fmt.Sprintf("Snippet line byte limit truncated %d excerpt line(s).", c.snippetLineByteTruncations))
		}
		for _, cat := range categoryOrder {
			if count := omitted[cat.name]; count > 0 {
				lines = append(lines, fmt.Sprintf("Omitted %s files due to context limits: %d", cat.name, count))
			}
			if count := unavailable[cat.name]; count > 0 {
				lines = append(lines, fmt.Sprintf("Unavailable %s files during excerpt extraction: %d", cat.name, count))
			}
		}
		if listTruncated {
			lines = append(lines, "Repository file listing was truncated; some candidates may be missing.")
		}
		if note != "" {
			lines = append(lines, note)
		}
		if maxTextBytes < 1 {
			maxTextBytes = 1
		}
		text := truncateUTF8Bytes(strings.Join(lines, "\n"), int(maxTextBytes))
		if text == "" {
			text = "x"
		}
		result.Blocks = append(result.Blocks, review.LabeledText{Label: "repo:coverage", Text: text})
	}

	if len(changed) == 0 {
		coverage(map[string]int{}, nil, nil, "No changed files were selected for repository context.", false, limits.MaxContextBytes-int64(len("repo:coverage")))
		result.Limitations = append(result.Limitations, c.limitations...)
		return result
	}

	paths, listTruncated, err := req.Tree.List(ctx, limits.MaxFilesListed)
	if err != nil {
		if ctx.Err() == nil {
			c.addLimitation(fmt.Sprintf("could not list repository files for related context: %v", err))
		}
		coverage(map[string]int{}, nil, nil, "Repository file listing failed; related context was not collected.", false, limits.MaxContextBytes-int64(len("repo:coverage")))
		result.Limitations = append(result.Limitations, c.limitations...)
		return result
	}
	if listTruncated {
		c.addLimitation(fmt.Sprintf("repository file listing exceeded %d entries; related context may be incomplete", limits.MaxFilesListed))
	}

	allSet := make(map[string]bool)
	var allPaths []string
	for _, raw := range paths {
		cleaned, ok := CleanPath(raw)
		if !ok || SensitivePath(cleaned) != "" || req.Policy.Excluded(cleaned, false) || changedSet[cleaned] {
			continue
		}
		if allSet[cleaned] {
			continue
		}
		allSet[cleaned] = true
		allPaths = append(allPaths, cleaned)
	}
	sort.Strings(allPaths)

	testTerms := make(map[string][]string)
	configTerms := make(map[string][]string)
	for _, changedPath := range changed {
		terms := changedStemTerms([]string{changedPath})
		for _, candidate := range relatedTestPaths(changedPath) {
			if allSet[candidate] {
				testTerms[candidate] = appendUniqueStrings(testTerms[candidate], terms...)
			}
		}
		for _, candidate := range allPaths {
			if isRelatedConfigPath(changedPath, candidate) {
				configTerms[candidate] = appendUniqueStrings(configTerms[candidate], terms...)
			}
		}
	}

	type relatedCandidate struct {
		category string
		path     string
		terms    []string
	}
	var candidates []relatedCandidate
	for _, cat := range categoryOrder {
		for _, candidatePath := range allPaths {
			var terms []string
			switch cat.name {
			case "test":
				terms = testTerms[candidatePath]
			case "config":
				if testTerms[candidatePath] != nil {
					continue
				}
				terms = configTerms[candidatePath]
			}
			if terms != nil {
				candidates = append(candidates, relatedCandidate{category: cat.name, path: candidatePath, terms: terms})
			}
		}
	}

	selected := make(map[string][]*fileMatch)
	selectedCounts := make(map[string]int)
	omitted := make(map[string]int)
	totalSelected := 0
	candidateAttempts := 0
	candidateStopped := false
	skippedLarge := 0
	skippedBinary := 0
	categoryCaps := make(map[string]int, len(categoryOrder))
	for _, cat := range categoryOrder {
		categoryCaps[cat.name] = cat.cap
	}
	for _, cand := range candidates {
		if selectedCounts[cand.category] >= categoryCaps[cand.category] || totalSelected >= limits.MaxRelatedFiles {
			omitted[cand.category]++
			continue
		}
		if candidateAttempts >= limits.MaxCandidateFiles {
			candidateStopped = true
			omitted[cand.category]++
			continue
		}
		if err := ctx.Err(); err != nil {
			break
		}
		candidateAttempts++
		data, tooLarge, readErr := req.Tree.Read(ctx, cand.path, limits.MaxFileBytes)
		if readErr != nil {
			if ctx.Err() != nil {
				break
			}
			if !errors.Is(readErr, ErrNotFound) {
				skippedBinary++
			}
			continue
		}
		if tooLarge {
			skippedLarge++
			continue
		}
		if !validText(data) {
			skippedBinary++
			continue
		}
		lines := splitSourceLines(data)
		selected[cand.category] = append(selected[cand.category], &fileMatch{
			path:    cand.path,
			anchors: []anchor{{line: firstAnchorLine(lines, cand.terms)}},
		})
		selectedCounts[cand.category]++
		totalSelected++
	}
	if skippedLarge > 0 {
		c.addLimitation(fmt.Sprintf("skipped %d related-context candidate file(s) larger than %d bytes", skippedLarge, limits.MaxFileBytes))
	}
	if skippedBinary > 0 {
		c.addLimitation(fmt.Sprintf("skipped %d unreadable or binary related-context candidate file(s)", skippedBinary))
	}
	scanNote := ""
	if candidateStopped {
		scanNote = fmt.Sprintf("Related-context candidate inspection stopped at the %d-file limit.", limits.MaxCandidateFiles)
		c.addLimitation(fmt.Sprintf("related-context candidate inspection stopped at the %d-file limit", limits.MaxCandidateFiles))
	}

	maxTotal := limits.MaxContextBytes
	coverageLabelLen := int64(len("repo:coverage"))
	coverageReserve := int64(1024)
	if coverageReserve > maxTotal/3 {
		coverageReserve = maxTotal / 3
	}
	if coverageReserve < coverageLabelLen+8 && maxTotal >= coverageLabelLen+8 {
		coverageReserve = coverageLabelLen + 8
	}
	contentBudget := maxTotal - coverageReserve
	if contentBudget < 0 {
		contentBudget = 0
	}
	remaining := contentBudget
	truncatedByBytes := false
	unavailable := make(map[string]int)
	for _, cat := range categoryOrder {
		for _, fm := range selected[cat.name] {
			if remaining <= int64(len("repo:"+cat.name+":"+fm.path)) {
				truncatedByBytes = true
				omitted[cat.name]++
				selectedCounts[cat.name]--
				continue
			}
			block, ok := c.renderFileBlock(ctx, treeLabel, cat.name, fm)
			if !ok {
				unavailable[cat.name]++
				selectedCounts[cat.name]--
				continue
			}
			availableText := remaining - int64(len(block.Label))
			if availableText < 128 {
				truncatedByBytes = true
				omitted[cat.name]++
				selectedCounts[cat.name]--
				continue
			}
			if int64(len(block.Text)) > availableText {
				truncatedByBytes = true
				notice := "\n[... repository context truncated at the byte limit ...]"
				cut := int(availableText) - len(notice)
				if cut < 0 {
					cut = 0
				}
				block.Text = truncateUTF8Bytes(block.Text, cut) + notice
			}
			used := int64(len(block.Label) + len(block.Text))
			if used > remaining {
				truncatedByBytes = true
				omitted[cat.name]++
				selectedCounts[cat.name]--
				continue
			}
			result.Blocks = append(result.Blocks, block)
			remaining -= used
		}
	}
	if truncatedByBytes {
		c.addLimitation(fmt.Sprintf("repository context truncated at the %d-byte limit", limits.MaxContextBytes))
	}
	omittedTotal := 0
	for _, count := range omitted {
		omittedTotal += count
	}
	if omittedTotal > 0 {
		c.addLimitation(fmt.Sprintf("repository context omitted %d related file(s) due to limits", omittedTotal))
	}
	// Emit category blocks before the coverage block for predictable ordering.
	sort.SliceStable(result.Blocks, func(i, j int) bool {
		return blockCategoryOrder(result.Blocks[i].Label) < blockCategoryOrder(result.Blocks[j].Label)
	})
	usedTotal := int64(0)
	for _, block := range result.Blocks {
		usedTotal += int64(len(block.Label) + len(block.Text))
	}
	coverageAvailable := maxTotal - usedTotal - coverageLabelLen
	if coverageAvailable < 1 {
		coverageAvailable = 1
	}
	coverage(selectedCounts, omitted, unavailable, scanNote, listTruncated, coverageAvailable)
	result.Limitations = append(result.Limitations, c.limitations...)
	return result
}

func blockCategoryOrder(label string) int {
	for i, cat := range categoryOrder {
		if strings.HasPrefix(label, "repo:"+cat.name+":") {
			return i
		}
	}
	return len(categoryOrder)
}

func (c *collector) renderFileBlock(ctx context.Context, treeLabel, category string, fm *fileMatch) (review.LabeledText, bool) {
	snippets, ok := c.extractSnippet(ctx, category, fm)
	if !ok {
		return review.LabeledText{}, false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Repository context source: %s\n", treeLabel)
	fmt.Fprintf(&b, "Path: %s\n", fm.path)
	fmt.Fprintf(&b, "Kind: %s\n", categoryLabel(category))
	b.WriteString("Excerpt:\n")
	const maxSnippetLineBytes = 300
	truncatedSnippetLines := 0
	for _, line := range snippets.lines {
		line = strings.ReplaceAll(line, "\r", "")
		if len(line) > maxSnippetLineBytes {
			line = truncateUTF8Bytes(line, maxSnippetLineBytes)
			truncatedSnippetLines++
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	if truncatedSnippetLines > 0 {
		c.snippetLineByteTruncations += truncatedSnippetLines
		c.addLimitation(fmt.Sprintf("repository context for %s file %q truncated %d excerpt line(s) at the %d-byte line limit",
			category, fm.path, truncatedSnippetLines, maxSnippetLineBytes))
	}
	labelPath := strings.ReplaceAll(strings.ReplaceAll(fm.path, ":", "_"), "\n", " ")
	return review.LabeledText{
		Label: "repo:" + category + ":" + truncateUTF8Bytes(labelPath, 180),
		Text:  strings.TrimRight(b.String(), "\n"),
	}, true
}

type snippetResult struct {
	lines []string
}

func (c *collector) extractSnippet(ctx context.Context, category string, fm *fileMatch) (snippetResult, bool) {
	data, tooLarge, err := c.tree.Read(ctx, fm.path, c.limits.MaxFileBytes)
	if err != nil {
		if ctx.Err() == nil {
			if errors.Is(err, ErrNotFound) {
				c.addLimitation(fmt.Sprintf("repository context %s file %q became unavailable before excerpt extraction", category, fm.path))
			} else {
				c.addLimitation(fmt.Sprintf("repository context could not re-read %s file %q for excerpt extraction: %v", category, fm.path, err))
			}
		}
		return snippetResult{}, false
	}
	if tooLarge {
		c.addLimitation(fmt.Sprintf("repository context %s file %q exceeded %d bytes before excerpt extraction", category, fm.path, c.limits.MaxFileBytes))
		return snippetResult{}, false
	}
	if !validText(data) {
		c.addLimitation(fmt.Sprintf("repository context %s file %q became binary or non-UTF-8 before excerpt extraction", category, fm.path))
		return snippetResult{}, false
	}
	redactedText, changed := privacy.RedactContent(string(data))
	if changed {
		c.addLimitation(fmt.Sprintf("redacted sensitive content in repository context file %q", fm.path))
	}
	lines := splitSourceLines([]byte(redactedText))
	if len(lines) == 0 {
		return snippetResult{}, true
	}
	anchorLine := 1
	if len(fm.anchors) > 0 && fm.anchors[0].line > 1 {
		anchorLine = fm.anchors[0].line
	}
	if anchorLine > len(lines) {
		anchorLine = len(lines)
	}
	maxLines := c.limits.MaxSnippetLines
	if maxLines < 1 {
		maxLines = 1
	}
	start := anchorLine - 1
	if start+maxLines > len(lines) {
		start = len(lines) - maxLines
		if start < 0 {
			start = 0
		}
	}
	end := start + maxLines
	if end > len(lines) {
		end = len(lines)
	}
	out := make([]string, 0, end-start)
	for i := start; i < end; i++ {
		out = append(out, fmt.Sprintf("%d: %s", i+1, lines[i]))
	}
	return snippetResult{lines: out}, true
}

func firstAnchorLine(lines []string, terms []string) int {
	for i, line := range lines {
		lower := strings.ToLower(line)
		for _, term := range terms {
			if term != "" && strings.Contains(lower, term) {
				return i + 1
			}
		}
	}
	return 1
}

func changedStemTerms(changed []string) []string {
	var terms []string
	for _, changedPath := range changed {
		base := strings.ToLower(path.Base(changedPath))
		stem := strings.TrimSuffix(base, path.Ext(base))
		if stem != "" {
			terms = append(terms, stem)
		}
	}
	return terms
}

func appendUniqueStrings(base []string, values ...string) []string {
	if base == nil {
		base = []string{}
	}
	seen := make(map[string]bool, len(base))
	for _, value := range base {
		seen[value] = true
	}
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		base = append(base, value)
	}
	return base
}

func splitSourceLines(data []byte) []string {
	text := string(data)
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func validText(data []byte) bool {
	if len(data) == 0 || !utf8.Valid(data) {
		return false
	}
	for _, b := range data {
		if b == 0 {
			return false
		}
	}
	return true
}

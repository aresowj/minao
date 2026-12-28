package repoctx

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

type symbolMeta struct {
	primary bool
	callee  bool
}

type anchor struct {
	line       int // 1-based in the related file
	definition bool
	symbol     string
}

type fileMatch struct {
	path       string
	roles      map[string]bool
	symbols    map[string]bool
	anchors    []anchor
	testPath   bool
	configPath bool
}

type categorySpec struct {
	name string
	cap  int
}

var categoryOrder = []categorySpec{
	{name: "definition", cap: 4},
	{name: "callee", cap: 4},
	{name: "caller", cap: 6},
	{name: "test", cap: 4},
	{name: "config", cap: 4},
}

func categoryLabel(name string) string {
	switch name {
	case "definition":
		return "related definition"
	case "callee":
		return "direct callee definition"
	case "caller":
		return "direct caller or reference"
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
	defRegex                   map[string]*regexp.Regexp
	snippetAnchorTruncations   int
	snippetLineTruncations     int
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
		req:      req,
		limits:   limits,
		tree:     req.Tree,
		limSeen:  make(map[string]bool),
		defRegex: make(map[string]*regexp.Regexp),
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
		if !ok || SensitivePath(cleaned) != "" {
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

	diffMap := parseUnifiedDiff(req.Diff)
	symbols := make(map[string]*symbolMeta)
	var symbolOrder []string
	addSymbol := func(name string, primary, callee bool) {
		if !validSymbol(name) {
			return
		}
		meta, ok := symbols[name]
		if !ok {
			if len(symbolOrder) >= limits.MaxSymbols {
				return
			}
			meta = &symbolMeta{}
			symbols[name] = meta
			symbolOrder = append(symbolOrder, name)
		}
		if primary {
			meta.primary = true
		}
		if callee {
			meta.callee = true
		}
	}

	var changedTokens []string
	tokenSeen := make(map[string]bool)
	addToken := func(token string) {
		if !validSymbol(token) || commonTokenStopwords[strings.ToLower(token)] || tokenSeen[token] {
			return
		}
		if len(changedTokens) >= limits.MaxSymbols {
			return
		}
		tokenSeen[token] = true
		changedTokens = append(changedTokens, token)
	}

	analyzedChanged := 0
	skippedLargeChanged := 0
	skippedBinaryChanged := 0
	for _, changedPath := range changed {
		if err := ctx.Err(); err != nil {
			break
		}
		fd := diffMap[changedPath]
		for _, token := range extractLineTokens(fd.addedText) {
			addToken(token)
		}
		for _, token := range extractLineTokens(fd.removedText) {
			addToken(token)
		}
		for _, callee := range extractCallTokens(fd.addedText) {
			addSymbol(callee, false, true)
		}
		data, tooLarge, err := req.Tree.Read(ctx, changedPath, limits.MaxFileBytes)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, ErrNotFound) {
				continue
			}
			c.addLimitation(fmt.Sprintf("could not read changed file %q for repository context: %v", changedPath, err))
			continue
		}
		if tooLarge {
			skippedLargeChanged++
			continue
		}
		if !validText(data) {
			skippedBinaryChanged++
			continue
		}
		analyzedChanged++
		lines := splitSourceLines(data)
		decls := extractDeclarations(lines)
		tokens := append([]string(nil), changedTokens...)
		if fd.addedLines == nil || len(fd.addedLines) == 0 {
			// Without a diff, declarations in the changed file remain the best
			// signal for related definitions, callers, tests, and configs.
			tokens = nil
		}
		for _, decl := range selectDeclarations(decls, fd.addedLines, tokens, limits.MaxSymbols) {
			addSymbol(decl.Name, true, false)
		}
	}
	if skippedLargeChanged > 0 {
		c.addLimitation(fmt.Sprintf("skipped %d changed file(s) larger than %d bytes while collecting repository context", skippedLargeChanged, limits.MaxFileBytes))
	}
	if skippedBinaryChanged > 0 {
		c.addLimitation(fmt.Sprintf("skipped %d changed binary or non-UTF-8 file(s) while collecting repository context", skippedBinaryChanged))
	}
	if skippedSensitive > 0 {
		c.addLimitation(fmt.Sprintf("skipped %d sensitive or excluded changed path(s) while collecting repository context", skippedSensitive))
	}

	// Terms used to match related configs and schemas include primary/callee
	// symbols plus changed-line identifiers and quoted keys.
	termOrder := append([]string(nil), symbolOrder...)
	termSeen := make(map[string]bool, len(termOrder))
	for _, term := range termOrder {
		termSeen[term] = true
	}
	for _, token := range changedTokens {
		if termSeen[token] {
			continue
		}
		if len(termOrder) >= limits.MaxSymbols {
			break
		}
		termSeen[token] = true
		termOrder = append(termOrder, token)
	}

	result := Result{}
	coverage := func(selectedCounts map[string]int, omitted map[string]int, scanNote string, listTruncated bool, maxTextBytes int64) {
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
		if c.snippetAnchorTruncations > 0 {
			lines = append(lines, fmt.Sprintf("Snippet anchor limit truncated %d related file(s).", c.snippetAnchorTruncations))
		}
		if c.snippetLineTruncations > 0 {
			lines = append(lines, fmt.Sprintf("Snippet line limit truncated %d related file(s).", c.snippetLineTruncations))
		}
		if c.snippetLineByteTruncations > 0 {
			lines = append(lines, fmt.Sprintf("Snippet line byte limit truncated %d excerpt line(s).", c.snippetLineByteTruncations))
		}
		for _, cat := range categoryOrder {
			if count := omitted[cat.name]; count > 0 {
				lines = append(lines, fmt.Sprintf("Omitted %s files due to context limits: %d", cat.name, count))
			}
		}
		if listTruncated {
			lines = append(lines, "Repository file listing was truncated; some candidates may be missing.")
		}
		if scanNote != "" {
			lines = append(lines, scanNote)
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
		coverage(map[string]int{}, nil, "No changed files were selected for repository context.", false, limits.MaxContextBytes-int64(len("repo:coverage")))
		result.Limitations = append(result.Limitations, c.limitations...)
		return result
	}

	paths, listTruncated, err := req.Tree.List(ctx, limits.MaxFilesListed)
	if err != nil {
		if ctx.Err() == nil {
			c.addLimitation(fmt.Sprintf("could not list repository files for related context: %v", err))
		}
		coverage(map[string]int{}, nil, "Repository file listing failed; related context was not collected.", false, limits.MaxContextBytes-int64(len("repo:coverage")))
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
		if !ok || SensitivePath(cleaned) != "" || changedSet[cleaned] {
			continue
		}
		if allSet[cleaned] {
			continue
		}
		allSet[cleaned] = true
		allPaths = append(allPaths, cleaned)
	}
	sort.Strings(allPaths)

	relatedTestSet := make(map[string]bool)
	relatedConfigSet := make(map[string]bool)
	for _, changedPath := range changed {
		for _, candidate := range relatedTestPaths(changedPath) {
			if allSet[candidate] {
				relatedTestSet[candidate] = true
			}
		}
		for _, candidate := range allPaths {
			if isRelatedConfigPath(changedPath, candidate) {
				relatedConfigSet[candidate] = true
			}
		}
	}

	orderedPaths := make([]string, 0, len(allPaths))
	for _, p := range allPaths {
		if relatedTestSet[p] || relatedConfigSet[p] {
			orderedPaths = append(orderedPaths, p)
		}
	}
	for _, p := range allPaths {
		if !relatedTestSet[p] && !relatedConfigSet[p] {
			orderedPaths = append(orderedPaths, p)
		}
	}

	matches := make(map[string]*fileMatch)
	recordMatch := func(matchPath string, role string, anchorLine int, definition bool, symbol string) {
		fm := matches[matchPath]
		if fm == nil {
			fm = &fileMatch{
				path:       matchPath,
				roles:      make(map[string]bool),
				symbols:    make(map[string]bool),
				testPath:   isTestPath(matchPath),
				configPath: isConfigSchemaPath(matchPath),
			}
			matches[matchPath] = fm
		}
		fm.roles[role] = true
		if symbol != "" {
			fm.symbols[symbol] = true
		}
		fm.anchors = append(fm.anchors, anchor{line: anchorLine, definition: definition, symbol: symbol})
	}

	var scannedBytes int64
	scannedFiles := 0
	skippedLargeScan := 0
	skippedBinaryScan := 0
	scanStopped := ""
	stopped := false

	for _, candidatePath := range orderedPaths {
		if err := ctx.Err(); err != nil {
			break
		}
		if stopped {
			break
		}
		isTest := isTestPath(candidatePath)
		isConfig := isConfigSchemaPath(candidatePath)
		exactTest := relatedTestSet[candidatePath]
		exactConfig := relatedConfigSet[candidatePath]
		if !isTest && !isConfig && !isSourceLikePath(candidatePath) {
			continue
		}
		if len(symbolOrder) == 0 && len(termOrder) == 0 && !exactTest && !exactConfig {
			continue
		}
		if isTest && !exactTest && len(symbolOrder) == 0 {
			continue
		}
		if isConfig && !exactConfig && len(termOrder) == 0 {
			continue
		}
		if scannedFiles >= limits.MaxScanFiles {
			scanStopped = fmt.Sprintf("Repository context search stopped after %d candidate files; related context may be incomplete.", limits.MaxScanFiles)
			stopped = true
			break
		}
		if scannedBytes >= limits.MaxScanBytes {
			scanStopped = fmt.Sprintf("Repository context search stopped after %d bytes; related context may be incomplete.", limits.MaxScanBytes)
			stopped = true
			break
		}
		data, tooLarge, readErr := req.Tree.Read(ctx, candidatePath, limits.MaxFileBytes)
		if readErr != nil {
			if ctx.Err() != nil {
				break
			}
			if !errors.Is(readErr, ErrNotFound) {
				// A single unreadable candidate does not invalidate the review;
				// note it once in coverage/limitations below.
				skippedBinaryScan++
			}
			continue
		}
		if tooLarge {
			skippedLargeScan++
			continue
		}
		if !validText(data) {
			skippedBinaryScan++
			continue
		}
		scannedFiles++
		scannedBytes += int64(len(data))
		lines := splitSourceLines(data)
		matched := false

		if isConfig {
			terms := termOrder
			if exactConfig && len(terms) == 0 {
				terms = []string{strings.TrimSuffix(strings.ToLower(path.Base(candidatePath)), path.Ext(candidatePath))}
			}
			for i, line := range lines {
				for _, term := range terms {
					if term == "" || !containsIdentifier(line, term) {
						continue
					}
					recordMatch(candidatePath, "config", i+1, false, term)
					matched = true
				}
			}
			if !matched && exactConfig {
				anchorLine := firstAnchorLine(lines, changedStemTerms(changed))
				recordMatch(candidatePath, "config", anchorLine, false, "")
				matched = true
			}
		} else {
			for i, line := range lines {
				for _, symbol := range symbolOrder {
					if !containsIdentifier(line, symbol) {
						continue
					}
					meta := symbols[symbol]
					isDef := c.definitionRegexp(symbol).MatchString(line)
					if isTest {
						recordMatch(candidatePath, "test", i+1, isDef, symbol)
						matched = true
						continue
					}
					switch {
					case meta.primary && isDef:
						recordMatch(candidatePath, "definition", i+1, true, symbol)
						matched = true
					case meta.primary:
						recordMatch(candidatePath, "caller", i+1, false, symbol)
						matched = true
					case meta.callee && isDef:
						recordMatch(candidatePath, "callee", i+1, true, symbol)
						matched = true
					}
				}
			}
			if isTest && !matched && exactTest {
				anchorLine := firstDeclarationLine(lines)
				if anchorLine <= 0 {
					anchorLine = firstAnchorLine(lines, changedStemTerms(changed))
				}
				recordMatch(candidatePath, "test", anchorLine, false, "")
			}
		}
	}
	if skippedLargeScan > 0 {
		c.addLimitation(fmt.Sprintf("skipped %d related-context candidate file(s) larger than %d bytes", skippedLargeScan, limits.MaxFileBytes))
	}
	if skippedBinaryScan > 0 {
		c.addLimitation(fmt.Sprintf("skipped %d unreadable or binary related-context candidate file(s)", skippedBinaryScan))
	}
	if scanStopped != "" {
		c.addLimitation(scanStopped)
	}

	byCategory := make(map[string][]*fileMatch)
	for _, fm := range matches {
		category := "caller"
		switch {
		case fm.testPath:
			category = "test"
		case fm.configPath:
			category = "config"
		case fm.roles["definition"]:
			category = "definition"
		case fm.roles["callee"]:
			category = "callee"
		case fm.roles["caller"]:
			category = "caller"
		}
		byCategory[category] = append(byCategory[category], fm)
	}
	for _, list := range byCategory {
		sort.Slice(list, func(i, j int) bool { return list[i].path < list[j].path })
	}

	selected := make(map[string][]*fileMatch)
	selectedCounts := make(map[string]int)
	omitted := make(map[string]int)
	totalSelected := 0
	for _, cat := range categoryOrder {
		list := byCategory[cat.name]
		for _, fm := range list {
			if selectedCounts[cat.name] >= cat.cap || totalSelected >= limits.MaxRelatedFiles {
				omitted[cat.name]++
				continue
			}
			selected[cat.name] = append(selected[cat.name], fm)
			selectedCounts[cat.name]++
			totalSelected++
		}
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
	for _, cat := range categoryOrder {
		for _, fm := range selected[cat.name] {
			if remaining <= int64(len("repo:"+cat.name+":"+fm.path)) {
				truncatedByBytes = true
				omitted[cat.name]++
				selectedCounts[cat.name]--
				continue
			}
			block := c.renderFileBlock(ctx, treeLabel, cat.name, fm)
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
	coverage(selectedCounts, omitted, scanStopped, listTruncated, coverageAvailable)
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

func (c *collector) definitionRegexp(symbol string) *regexp.Regexp {
	if re, ok := c.defRegex[symbol]; ok {
		return re
	}
	re := definitionPattern(symbol)
	c.defRegex[symbol] = re
	return re
}

func (c *collector) renderFileBlock(ctx context.Context, treeLabel, category string, fm *fileMatch) review.LabeledText {
	var b strings.Builder
	fmt.Fprintf(&b, "Repository context source: %s\n", treeLabel)
	fmt.Fprintf(&b, "Path: %s\n", fm.path)
	fmt.Fprintf(&b, "Kind: %s\n", categoryLabel(category))
	if len(fm.symbols) > 0 {
		symbols := make([]string, 0, len(fm.symbols))
		for symbol := range fm.symbols {
			symbols = append(symbols, symbol)
		}
		sort.Strings(symbols)
		fmt.Fprintf(&b, "Matched: %s\n", truncateUTF8Bytes(strings.Join(symbols, ", "), 240))
	}
	b.WriteString("Excerpt:\n")
	snippets := c.extractSnippets(ctx, fm)
	if snippets.omittedAnchors > 0 {
		c.snippetAnchorTruncations++
		c.addLimitation(fmt.Sprintf("repository context for %s file %q omitted %d matched location(s) beyond the %d-snippet limit",
			category, fm.path, snippets.omittedAnchors, c.limits.MaxSnippetsPerFile))
	}
	if snippets.truncatedLines {
		c.snippetLineTruncations++
		c.addLimitation(fmt.Sprintf("repository context for %s file %q truncated excerpt output at the %d-line limit",
			category, fm.path, c.limits.MaxSnippetLines*2))
	}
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
	}
}

type snippetResult struct {
	lines          []string
	omittedAnchors int
	truncatedLines bool
}

func (c *collector) extractSnippets(ctx context.Context, fm *fileMatch) snippetResult {
	data, tooLarge, err := c.tree.Read(ctx, fm.path, c.limits.MaxFileBytes)
	if err != nil || tooLarge || !validText(data) {
		return snippetResult{lines: []string{"(file content unavailable)"}}
	}
	lines := splitSourceLines(data)
	if len(lines) == 0 {
		return snippetResult{}
	}
	anchors := append([]anchor(nil), fm.anchors...)
	sort.Slice(anchors, func(i, j int) bool { return anchors[i].line < anchors[j].line })
	// Deduplicate anchor lines, keeping the strongest (definition) flag.
	deduped := anchors[:0]
	for _, a := range anchors {
		if a.line < 1 {
			a.line = 1
		}
		if a.line > len(lines) {
			a.line = len(lines)
		}
		if len(deduped) > 0 && deduped[len(deduped)-1].line == a.line {
			if a.definition {
				deduped[len(deduped)-1].definition = true
			}
			continue
		}
		deduped = append(deduped, a)
	}
	result := snippetResult{}
	if len(deduped) > c.limits.MaxSnippetsPerFile {
		result.omittedAnchors = len(deduped) - c.limits.MaxSnippetsPerFile
		deduped = deduped[:c.limits.MaxSnippetsPerFile]
	}
	type lineRange struct{ start, end int } // 0-based inclusive
	var ranges []lineRange
	for _, a := range deduped {
		lineIdx := a.line - 1
		length := c.limits.MaxSnippetLines
		if !a.definition {
			length = minInt(6, c.limits.MaxSnippetLines)
		}
		start := lineIdx - 2
		if a.definition {
			start = lineIdx - 1
		}
		if start < 0 {
			start = 0
		}
		end := start + length - 1
		if end >= len(lines) {
			end = len(lines) - 1
		}
		if start > end {
			continue
		}
		ranges = append(ranges, lineRange{start: start, end: end})
	}
	if len(ranges) == 0 {
		return result
	}
	sort.Slice(ranges, func(i, j int) bool { return ranges[i].start < ranges[j].start })
	var merged []lineRange
	for _, r := range ranges {
		if len(merged) == 0 || r.start > merged[len(merged)-1].end+2 {
			merged = append(merged, r)
			continue
		}
		if r.end > merged[len(merged)-1].end {
			merged[len(merged)-1].end = r.end
		}
	}
	maxLines := c.limits.MaxSnippetLines * 2
	var out []string
	shown := 0
	for _, r := range merged {
		if shown > 0 {
			out = append(out, "...")
		}
		for i := r.start; i <= r.end; i++ {
			if shown >= maxLines {
				out = append(out, "[... more matches omitted ...]")
				result.lines = out
				result.truncatedLines = true
				return result
			}
			out = append(out, fmt.Sprintf("%d: %s", i+1, lines[i]))
			shown++
		}
	}
	result.lines = out
	return result
}

func firstDeclarationLine(lines []string) int {
	decls := extractDeclarations(lines)
	if len(decls) == 0 {
		return 0
	}
	return decls[0].Line
}

func firstAnchorLine(lines []string, terms []string) int {
	for i, line := range lines {
		for _, term := range terms {
			if term != "" && strings.Contains(strings.ToLower(line), term) {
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

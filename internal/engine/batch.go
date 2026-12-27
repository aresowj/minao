package engine

import (
	"fmt"
	"path"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/review"
)

const (
	// DefaultMaxRequests bounds model requests across all batches of one run.
	DefaultMaxRequests = 24
	// DefaultMaxTotalInputBytes bounds combined per-request input budgets.
	DefaultMaxTotalInputBytes int64 = 32 << 20
	// defaultMaxRequestBytes is used only when a route declares no input cap.
	defaultMaxRequestBytes int64 = 2 << 20
	batchHeaderLabel             = "review:batch"
	batchHeaderReserve           = int64(len(batchHeaderLabel) + 160)
)

type plannedUnit struct {
	unit         review.ReviewUnit
	fileKey      string
	weight       int64
	truncated    bool
	omitted      bool
	originalTrun bool
	index        int
}

type plannedBatch struct {
	Index          int
	Units          []review.ReviewUnit
	Attachments    []review.Attachment
	Context        review.ReviewContext
	EstimatedBytes int64
	FileKeys       []string
	unitIndexes    []int
}

type batchPlan struct {
	Batches            []plannedBatch
	Coverage           review.Coverage
	Limitations        []string
	MaxRequestBytes    int64
	MaxRequests        int
	MaxTotalInputBytes int64
	TotalInputBytes    int64
	SingleFull         bool
	HasUnits           bool
	omittedAttachments int
	filesByBatch       []map[string]bool
	reviewedFileSet    map[string]bool
	truncatedFileSet   map[string]bool
	batchesRun         int
}

func unitFileKey(u review.ReviewUnit) string {
	if value := strings.TrimSpace(u.Path); value != "" {
		return value
	}
	if value := strings.TrimSpace(u.Label); value != "" {
		return value
	}
	return strings.TrimSpace(u.ID)
}

func unitBlockWeight(unit review.ReviewUnit) int64 {
	return int64(len(unit.Label) + len(unit.Text) + 16)
}

func attachmentBlockWeight(a review.Attachment) int64 {
	return a.SizeBytes + int64(len(a.Name)+len(a.MediaType)+len(a.SHA256)+64)
}

func batchHeaderText(index, total, units int) string {
	return fmt.Sprintf("Batch %d of %d. Review only the material in this batch; other batches cover the remaining changed material.", index, total)
}

func unitSourceLabel(u review.ReviewUnit) string {
	if value := strings.TrimSpace(u.SourceLabel); value != "" {
		return value
	}
	return strings.TrimSpace(u.Label)
}

// baseMaterialContext strips unit-replaced text blocks and attachments so the
// fixed per-request overhead is measured without buffering full patches.
func baseMaterialContext(material review.ReviewContext) review.ReviewContext {
	replaced := make(map[string]bool, len(material.Units))
	for _, unit := range material.Units {
		if label := unitSourceLabel(unit); label != "" {
			replaced[label] = true
		}
	}
	shared := make([]review.LabeledText, 0, len(material.Text))
	for _, block := range material.Text {
		if replaced[block.Label] {
			continue
		}
		shared = append(shared, block)
	}
	return review.ReviewContext{
		Text:        shared,
		Workspace:   material.Workspace,
		Git:         cloneGitScope(material.Git),
		Limitations: append([]string(nil), material.Limitations...),
	}
}

func minimalStructuredEstimate(instructions string, material review.ReviewContext) int64 {
	base := baseMaterialContext(material)
	base.Text = nil
	return estimateInputBytes(instructions, base)
}

func fitSharedContext(material review.ReviewContext, instructions string, maxRequest int64, reserve int64) (review.ReviewContext, int64, bool, error) {
	base := baseMaterialContext(material)
	rawShared := base.Text
	base.Text = nil
	fixed := estimateInputBytes(instructions, base)
	if fixed+reserve > maxRequest {
		return review.ReviewContext{}, 0, false, review.WrapError(review.ClassInvalidRequest, "engine.batch",
			fmt.Errorf("review instructions and shared scope (%d bytes) exceed the %d-byte per-request limit", fixed, maxRequest))
	}
	remaining := maxRequest - fixed - reserve
	trimmed := false
	kept := make([]review.LabeledText, 0, len(rawShared))
	marker := "\n[... shared context truncated to fit request budget ...]"
	for _, block := range rawShared {
		cost := int64(len(block.Label) + len(block.Text) + 16)
		if cost <= remaining {
			kept = append(kept, block)
			remaining -= cost
			continue
		}
		trimmed = true
		avail := remaining - int64(len(block.Label)+16+len(marker))
		if avail > 32 {
			text := block.Text
			if int64(len(text)) > avail {
				text = text[:avail]
				for len(text) > 0 && !utf8.ValidString(text) {
					text = text[:len(text)-1]
				}
			}
			text += marker
			cost = int64(len(block.Label) + len(text) + 16)
			if cost <= remaining {
				kept = append(kept, review.LabeledText{Label: block.Label, Text: text})
				remaining -= cost
			}
		}
	}
	base.Text = kept
	return base, estimateInputBytes(instructions, base), trimmed, nil
}

func normalizedMaxRequests(opts RunOptions) int {
	if opts.MaxRequests > 0 {
		return opts.MaxRequests
	}
	return DefaultMaxRequests
}

func normalizedMaxTotalBytes(opts RunOptions) int64 {
	if opts.MaxTotalInputBytes > 0 {
		return opts.MaxTotalInputBytes
	}
	return DefaultMaxTotalInputBytes
}

func effectiveMaxRequestBytes(opts RunOptions, routeCap int64) int64 {
	limit := routeCap
	if limit <= 0 {
		limit = defaultMaxRequestBytes
	}
	if opts.MaxRequestBytes > 0 && opts.MaxRequestBytes < limit {
		limit = opts.MaxRequestBytes
	}
	return limit
}

type fileGroup struct {
	key       string
	order     int
	units     []*plannedUnit
	weight    int64
	truncated bool
}

func normalizeUnitPath(value string) string {
	value = strings.ReplaceAll(strings.TrimSpace(value), "\\", "/")
	value = strings.TrimPrefix(value, "./")
	value = path.Clean(value)
	if value == "." {
		return ""
	}
	return value
}

func buildFileGroups(material review.ReviewContext) ([]*fileGroup, []*plannedUnit) {
	units := make([]*plannedUnit, 0, len(material.Units))
	byKey := map[string]*fileGroup{}
	order := 0
	for i, unit := range material.Units {
		key := unitFileKey(unit)
		normKey := normalizeUnitPath(key)
		if normKey == "" {
			normKey = key
		}
		group := byKey[key]
		if group == nil {
			group = &fileGroup{key: key, order: order}
			order++
			byKey[key] = group
		}
		planned := &plannedUnit{
			unit:         unit,
			fileKey:      key,
			weight:       unitBlockWeight(unit),
			truncated:    unit.Truncated,
			originalTrun: unit.Truncated,
			index:        i,
		}
		units = append(units, planned)
		group.units = append(group.units, planned)
		group.weight += planned.weight
		if unit.Truncated {
			group.truncated = true
		}
	}
	groups := make([]*fileGroup, 0, len(byKey))
	for _, group := range byKey {
		groups = append(groups, group)
	}
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].order != groups[j].order {
			return groups[i].order < groups[j].order
		}
		return groups[i].key < groups[j].key
	})
	return groups, units
}

// dependencyEdges detects deterministic cross-file references using quoted
// paths/imports, relative includes, package-directory imports, and same-dir
// cohesion. It never consults target-controlled build files.
func dependencyEdges(groups []*fileGroup) map[string]map[string]bool {
	keys := make([]string, 0, len(groups))
	exact := map[string][]string{}
	stem := map[string][]string{}
	dirs := map[string][]string{}
	base := map[string][]string{}
	for _, g := range groups {
		key := normalizeUnitPath(g.key)
		if key == "" {
			key = g.key
		}
		keys = append(keys, g.key)
		exact[key] = append(exact[key], g.key)
		stem[strings.TrimSuffix(key, path.Ext(key))] = append(stem[strings.TrimSuffix(key, path.Ext(key))], g.key)
		dir := path.Dir(key)
		if dir == "." {
			dir = ""
		}
		dirs[dir] = append(dirs[dir], g.key)
		base[path.Base(key)] = append(base[path.Base(key)], g.key)
	}
	adj := map[string]map[string]bool{}
	add := func(a, b string) {
		if a == "" || b == "" || a == b {
			return
		}
		if adj[a] == nil {
			adj[a] = map[string]bool{}
		}
		adj[a][b] = true
		if adj[b] == nil {
			adj[b] = map[string]bool{}
		}
		adj[b][a] = true
	}
	// Same-directory cohesion keeps related files adjacent when they fit.
	byDir := map[string][]string{}
	for _, g := range groups {
		key := normalizeUnitPath(g.key)
		if key == "" {
			key = g.key
		}
		dir := path.Dir(key)
		if dir == "." {
			dir = ""
		}
		byDir[dir] = append(byDir[dir], g.key)
	}
	for _, members := range byDir {
		for i := 1; i < len(members); i++ {
			add(members[0], members[i])
		}
	}
	dirSet := func(token string) []string {
		token = strings.Trim(token, "/")
		if token == "" {
			return nil
		}
		parts := strings.Split(token, "/")
		var out []string
		for i := range parts {
			suffix := strings.Join(parts[i:], "/")
			if matches := exact[suffix]; len(matches) > 0 {
				out = append(out, matches...)
			}
			if matches := stem[strings.TrimSuffix(suffix, path.Ext(suffix))]; len(matches) > 0 {
				out = append(out, matches...)
			}
			if matches := dirs[suffix]; len(matches) > 0 {
				out = append(out, matches...)
			}
			if i == len(parts)-1 {
				if matches := base[suffix]; len(matches) > 0 {
					out = append(out, matches...)
				}
			}
		}
		return out
	}
	for _, g := range groups {
		key := normalizeUnitPath(g.key)
		if key == "" {
			key = g.key
		}
		dir := path.Dir(key)
		if dir == "." {
			dir = ""
		}
		seenTokens := map[string]bool{}
		for _, unit := range g.units {
			for _, token := range extractReferenceTokens(unit.unit.Text) {
				token = normalizeUnitPath(token)
				if token == "" || len(token) > 300 || seenTokens[token] {
					continue
				}
				seenTokens[token] = true
				// Resolve relative references against the containing file.
				if strings.HasPrefix(token, ".") || strings.HasPrefix(token, "/") {
					joined := strings.TrimPrefix(path.Clean(path.Join(dir, token)), "/")
					for _, match := range dirSet(joined) {
						add(g.key, match)
					}
				}
				for _, match := range dirSet(token) {
					add(g.key, match)
				}
			}
		}
	}
	return adj
}

func extractReferenceTokens(text string) []string {
	var tokens []string
	seen := map[string]bool{}
	addToken := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" || len(value) > 300 || strings.ContainsAny(value, "\r\n\t ") || strings.Contains(value, "://") {
			return
		}
		if !seen[value] {
			seen[value] = true
			tokens = append(tokens, value)
		}
	}
	const maxTokens = 128
	for i := 0; i < len(text) && len(tokens) < maxTokens; i++ {
		quote := text[i]
		if quote != '"' && quote != '\'' && quote != '`' {
			continue
		}
		j := i + 1
		for ; j < len(text) && j-i <= 300; j++ {
			if text[j] == quote {
				break
			}
			if text[j] == '\n' || text[j] == '\r' {
				break
			}
		}
		if j < len(text) && text[j] == quote && j > i+1 {
			addToken(text[i+1 : j])
			i = j
		}
	}
	// Angle-bracket includes and plain Python import lines.
	for _, line := range strings.Split(text, "\n") {
		if len(tokens) >= maxTokens {
			break
		}
		trimmed := strings.TrimSpace(line)
		if left := strings.IndexByte(trimmed, '<'); left >= 0 {
			if right := strings.IndexByte(trimmed[left+1:], '>'); right > 0 {
				addToken(trimmed[left+1 : left+1+right])
			}
		}
		for _, prefix := range []string{"import ", "from "} {
			if strings.HasPrefix(trimmed, prefix) {
				fields := strings.Fields(strings.TrimPrefix(trimmed, prefix))
				if len(fields) > 0 {
					addToken(strings.ReplaceAll(fields[0], ".", "/"))
				}
				break
			}
		}
	}
	return tokens
}

func unionKeys(groups []*fileGroup, adj map[string]map[string]bool) [][]*fileGroup {
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		p, ok := parent[x]
		if !ok || p == x {
			parent[x] = x
			return x
		}
		root := find(p)
		parent[x] = root
		return root
	}
	union := func(a, b string) {
		ra, rb := find(a), find(b)
		if ra == rb {
			return
		}
		// Deterministic root by lower sort key.
		if ra < rb {
			parent[rb] = ra
		} else {
			parent[ra] = rb
		}
	}
	for _, g := range groups {
		find(g.key)
		for other := range adj[g.key] {
			union(g.key, other)
		}
	}
	byRoot := map[string][]*fileGroup{}
	for _, g := range groups {
		root := find(g.key)
		byRoot[root] = append(byRoot[root], g)
	}
	roots := make([]string, 0, len(byRoot))
	for root := range byRoot {
		roots = append(roots, root)
	}
	sort.Slice(roots, func(i, j int) bool {
		return byRoot[roots[i]][0].order < byRoot[roots[j]][0].order
	})
	out := make([][]*fileGroup, 0, len(roots))
	for _, root := range roots {
		members := byRoot[root]
		sort.Slice(members, func(i, j int) bool { return members[i].order < members[j].order })
		out = append(out, members)
	}
	return out
}

func truncateUnitToFit(u review.ReviewUnit, maxWeight int64) (review.ReviewUnit, bool) {
	if unitBlockWeight(u) <= maxWeight {
		return u, true
	}
	marker := "\n[... unit truncated to fit request budget ...]\n"
	overhead := int64(len(u.Label) + len(marker) + 16)
	avail := maxWeight - overhead
	if avail < 32 {
		return review.ReviewUnit{}, false
	}
	text := u.Text
	if int64(len(text)) > avail {
		text = text[:avail]
		for len(text) > 0 && !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
	}
	u.Text = text + marker
	u.Truncated = true
	return u, true
}

type planItem struct {
	units       []*plannedUnit
	attachments []review.Attachment
	weight      int64
}

func itemWeight(units []*plannedUnit, attachments []review.Attachment) int64 {
	var total int64
	for _, u := range units {
		total += u.weight
	}
	for _, a := range attachments {
		total += attachmentBlockWeight(a)
	}
	return total
}

func planBatches(material review.ReviewContext, instructions string, opts RunOptions, routeCap int64) (*batchPlan, error) {
	maxRequest := effectiveMaxRequestBytes(opts, routeCap)
	maxRequests := normalizedMaxRequests(opts)
	maxTotal := normalizedMaxTotalBytes(opts)
	safetyMargin := maxRequest / 2048
	if safetyMargin > 1024 {
		safetyMargin = 1024
	}
	if safetyMargin < 64 {
		safetyMargin = 64
	}
	baseCtx, baseBytes, sharedTrimmed, err := fitSharedContext(material, instructions, maxRequest, batchHeaderReserve+safetyMargin)
	if err != nil {
		return nil, err
	}
	capacity := maxRequest - baseBytes - batchHeaderReserve - safetyMargin
	if capacity < 64 {
		return nil, review.WrapError(review.ClassInvalidRequest, "engine.batch",
			fmt.Errorf("per-request limit %d leaves no room for review material after %d bytes of instructions", maxRequest, baseBytes))
	}

	groups, units := buildFileGroups(material)
	adj := dependencyEdges(groups)
	components := unionKeys(groups, adj)

	var items []planItem
	for _, component := range components {
		componentWeight := int64(0)
		for _, g := range component {
			componentWeight += g.weight
		}
		if componentWeight <= capacity {
			var unitList []*plannedUnit
			for _, g := range component {
				unitList = append(unitList, g.units...)
			}
			items = append(items, planItem{units: unitList, weight: componentWeight})
			continue
		}
		for _, g := range component {
			if g.weight <= capacity {
				items = append(items, planItem{units: g.units, weight: g.weight})
				continue
			}
			// Split oversized file at hunk/unit boundaries, preserving order.
			var chunk []*plannedUnit
			var chunkWeight int64
			flush := func() {
				if len(chunk) > 0 {
					items = append(items, planItem{units: chunk, weight: chunkWeight})
					chunk = nil
					chunkWeight = 0
				}
			}
			for _, unit := range g.units {
				copyUnit := *unit
				if copyUnit.weight > capacity {
					trimmed, ok := truncateUnitToFit(copyUnit.unit, capacity)
					if !ok {
						copyUnit.omitted = true
						copyUnit.truncated = true
						copyUnit.unit.Truncated = true
						unit.omitted = true
						unit.truncated = true
						unit.unit.Truncated = true
						continue
					}
					copyUnit.unit = trimmed
					copyUnit.truncated = true
					copyUnit.weight = unitBlockWeight(trimmed)
					unit.truncated = true
					unit.unit = trimmed
					unit.unit.Truncated = true
					unit.weight = copyUnit.weight
				}
				if chunkWeight > 0 && chunkWeight+copyUnit.weight > capacity {
					flush()
				}
				chunk = append(chunk, &copyUnit)
				chunkWeight += copyUnit.weight
			}
			flush()
		}
	}

	type pendingBatch struct {
		units       []*plannedUnit
		attachments []review.Attachment
		weight      int64
	}
	var pending []pendingBatch
	var current pendingBatch
	flushBatch := func() {
		if len(current.units) == 0 && len(current.attachments) == 0 {
			return
		}
		pending = append(pending, current)
		current = pendingBatch{}
	}
	canOpen := func() bool {
		if len(pending) >= maxRequests {
			return false
		}
		est := baseBytes + batchHeaderReserve
		if len(pending) == 0 {
			return est <= maxTotal
		}
		return est <= maxTotal
	}
	totalPlannedEstimate := func() int64 {
		total := int64(0)
		for _, b := range pending {
			total += baseBytes + batchHeaderReserve + b.weight
		}
		return total
	}
	for _, item := range items {
		if len(current.units) > 0 || len(current.attachments) > 0 {
			if current.weight+item.weight > capacity {
				flushBatch()
				if !canOpen() {
					// Remaining items do not fit request or total budgets.
					markItemsOmitted(items, item)
					break
				}
			}
		}
		if len(current.units) == 0 && len(current.attachments) == 0 && len(pending) >= maxRequests {
			markItemsOmittedFrom(items, item)
			break
		}
		// Check total byte budget before adding to a batch.
		projected := totalPlannedEstimate() + baseBytes + batchHeaderReserve + current.weight + item.weight
		if projected > maxTotal {
			markItemOmitted(item)
			continue
		}
		current.units = append(current.units, item.units...)
		current.attachments = append(current.attachments, item.attachments...)
		current.weight += item.weight
	}
	flushBatch()

	// Distribute attachments after unit batches, respecting the same
	// per-request and total budgets. Unplaceable attachments are explicit
	// truncated coverage gaps rather than silent omissions.
	omittedAttachments := 0
	omittedAttachmentNames := make([]string, 0)
	pendingEstimate := func() int64 {
		total := int64(0)
		for _, b := range pending {
			total += baseBytes + batchHeaderReserve + b.weight
		}
		return total
	}
	for _, attachment := range material.Attachments {
		weight := attachmentBlockWeight(attachment)
		if weight > capacity {
			omittedAttachments++
			omittedAttachmentNames = append(omittedAttachmentNames, attachment.Name)
			continue
		}
		placed := false
		for i := range pending {
			if pending[i].weight+weight > capacity {
				continue
			}
			if pendingEstimate()+weight > maxTotal {
				continue
			}
			pending[i].attachments = append(pending[i].attachments, attachment)
			pending[i].weight += weight
			placed = true
			break
		}
		if placed {
			continue
		}
		if len(pending) < maxRequests && pendingEstimate()+baseBytes+batchHeaderReserve+weight <= maxTotal {
			pending = append(pending, pendingBatch{attachments: []review.Attachment{attachment}, weight: weight})
			continue
		}
		omittedAttachments++
		omittedAttachmentNames = append(omittedAttachmentNames, attachment.Name)
	}
	_ = omittedAttachmentNames

	// Build contexts and compute exact per-request estimates.
	plan := &batchPlan{
		MaxRequestBytes:    maxRequest,
		MaxRequests:        maxRequests,
		MaxTotalInputBytes: maxTotal,
		HasUnits:           len(material.Units) > 0,
		filesByBatch:       make([]map[string]bool, len(pending)),
		reviewedFileSet:    map[string]bool{},
		truncatedFileSet:   map[string]bool{},
	}
	totalBytes := int64(0)
	for i, pb := range pending {
		batch := plannedBatch{Index: i + 1}
		fileKeys := map[string]bool{}
		batchUnits := make([]review.ReviewUnit, 0, len(pb.units))
		for _, pu := range pb.units {
			if pu.omitted {
				continue
			}
			batchUnits = append(batchUnits, pu.unit)
			fileKeys[pu.fileKey] = true
			batch.unitIndexes = append(batch.unitIndexes, pu.index)
		}
		if len(batchUnits) == 0 && len(pb.attachments) == 0 {
			continue
		}
		batch.Units = batchUnits
		batch.Attachments = append([]review.Attachment(nil), pb.attachments...)
		ctx := review.ReviewContext{
			Text:        append([]review.LabeledText(nil), baseCtx.Text...),
			Attachments: append([]review.Attachment(nil), pb.attachments...),
			Workspace:   material.Workspace,
			Git:         cloneGitScope(material.Git),
			Limitations: append([]string(nil), material.Limitations...),
		}
		if len(pending) > 1 {
			ctx.Text = append([]review.LabeledText{{
				Label: batchHeaderLabel,
				Text:  batchHeaderText(i+1, len(pending), len(batchUnits)),
			}}, ctx.Text...)
		}
		for _, unit := range batchUnits {
			ctx.Text = append(ctx.Text, review.LabeledText{Label: unit.Label, Text: unit.Text})
		}
		batch.Context = ctx
		batch.EstimatedBytes = estimateInputBytes(instructions, ctx)
		if batch.EstimatedBytes > maxRequest {
			return nil, review.WrapError(review.ClassInvalidRequest, "engine.batch",
				fmt.Errorf("batch %d input (%d bytes) exceeds the %d-byte per-request limit", i+1, batch.EstimatedBytes, maxRequest))
		}
		batch.FileKeys = sortedKeys(fileKeys)
		plan.Batches = append(plan.Batches, batch)
		totalBytes += batch.EstimatedBytes
	}
	plan.TotalInputBytes = totalBytes

	// Coverage accounting: selected items partition into reviewed, failed, and
	// truncated. Excluded remains deliberate policy exclusions.
	selected := 0
	excluded := 0
	baseFailed := 0
	if material.Coverage != nil {
		selected = material.Coverage.Selected
		excluded = material.Coverage.Excluded
		baseFailed = material.Coverage.Failed
	}
	unitFileSet := map[string]bool{}
	for _, u := range units {
		unitFileSet[u.fileKey] = true
	}
	if selected < len(unitFileSet) {
		selected = len(unitFileSet)
	}
	structuralOmitted := selected - len(unitFileSet)
	if structuralOmitted < 0 {
		structuralOmitted = 0
	}
	if baseFailed > structuralOmitted {
		baseFailed = structuralOmitted
	}
	truncatedStructural := structuralOmitted - baseFailed
	if truncatedStructural > 0 {
		plan.truncatedFileSet["__structural_omitted__"] = true
	}
	// Files whose units were truncated/omitted during planning or collection.
	for _, u := range units {
		if u.truncated || u.omitted || u.originalTrun {
			plan.truncatedFileSet[u.fileKey] = true
		}
	}
	// Files scheduled in at least one batch and not truncated count reviewed.
	inBatch := map[string]bool{}
	for _, batch := range plan.Batches {
		for key := range batchFilesMap(batch) {
			inBatch[key] = true
		}
	}
	for key := range inBatch {
		if !plan.truncatedFileSet[key] {
			plan.reviewedFileSet[key] = true
		}
	}
	// Any unit file not in a batch is truncated (omitted by budget).
	for key := range unitFileSet {
		if !inBatch[key] {
			plan.truncatedFileSet[key] = true
			delete(plan.reviewedFileSet, key)
		}
	}
	for _, batch := range plan.Batches {
		plan.filesByBatch[batch.Index-1] = batchFilesMap(batch)
	}
	truncatedCount := truncatedStructural
	for key := range plan.truncatedFileSet {
		if key != "__structural_omitted__" {
			truncatedCount++
		}
	}
	plan.omittedAttachments = omittedAttachments
	if omittedAttachments > 0 {
		plan.Limitations = append(plan.Limitations,
			fmt.Sprintf("%d attachments could not fit within the request or total input budgets and were omitted", omittedAttachments))
	}
	plan.Coverage = review.Coverage{
		Selected:  selected + omittedAttachments,
		Reviewed:  len(plan.reviewedFileSet),
		Excluded:  excluded,
		Failed:    baseFailed,
		Truncated: truncatedCount + omittedAttachments,
	}
	if plan.Coverage.Truncated > 0 {
		plan.Limitations = append(plan.Limitations,
			fmt.Sprintf("review coverage is incomplete: %d of %d selected items were truncated or omitted before completion", plan.Coverage.Truncated, plan.Coverage.Selected))
	}
	if len(plan.Batches) == 0 {
		plan.Limitations = append(plan.Limitations, "no review batch fits within the request and input budgets")
	}

	// Preserve the exact original context for a single complete small review.
	if len(plan.Batches) == 1 {
		batch := &plan.Batches[0]
		allIncluded := len(batch.unitIndexes) == len(material.Units) && len(batch.Attachments) == len(material.Attachments)
		if allIncluded {
			truncatedAny := false
			for _, u := range units {
				if u.truncated || u.omitted || u.originalTrun {
					truncatedAny = true
					break
				}
			}
			if !truncatedAny && truncatedStructural == 0 && baseFailed == 0 && !sharedTrimmed {
				plan.SingleFull = true
				batch.Context = cloneReviewContext(material)
			}
		}
	}
	return plan, nil
}

func markItemOmitted(item planItem) {
	for _, u := range item.units {
		u.omitted = true
		u.truncated = true
		u.unit.Truncated = true
	}
}

func markItemsOmitted(items []planItem, from planItem) {
	found := false
	for _, item := range items {
		if !found {
			if samePlanItem(item, from) {
				found = true
			} else {
				continue
			}
		}
		markItemOmitted(item)
	}
}

func markItemsOmittedFrom(items []planItem, from planItem) {
	markItemsOmitted(items, from)
}

func samePlanItem(a, b planItem) bool {
	if len(a.units) != len(b.units) || len(a.attachments) != len(b.attachments) {
		return false
	}
	if len(a.units) > 0 {
		return a.units[0] == b.units[0]
	}
	if len(a.attachments) > 0 && len(b.attachments) > 0 {
		return a.attachments[0].Path == b.attachments[0].Path && a.attachments[0].Name == b.attachments[0].Name
	}
	return a.weight == b.weight
}

func batchFilesMap(batch plannedBatch) map[string]bool {
	out := make(map[string]bool, len(batch.Units))
	for _, unit := range batch.Units {
		out[unitFileKey(unit)] = true
	}
	return out
}

func sortedKeys(values map[string]bool) []string {
	out := make([]string, 0, len(values))
	for key := range values {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// finalizeCoverage moves files from reviewed to failed for batches that failed.
func (p *batchPlan) finalizeCoverage(failedBatches map[int]bool) review.Coverage {
	coverage := p.Coverage
	if p == nil {
		return coverage
	}
	if len(failedBatches) == 0 {
		return coverage
	}
	failedFiles := map[string]bool{}
	for batchIdx := range failedBatches {
		if batchIdx-1 < 0 || batchIdx-1 >= len(p.filesByBatch) {
			continue
		}
		for key := range p.filesByBatch[batchIdx-1] {
			failedFiles[key] = true
		}
	}
	for key := range failedFiles {
		if p.reviewedFileSet[key] {
			coverage.Reviewed--
			coverage.Failed++
		} else if p.truncatedFileSet[key] {
			coverage.Truncated--
			coverage.Failed++
		} else {
			coverage.Failed++
		}
	}
	if coverage.Reviewed < 0 {
		coverage.Reviewed = 0
	}
	if coverage.Truncated < 0 {
		coverage.Truncated = 0
	}
	return coverage
}

func (p *batchPlan) previewCoverage() review.Coverage {
	if p == nil {
		return review.Coverage{}
	}
	return p.Coverage
}

func (p *batchPlan) limitationList(extra []string) []string {
	if p == nil {
		return mergeUniqueStrings(nil, extra)
	}
	return mergeUniqueStrings(append(append([]string(nil), p.Limitations...), extra...), nil)
}

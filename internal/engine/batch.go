package engine

import (
	"fmt"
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
	AttachmentKeys []string
	unitIndexes    []int
}

type batchPlan struct {
	Batches               []plannedBatch
	Coverage              review.Coverage
	Limitations           []string
	MaxRequestBytes       int64
	MaxRequests           int
	MaxTotalInputBytes    int64
	TotalInputBytes       int64
	SingleFull            bool
	HasUnits              bool
	omittedAttachments    int
	filesByBatch          []map[string]bool
	attachmentsByBatch    []map[string]bool
	reviewedFileSet       map[string]bool
	reviewedAttachmentSet map[string]bool
	truncatedFileSet      map[string]bool
	batchesRun            int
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

func fitSharedContext(material review.ReviewContext, instructions string, maxRequest int64, reserve int64) (review.ReviewContext, int64, []string, error) {
	base := baseMaterialContext(material)
	rawShared := base.Text
	base.Text = nil
	fixed := estimateInputBytes(instructions, base)
	if fixed+reserve > maxRequest {
		return review.ReviewContext{}, 0, nil, review.WrapError(review.ClassInvalidRequest, "engine.batch",
			fmt.Errorf("review instructions and shared scope (%d bytes) exceed the %d-byte per-request limit", fixed, maxRequest))
	}
	remaining := maxRequest - fixed - reserve
	var trimmedLabels []string
	keptByIndex := make(map[int]review.LabeledText, len(rawShared))
	marker := "\n[... shared context truncated to fit request budget ...]"
	// Reserve the previous-review block in full first; it is required context
	// for incremental reviews and must never be truncated.
	previousCost := int64(0)
	for _, block := range rawShared {
		if block.Label == "pr:previous-review" {
			previousCost += int64(len(block.Label) + len(block.Text) + 16)
		}
	}
	if previousCost > remaining {
		return review.ReviewContext{}, 0, nil, review.WrapError(review.ClassInvalidRequest, "engine.batch",
			fmt.Errorf("previous review context (%d bytes) exceeds the %d-byte per-request budget and cannot be truncated", previousCost, remaining))
	}
	for i, block := range rawShared {
		if block.Label == "pr:previous-review" {
			keptByIndex[i] = block
			remaining -= int64(len(block.Label) + len(block.Text) + 16)
		}
	}
	for i, block := range rawShared {
		if block.Label == "pr:previous-review" {
			continue
		}
		cost := int64(len(block.Label) + len(block.Text) + 16)
		if cost <= remaining {
			keptByIndex[i] = block
			remaining -= cost
			continue
		}
		trimmedLabels = append(trimmedLabels, block.Label)
		const minMaterialCapacity = int64(256)
		avail := remaining - minMaterialCapacity - int64(len(block.Label)+16+len(marker))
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
				keptByIndex[i] = review.LabeledText{Label: block.Label, Text: text}
				remaining -= cost
			}
		}
	}
	kept := make([]review.LabeledText, 0, len(keptByIndex))
	for i := range rawShared {
		if block, ok := keptByIndex[i]; ok {
			kept = append(kept, block)
		}
	}
	base.Text = kept
	return base, estimateInputBytes(instructions, base), trimmedLabels, nil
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

func unitEvidenceRepresented(material review.ReviewContext) bool {
	if len(material.Units) == 0 {
		return true
	}
	blocks := textBlocksByLabel(material.Text)
	for _, unit := range material.Units {
		if !unitRepresentedInText(unit, blocks) {
			return false
		}
	}
	return true
}

// materialForUnbatchedExecution renders unit-only evidence into Text blocks so
// non-batched paths (legacy single execution and Action mode) receive the same
// patch evidence as batched execution.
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

func buildFileGroups(material review.ReviewContext) ([]*fileGroup, []*plannedUnit) {
	units := make([]*plannedUnit, 0, len(material.Units))
	byKey := map[string]*fileGroup{}
	order := 0
	for i, unit := range material.Units {
		key := unitFileKey(unit)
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
		return groups[i].order < groups[j].order
	})
	return groups, units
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
	baseCtx, baseBytes, sharedTrimmedLabels, err := fitSharedContext(material, instructions, maxRequest, batchHeaderReserve+safetyMargin)
	if err != nil {
		return nil, err
	}
	sharedTrimmed := len(sharedTrimmedLabels) > 0
	capacity := maxRequest - baseBytes - batchHeaderReserve - safetyMargin
	if capacity < 64 {
		return nil, review.WrapError(review.ClassInvalidRequest, "engine.batch",
			fmt.Errorf("per-request limit %d leaves no room for review material after %d bytes of instructions", maxRequest, baseBytes))
	}

	groups, units := buildFileGroups(material)

	var items []planItem
	for _, g := range groups {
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
			if unit.weight > capacity {
				trimmed, ok := truncateUnitToFit(unit.unit, capacity)
				if !ok {
					unit.omitted = true
					unit.truncated = true
					unit.unit.Truncated = true
					continue
				}
				unit.unit = trimmed
				unit.truncated = true
				unit.weight = unitBlockWeight(trimmed)
			}
			if chunkWeight > 0 && chunkWeight+unit.weight > capacity {
				flush()
			}
			chunk = append(chunk, unit)
			chunkWeight += unit.weight
		}
		flush()
	}

	type pendingBatch struct {
		units          []*plannedUnit
		attachments    []review.Attachment
		attachmentKeys []string
		weight         int64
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
	pendingEstimate := func() int64 {
		total := int64(0)
		for _, b := range pending {
			total += baseBytes + batchHeaderReserve + b.weight
		}
		return total
	}
	for idx, attachment := range material.Attachments {
		key := fmt.Sprintf("attachment#%d", idx)
		weight := attachmentBlockWeight(attachment)
		if weight > capacity {
			omittedAttachments++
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
			pending[i].attachmentKeys = append(pending[i].attachmentKeys, key)
			pending[i].weight += weight
			placed = true
			break
		}
		if placed {
			continue
		}
		if len(pending) < maxRequests && pendingEstimate()+baseBytes+batchHeaderReserve+weight <= maxTotal {
			pending = append(pending, pendingBatch{attachments: []review.Attachment{attachment}, attachmentKeys: []string{key}, weight: weight})
			continue
		}
		omittedAttachments++
	}

	// Build contexts and compute exact per-request estimates.
	plan := &batchPlan{
		MaxRequestBytes:       maxRequest,
		MaxRequests:           maxRequests,
		MaxTotalInputBytes:    maxTotal,
		HasUnits:              len(material.Units) > 0,
		filesByBatch:          make([]map[string]bool, len(pending)),
		attachmentsByBatch:    make([]map[string]bool, len(pending)),
		reviewedFileSet:       map[string]bool{},
		reviewedAttachmentSet: map[string]bool{},
		truncatedFileSet:      map[string]bool{},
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
		batch.AttachmentKeys = append([]string(nil), pb.attachmentKeys...)
		ctx := review.ReviewContext{
			Text:        append([]review.LabeledText(nil), baseCtx.Text...),
			Attachments: append([]review.Attachment(nil), pb.attachments...),
			Units:       append([]review.ReviewUnit(nil), batchUnits...),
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
	// truncated. Excluded remains deliberate policy exclusions. Pre-existing
	// collection failures/truncations are preserved independently of units.
	selected := 0
	excluded := 0
	priorFailed := 0
	priorTruncated := 0
	if material.Coverage != nil {
		selected = material.Coverage.Selected
		excluded = material.Coverage.Excluded
		priorFailed = material.Coverage.Failed
		priorTruncated = material.Coverage.Truncated
	}
	unitFileSet := map[string]bool{}
	originalUnitTruncatedSet := map[string]bool{}
	for _, u := range units {
		unitFileSet[u.fileKey] = true
		if u.originalTrun {
			originalUnitTruncatedSet[u.fileKey] = true
		}
	}
	attachmentCount := len(material.Attachments)
	minimumSelected := len(unitFileSet) + attachmentCount
	if selected < minimumSelected {
		selected = minimumSelected
	}
	structuralOmitted := selected - minimumSelected
	if structuralOmitted < 0 {
		structuralOmitted = 0
	}
	// Files whose units were truncated/omitted during planning or collection.
	for _, u := range units {
		if u.truncated || u.omitted || u.originalTrun {
			plan.truncatedFileSet[u.fileKey] = true
		}
	}
	// Files scheduled in at least one batch and not truncated count reviewed.
	inBatch := map[string]bool{}
	placedAttachments := map[string]bool{}
	for _, batch := range plan.Batches {
		for key := range batchFilesMap(batch) {
			inBatch[key] = true
		}
		for _, key := range batch.AttachmentKeys {
			placedAttachments[key] = true
			plan.reviewedAttachmentSet[key] = true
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
	for i, batch := range plan.Batches {
		plan.filesByBatch[i] = batchFilesMap(batch)
		plan.attachmentsByBatch[i] = make(map[string]bool, len(batch.AttachmentKeys))
		for _, key := range batch.AttachmentKeys {
			plan.attachmentsByBatch[i][key] = true
		}
	}
	plannedNewTruncated := 0
	for key := range plan.truncatedFileSet {
		if !originalUnitTruncatedSet[key] {
			plannedNewTruncated++
		}
	}
	structuralFailed := priorFailed
	if structuralFailed > structuralOmitted {
		structuralFailed = structuralOmitted
	}
	structuralTruncated := structuralOmitted - structuralFailed
	minTruncated := structuralTruncated + len(originalUnitTruncatedSet)
	baseTruncated := priorTruncated
	if baseTruncated < minTruncated {
		baseTruncated = minTruncated
	}
	finalFailed := priorFailed
	sharedTruncated := len(sharedTrimmedLabels)
	selected += sharedTruncated
	finalTruncated := baseTruncated + plannedNewTruncated
	if omittedAttachments > attachmentCount {
		omittedAttachments = attachmentCount
	}
	finalTruncated += omittedAttachments + sharedTruncated
	plan.omittedAttachments = omittedAttachments
	if omittedAttachments > 0 {
		plan.Limitations = append(plan.Limitations,
			fmt.Sprintf("%d attachments could not fit within the request or total input budgets and were omitted", omittedAttachments))
	}
	if sharedTruncated > 0 {
		plan.Limitations = append(plan.Limitations,
			fmt.Sprintf("%d shared review context block(s) (%s) were truncated to fit the request budget", sharedTruncated, strings.Join(sharedTrimmedLabels, ", ")))
	}
	reviewedCount := len(plan.reviewedFileSet) + len(placedAttachments)
	maxReviewed := selected - finalFailed - finalTruncated
	if maxReviewed < 0 {
		maxReviewed = 0
	}
	if reviewedCount > maxReviewed {
		reviewedCount = maxReviewed
	}
	plan.Coverage = review.Coverage{
		Selected:  selected,
		Reviewed:  reviewedCount,
		Excluded:  excluded,
		Failed:    finalFailed,
		Truncated: finalTruncated,
	}
	if plan.Coverage.Truncated > 0 {
		plan.Limitations = append(plan.Limitations,
			fmt.Sprintf("review coverage is incomplete: %d of %d selected items were truncated or omitted before completion", plan.Coverage.Truncated, plan.Coverage.Selected))
	}
	if plan.Coverage.Failed > 0 {
		plan.Limitations = append(plan.Limitations,
			fmt.Sprintf("review coverage is incomplete: %d of %d selected items failed before completion", plan.Coverage.Failed, plan.Coverage.Selected))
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
			if !truncatedAny && structuralOmitted == 0 && priorFailed == 0 && priorTruncated == 0 && !sharedTrimmed && unitEvidenceRepresented(material) {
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
	failedAttachments := map[string]bool{}
	for batchIdx := range failedBatches {
		if batchIdx-1 < 0 || batchIdx-1 >= len(p.filesByBatch) {
			continue
		}
		for key := range p.filesByBatch[batchIdx-1] {
			failedFiles[key] = true
		}
		if batchIdx-1 < len(p.attachmentsByBatch) {
			for key := range p.attachmentsByBatch[batchIdx-1] {
				failedAttachments[key] = true
			}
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
	for key := range failedAttachments {
		if p.reviewedAttachmentSet[key] {
			coverage.Reviewed--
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

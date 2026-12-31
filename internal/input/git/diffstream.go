package git

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/input/privacy"
	"github.com/aresowj/minao/internal/review"
)

const (
	// DefaultMaxChangedFiles bounds the number of changed files collected into
	// structured review units. Larger selections are reported as truncated
	// coverage instead of silently disappearing.
	DefaultMaxChangedFiles = 2000
	// DefaultMaxTotalPatchBytes bounds total structured patch evidence held in
	// memory for one collection.
	DefaultMaxTotalPatchBytes int64 = 16 << 20
	// DefaultMaxHunkBytes bounds one collected hunk (or file header) so a
	// single oversized file cannot be buffered unbounded.
	DefaultMaxHunkBytes int64 = 128 << 10
	// DefaultMaxLegacyDiffBytes bounds the legacy joined patch string. Above
	// this size structured units carry the evidence and Diff is left empty.
	DefaultMaxLegacyDiffBytes int64 = 1 << 20
	// DefaultMaxStatBytes bounds git diff --stat output.
	DefaultMaxStatBytes int64 = 1 << 20
	// DefaultMaxNameStatusBytes bounds git diff --name-status output.
	DefaultMaxNameStatusBytes int64 = 8 << 20
)

func (o DiffOptions) normalized() DiffOptions {
	if o.MaxFiles == 0 {
		o.MaxFiles = DefaultMaxChangedFiles
	}
	if o.MaxTotalPatchBytes == 0 {
		o.MaxTotalPatchBytes = DefaultMaxTotalPatchBytes
	}
	if o.MaxHunkBytes == 0 {
		o.MaxHunkBytes = DefaultMaxHunkBytes
	}
	if o.MaxLegacyDiffBytes == 0 {
		o.MaxLegacyDiffBytes = DefaultMaxLegacyDiffBytes
	}
	return o
}

func validateDiffBounds(op string, o DiffOptions) error {
	for _, check := range []struct {
		name  string
		value int64
	}{
		{"MaxFiles", int64(o.MaxFiles)},
		{"MaxTotalPatchBytes", o.MaxTotalPatchBytes},
		{"MaxHunkBytes", o.MaxHunkBytes},
		{"MaxLegacyDiffBytes", o.MaxLegacyDiffBytes},
	} {
		if check.value < 0 {
			return review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("diff %s must not be negative", check.name))
		}
	}
	return nil
}

// limitedBuffer keeps at most max bytes and records truncation. It never
// returns a write error so callers can inspect the bounded prefix.
type limitedBuffer struct {
	buf        bytes.Buffer
	max        int64
	truncated  bool
	onTruncate func()
}

func (b *limitedBuffer) markTruncated() {
	if b.truncated {
		return
	}
	b.truncated = true
	if b.onTruncate != nil {
		b.onTruncate()
	}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.max <= 0 {
		if len(p) > 0 {
			b.markTruncated()
		}
		return len(p), nil
	}
	remaining := b.max - int64(b.buf.Len())
	if remaining <= 0 {
		if len(p) > 0 {
			b.markTruncated()
		}
		return len(p), nil
	}
	if int64(len(p)) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.markTruncated()
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) Bytes() []byte  { return b.buf.Bytes() }
func (b *limitedBuffer) String() string { return b.buf.String() }

// runBounded executes git with bounded stdout capture. When output exceeds max
// bytes the child process is canceled and the bounded prefix is returned.
func (r *gitRepo) runBounded(ctx context.Context, stdin []byte, env map[string]string, max int64, args ...string) ([]byte, bool, error) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", r.gitArgs(args...)...)
	cmd.Env = gitEnvironment(env)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out := &limitedBuffer{max: max, onTruncate: cancel}
	stderr := &limitedBuffer{max: 4096}
	cmd.Stdout = out
	cmd.Stderr = stderr
	err := cmd.Run()
	if out.truncated {
		return out.Bytes(), true, nil
	}
	if err != nil {
		if ctx.Err() != nil {
			return out.Bytes(), false, ctx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return out.Bytes(), false, fmt.Errorf("git exited with status %d: %s", exitErr.ExitCode(), strings.TrimSpace(stderr.String()))
		}
		return out.Bytes(), false, err
	}
	return out.Bytes(), false, nil
}

func (r *gitRepo) gitArgs(args ...string) []string {
	fullArgs := make([]string, 0, 6+len(args))
	fullArgs = append(fullArgs, "--no-optional-locks", "--no-pager", "-C", r.dir, "-c", "core.fsmonitor=false")
	return append(fullArgs, args...)
}

// lineReader reads lines with a hard byte cap per line, draining any excess
// without buffering it. A truncated line is still returned as a prefix.
type lineReader struct {
	r        *bufio.Reader
	maxBytes int
}

func newLineReader(r io.Reader, maxBytes int) *lineReader {
	if maxBytes < 1 {
		maxBytes = 1
	}
	return &lineReader{r: bufio.NewReaderSize(r, 32*1024), maxBytes: maxBytes}
}

func (lr *lineReader) next() (string, bool, error) {
	var buf bytes.Buffer
	truncated := false
	for {
		fragment, err := lr.r.ReadSlice('\n')
		if len(fragment) > 0 {
			remaining := lr.maxBytes - buf.Len()
			if remaining > 0 {
				take := fragment
				if len(take) > remaining {
					take = take[:remaining]
					truncated = true
				}
				_, _ = buf.Write(take)
			} else {
				truncated = true
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF {
			if buf.Len() == 0 && !truncated {
				return "", false, io.EOF
			}
			return buf.String(), truncated, nil
		}
		if err != nil {
			return buf.String(), truncated, err
		}
		return buf.String(), truncated, nil
	}
}

const hunkTruncatedMarker = "\n[... hunk truncated by collection limit ...]\n"

var hunkHeaderPattern = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@(.*)$`)

func parseHunkHeaderLine(line string) (oldStart, oldCount, newStart, newCount int, suffix string, ok bool) {
	trimmed := strings.TrimRight(line, "\r\n")
	match := hunkHeaderPattern.FindStringSubmatch(trimmed)
	if match == nil {
		return 0, 0, 0, 0, "", false
	}
	parse := func(value string, fallback int) int {
		if value == "" {
			return fallback
		}
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return fallback
		}
		return parsed
	}
	oldStart, _ = strconv.Atoi(match[1])
	oldCount = parse(match[2], 1)
	newStart, _ = strconv.Atoi(match[3])
	newCount = parse(match[4], 1)
	return oldStart, oldCount, newStart, newCount, match[5], true
}

func hunkLineCounts(line string) (oldLines, newLines int) {
	if strings.HasPrefix(line, `\`) {
		return 0, 0
	}
	if strings.HasPrefix(line, "+") {
		return 0, 1
	}
	if strings.HasPrefix(line, "-") {
		return 1, 0
	}
	return 1, 1
}

type patchHunk struct {
	body          strings.Builder
	bytes         int64
	truncated     bool
	continued     bool
	oldStart      int
	newStart      int
	oldEmptyStart int
	newEmptyStart int
	oldCount      int
	newCount      int
	suffix        string
}

func (h *patchHunk) headerLine() string {
	oldStart := h.oldStart
	if h.oldCount == 0 {
		oldStart = h.oldEmptyStart
	}
	newStart := h.newStart
	if h.newCount == 0 {
		newStart = h.newEmptyStart
	}
	return fmt.Sprintf("@@ -%d,%d +%d,%d @@%s", oldStart, h.oldCount, newStart, h.newCount, h.suffix)
}

func (h *patchHunk) totalBytes() int64 {
	total := int64(len(h.headerLine())+1) + h.bytes
	if h.truncated {
		total += int64(len(hunkTruncatedMarker))
	}
	return total
}

func (h *patchHunk) render() string {
	var b strings.Builder
	b.WriteString(h.headerLine())
	b.WriteByte('\n')
	b.WriteString(h.body.String())
	if h.truncated {
		b.WriteString(hunkTruncatedMarker)
	}
	return b.String()
}

type patchChunk struct {
	change       Change
	header       strings.Builder
	headerBytes  int64
	headerTrunc  bool
	hunks        []*patchHunk
	inHunk       bool
	contentTrunc bool

	hunkOldStart int
	hunkNewStart int
	hunkOldCount int
	hunkNewCount int
	hunkSuffix   string
	consumedOld  int
	consumedNew  int
}

func (c *patchChunk) appendHeader(line string, max int64, lineTruncated bool) {
	if c.headerTrunc {
		return
	}
	if lineTruncated {
		c.headerTrunc = true
	}
	remaining := max - c.headerBytes
	if remaining <= 0 {
		c.headerTrunc = true
		return
	}
	text := line
	if int64(len(text)) > remaining {
		text = text[:remaining]
		c.headerTrunc = true
	}
	_, _ = c.header.WriteString(text)
	c.headerBytes += int64(len(text))
	if c.headerTrunc {
		_, _ = c.header.WriteString("\n[... diff header truncated by collection limit ...]\n")
	}
}

func (c *patchChunk) newHunkSegment() *patchHunk {
	h := &patchHunk{}
	c.hunks = append(c.hunks, h)
	c.inHunk = true
	return h
}

func appendHunkText(h *patchHunk, line string, max int64, lineTruncated bool) {
	if lineTruncated {
		h.truncated = true
	}
	wasTruncated := h.truncated
	remaining := max - h.totalBytes()
	if remaining <= 0 {
		h.truncated = true
		return
	}
	if int64(len(line)) > remaining {
		avail := remaining
		if !wasTruncated {
			avail -= int64(len(hunkTruncatedMarker))
			if avail < 0 {
				avail = 0
			}
		}
		if avail > 0 {
			text := line[:avail]
			for len(text) > 0 && !utf8.ValidString(text) {
				text = text[:len(text)-1]
			}
			_, _ = h.body.WriteString(text)
			h.bytes += int64(len(text))
		}
		h.truncated = true
		return
	}
	_, _ = h.body.WriteString(line)
	h.bytes += int64(len(line))
}

func (c *patchChunk) segmentStarts(consumedOld, consumedNew int) (oldStart, newStart, oldEmpty, newEmpty int) {
	if c.hunkOldCount == 0 {
		oldStart = c.hunkOldStart
		oldEmpty = c.hunkOldStart
	} else {
		oldStart = c.hunkOldStart + consumedOld
		oldEmpty = oldStart - 1
		if oldEmpty < 0 {
			oldEmpty = 0
		}
	}
	if c.hunkNewCount == 0 {
		newStart = c.hunkNewStart
		newEmpty = c.hunkNewStart
	} else {
		newStart = c.hunkNewStart + consumedNew
		newEmpty = newStart - 1
		if newEmpty < 0 {
			newEmpty = 0
		}
	}
	return oldStart, newStart, oldEmpty, newEmpty
}

func (c *patchChunk) startHunk(line string, max int64, lineTruncated bool) {
	oldStart, oldCount, newStart, newCount, suffix, ok := parseHunkHeaderLine(line)
	if !ok {
		oldStart, newStart, oldCount, newCount, suffix = 1, 1, 0, 0, ""
	}
	c.hunkOldStart = oldStart
	c.hunkNewStart = newStart
	c.hunkOldCount = oldCount
	c.hunkNewCount = newCount
	c.hunkSuffix = suffix
	c.consumedOld = 0
	c.consumedNew = 0
	h := c.newHunkSegment()
	h.oldStart, h.newStart, h.oldEmptyStart, h.newEmptyStart = c.segmentStarts(0, 0)
	h.suffix = suffix
	if lineTruncated {
		h.truncated = true
	}
}

func (c *patchChunk) appendHunk(line string, max int64, lineTruncated bool) {
	if len(c.hunks) == 0 {
		return
	}
	h := c.hunks[len(c.hunks)-1]
	if h.bytes > 0 && h.totalBytes()+int64(len(line)) > max {
		// Keep large hunks reviewable by continuing them in bounded segments
		// with adjusted old/new line coordinates for the remaining lines.
		h = c.newHunkSegment()
		h.continued = true
		h.oldStart, h.newStart, h.oldEmptyStart, h.newEmptyStart = c.segmentStarts(c.consumedOld, c.consumedNew)
		h.suffix = c.hunkSuffix
	}
	oldLines, newLines := hunkLineCounts(line)
	h.oldCount += oldLines
	h.newCount += newLines
	appendHunkText(h, line, max, lineTruncated)
	c.consumedOld += oldLines
	c.consumedNew += newLines
}

func (c *patchChunk) markTruncated() {
	c.contentTrunc = true
	if c.inHunk && len(c.hunks) > 0 {
		h := c.hunks[len(c.hunks)-1]
		h.truncated = true
	} else if !c.headerTrunc && c.header.Len() > 0 {
		c.headerTrunc = true
		_, _ = c.header.WriteString("\n[... diff header truncated by collection limit ...]\n")
	}
}

func truncateUnitText(text string, remaining int64) string {
	if remaining <= 0 {
		return ""
	}
	if int64(len(text)) <= remaining {
		return text
	}
	text = text[:remaining]
	for len(text) > 0 && !utf8.ValidString(text) {
		text = text[:len(text)-1]
	}
	return text
}

// unitsWithin emits complete unit texts up to remaining bytes and reports
// whether the stored-evidence budget forced truncation. A truncated final unit
// is marked so the file becomes a coverage gap.
func (c *patchChunk) unitsWithin(opts DiffOptions, remaining int64) ([]review.ReviewUnit, int64, bool) {
	path := c.change.Path
	if strings.TrimSpace(path) == "" {
		path = parseDiffPath(c.header.String())
	}
	if strings.TrimSpace(path) == "" {
		path = "unknown"
	}
	header := c.header.String()
	if len(c.hunks) == 0 {
		text := header
		truncated := c.headerTrunc || c.contentTrunc
		budgetTruncated := false
		if strings.TrimSpace(text) == "" {
			text = fmt.Sprintf("diff --git a/%s b/%s\n", path, path)
		}
		if int64(len(text)) > remaining {
			text = truncateUnitText(text, remaining)
			truncated = true
			budgetTruncated = true
		}
		if strings.TrimSpace(text) == "" {
			return nil, 0, true
		}
		return []review.ReviewUnit{{
			ID:          path,
			Label:       "git:diff:" + path,
			SourceLabel: "git:diff",
			Path:        path,
			Kind:        "file",
			Text:        text,
			Index:       1,
			Count:       1,
			Truncated:   truncated,
		}}, int64(len(text)), budgetTruncated
	}
	units := make([]review.ReviewUnit, 0, len(c.hunks))
	used := int64(0)
	budgetTruncated := false
	for i, h := range c.hunks {
		text := header + h.render()
		kind := "file"
		if len(c.hunks) > 1 {
			kind = "hunk"
		}
		unitTruncated := c.headerTrunc || h.truncated || c.contentTrunc
		if used+int64(len(text)) > remaining {
			if len(units) == 0 {
				text = truncateUnitText(text, remaining)
				if strings.TrimSpace(text) == "" {
					return nil, 0, true
				}
				unitTruncated = true
			} else {
				last := &units[len(units)-1]
				last.Truncated = true
				// Update the unit already accounted in used if its metadata grew
				// only by the marker field; text itself stays unchanged.
				budgetTruncated = true
				break
			}
			budgetTruncated = true
		}
		units = append(units, review.ReviewUnit{
			ID:          fmt.Sprintf("%s#%d", path, i+1),
			Label:       fmt.Sprintf("git:diff:%s#%d", path, i+1),
			SourceLabel: "git:diff",
			Path:        path,
			Kind:        kind,
			Text:        text,
			Index:       i + 1,
			Count:       len(c.hunks),
			Truncated:   unitTruncated,
		})
		used += int64(len(text))
		if budgetTruncated {
			break
		}
	}
	return units, used, budgetTruncated
}

func parseDiffPath(header string) string {
	line := header
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = line[:idx]
	}
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "diff --git ") {
		return ""
	}
	rest := strings.TrimPrefix(line, "diff --git ")
	// Prefer the b/ destination path when it can be identified.
	if idx := strings.LastIndex(rest, " b/"); idx >= 0 {
		path := strings.TrimSpace(rest[idx+3:])
		return strings.Trim(path, "\"")
	}
	fields := strings.Fields(rest)
	if len(fields) >= 2 {
		return strings.TrimPrefix(strings.Trim(fields[1], "\""), "b/")
	}
	return ""
}

func (r *gitRepo) collectPatch(ctx context.Context, op string, mode diffMode, base, head string, opts DiffOptions, env map[string]string, changes []Change, targetPaths []string, coverage *review.Coverage) (string, []review.ReviewUnit, []string, error) {
	opts = opts.normalized()
	pathspecs := exclusionPathspecs(opts)
	args := []string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "-M"}
	if mode == diffIndex {
		args = append(args, "--cached")
	}
	switch mode {
	case diffRange:
		args = append(args, base, head)
	case diffIndex, diffWorktree:
		args = append(args, base)
	}
	if len(targetPaths) > 0 {
		args = append(args, "--")
		for _, targetPath := range targetPaths {
			args = append(args, ":(literal)"+targetPath)
		}
	} else if len(pathspecs) > 0 {
		args = append(args, "--")
		args = append(args, pathspecs...)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", r.gitArgs(args...)...)
	cmd.Env = gitEnvironment(env)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", nil, nil, review.WrapError(review.ClassUnavailable, op, err)
	}
	stderr := &limitedBuffer{max: 4096}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return "", nil, nil, review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
		}
		return "", nil, nil, review.WrapError(review.ClassUnavailable, op, err)
	}

	maxLine := int(opts.MaxHunkBytes)
	if maxLine < 256 {
		maxLine = 256
	}
	reader := newLineReader(stdout, maxLine)
	var masker privacy.DiffRedactor
	var redacted bool
	var (
		units         []review.ReviewUnit
		legacy        strings.Builder
		legacyOmitted bool
		collected     int64
		stored        int64
		fileIdx       int
		current       *patchChunk
		stop          bool
		stopByBytes   bool
		parseErr      error
	)
	appendLegacy := func(line string) {
		if legacyOmitted {
			return
		}
		if int64(legacy.Len())+int64(len(line)) > opts.MaxLegacyDiffBytes {
			legacyOmitted = true
			legacy.Reset()
			return
		}
		legacy.WriteString(line)
	}
	finalize := func() {
		if current == nil {
			return
		}
		fileUnits, used, truncated := current.unitsWithin(opts, opts.MaxTotalPatchBytes-stored)
		if used > 0 {
			stored += used
		}
		units = append(units, fileUnits...)
		if truncated {
			stop = true
			stopByBytes = true
			cancel()
		}
		current = nil
	}
	changeFor := func(idx int) Change {
		if idx >= 0 && idx < len(changes) {
			return changes[idx]
		}
		return Change{}
	}

	for {
		line, lineTruncated, readErr := reader.next()
		if readErr != nil && readErr != io.EOF {
			parseErr = readErr
			break
		}
		if readErr == io.EOF && line == "" && !lineTruncated {
			break
		}
		if !stop && int64(len(line)) > opts.MaxTotalPatchBytes-collected {
			stop = true
			stopByBytes = true
			// A next-file header over budget means the prior file is already
			// complete; only mark a file truncated when its own line fails.
			if current != nil && !strings.HasPrefix(line, "diff --git ") {
				current.markTruncated()
			}
			cancel()
			break
		}
		if !stop {
			collected += int64(len(line))
		}
		if strings.HasPrefix(line, "diff --git ") {
			finalize()
			if stop {
				break
			}
			if fileIdx >= len(changes) {
				stop = true
				cancel()
				break
			}
			current = &patchChunk{change: changeFor(fileIdx)}
			fileIdx++
		}
		if current == nil {
			if readErr == io.EOF {
				break
			}
			continue
		}
		// Mask before splitting hunks so a continuation never loses block state.
		if strings.HasPrefix(line, "diff --git ") {
			masker = privacy.DiffRedactor{}
		}
		if masked, changed := masker.Line(line, lineTruncated); changed {
			line = masked
			redacted = true
		}
		appendLegacy(line)
		switch {
		case strings.HasPrefix(line, "@@ "):
			current.startHunk(line, opts.MaxHunkBytes, lineTruncated)
		case current.inHunk:
			current.appendHunk(line, opts.MaxHunkBytes, lineTruncated)
		default:
			current.appendHeader(line, opts.MaxHunkBytes, lineTruncated)
		}
		if readErr == io.EOF {
			break
		}
	}
	finalize()

	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return "", nil, nil, review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
	}
	if parseErr != nil && !stop {
		return "", nil, nil, review.WrapError(review.ClassUnavailable, op, parseErr)
	}
	if waitErr != nil && !stop {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			return "", nil, nil, review.WrapError(review.ClassUnavailable, op,
				fmt.Errorf("git exited with status %d: %s", exitErr.ExitCode(), strings.TrimSpace(stderr.String())))
		}
		return "", nil, nil, review.WrapError(review.ClassUnavailable, op, waitErr)
	}

	diff := ""
	if !legacyOmitted {
		diff = strings.TrimRight(legacy.String(), "\r\n")
	}
	var limitations []string
	if redacted {
		limitations = append(limitations, "redacted sensitive content in Git diff")
	}
	truncatedFiles := map[string]bool{}
	for _, unit := range units {
		if unit.Truncated {
			truncatedFiles[unitFileKey(unit)] = true
		}
	}
	unitFiles := map[string]bool{}
	for _, unit := range units {
		unitFiles[unitFileKey(unit)] = true
	}
	if coverage != nil {
		structural := coverage.Selected - len(unitFiles)
		if structural < 0 {
			structural = 0
		}
		coverage.Truncated += len(truncatedFiles) + structural
		if max := coverage.Selected - coverage.Failed; coverage.Truncated > max {
			coverage.Truncated = max
		}
		if coverage.Truncated < 0 {
			coverage.Truncated = 0
		}
		if len(truncatedFiles) > 0 || structural > 0 {
			limitations = append(limitations,
				fmt.Sprintf("git diff evidence was truncated for %d of %d selected changed files", len(truncatedFiles)+structural, coverage.Selected))
		}
	}
	if stop && stopByBytes {
		limitations = append(limitations, fmt.Sprintf("git diff collection stopped at the %d-byte patch limit", opts.MaxTotalPatchBytes))
	}
	return diff, units, uniqueStrings(limitations), nil
}

func unitFileKey(u review.ReviewUnit) string {
	if strings.TrimSpace(u.Path) != "" {
		return u.Path
	}
	return u.Label
}

func uniqueStrings(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

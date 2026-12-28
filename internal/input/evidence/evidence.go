// Package evidence converts explicitly supplied lint, test, and SARIF reports
// into bounded untrusted review context. Evidence is read from explicit local
// paths, filtered to changed files when available, and never treated as
// trusted instructions.
package evidence

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/input/repoctx"
	"github.com/aresowj/minao/internal/review"
)

const (
	DefaultMaxFileBytes   int64 = 512 * 1024
	DefaultMaxTotalBytes  int64 = 64 * 1024
	DefaultMaxResults           = 20
	DefaultMaxLines             = 80
	DefaultMaxLineBytes         = 400
	defaultMaxLimitations       = 24
)

// Limits bounds evidence parsing and rendered output. Zero values select
// defaults; negative values are rejected.
type Limits struct {
	MaxFileBytes  int64
	MaxTotalBytes int64
	MaxResults    int
	MaxLines      int
	MaxLineBytes  int
}

// DefaultLimits returns the default evidence bounds.
func DefaultLimits() Limits {
	return Limits{
		MaxFileBytes:  DefaultMaxFileBytes,
		MaxTotalBytes: DefaultMaxTotalBytes,
		MaxResults:    DefaultMaxResults,
		MaxLines:      DefaultMaxLines,
		MaxLineBytes:  DefaultMaxLineBytes,
	}
}

// Validate rejects negative limits.
func (l Limits) Validate() error {
	for _, check := range []struct {
		name  string
		value int64
	}{
		{"MaxFileBytes", l.MaxFileBytes},
		{"MaxTotalBytes", l.MaxTotalBytes},
		{"MaxResults", int64(l.MaxResults)},
		{"MaxLines", int64(l.MaxLines)},
		{"MaxLineBytes", int64(l.MaxLineBytes)},
	} {
		if check.value < 0 {
			return fmt.Errorf("evidence limits.%s must not be negative", check.name)
		}
	}
	return nil
}

func (l Limits) normalized() Limits {
	d := DefaultLimits()
	if l.MaxFileBytes == 0 {
		l.MaxFileBytes = d.MaxFileBytes
	}
	if l.MaxTotalBytes == 0 {
		l.MaxTotalBytes = d.MaxTotalBytes
	}
	if l.MaxResults == 0 {
		l.MaxResults = d.MaxResults
	}
	if l.MaxLines == 0 {
		l.MaxLines = d.MaxLines
	}
	if l.MaxLineBytes == 0 {
		l.MaxLineBytes = d.MaxLineBytes
	}
	return l
}

// Options configures evidence collection.
type Options struct {
	Paths        []string
	ChangedFiles []string
	Limits       Limits
	// Root confines symlink targets followed while reading evidence. Empty
	// uses the process working directory; a symlink escaping this root is
	// rejected before opening its target.
	Root string
}

// Result is bounded evidence material.
type Result struct {
	Blocks      []review.LabeledText
	Limitations []string
}

// Wrap returns an InputSource that appends evidence blocks to base. Evidence
// failures degrade to limitations except cancellation and invalid requests.
func Wrap(base review.InputSource, opts Options) review.InputSource {
	if len(opts.Paths) == 0 {
		return base
	}
	return evidenceSource{base: base, opts: opts}
}

type evidenceSource struct {
	base review.InputSource
	opts Options
}

func (s evidenceSource) Collect(ctx context.Context, request review.ReviewRequest) (review.ReviewContext, error) {
	if s.base == nil {
		return review.ReviewContext{}, review.WrapError(review.ClassInternal, "evidence.source", errors.New("base input source is nil"))
	}
	collected, err := s.base.Collect(ctx, request)
	if err != nil {
		return review.ReviewContext{}, err
	}
	result, err := Collect(ctx, s.opts)
	if err != nil {
		return review.ReviewContext{}, err
	}
	collected.Text = append(collected.Text, result.Blocks...)
	collected.Limitations = append(collected.Limitations, result.Limitations...)
	if err := collected.Validate(); err != nil {
		return review.ReviewContext{}, review.WrapError(review.ClassInvalidRequest, "evidence.source", err)
	}
	return collected, nil
}

// Collect reads and summarizes explicit evidence files.
func Collect(ctx context.Context, opts Options) (Result, error) {
	const op = "evidence.Collect"
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Result{}, review.WrapError(review.ErrorClassOf(err), op, err)
	}
	if err := opts.Limits.Validate(); err != nil {
		return Result{}, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	limits := opts.Limits.normalized()
	allowedRoots, err := evidenceAllowedRoots(opts.Root)
	if err != nil {
		return Result{}, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	var changed []string
	changedSeen := make(map[string]bool)
	for _, raw := range opts.ChangedFiles {
		cleaned, ok := repoctx.CleanPath(raw)
		if !ok || changedSeen[cleaned] {
			continue
		}
		changedSeen[cleaned] = true
		changed = append(changed, cleaned)
	}
	result := Result{}
	limSeen := make(map[string]bool)
	addLimitation := func(format string, args ...any) {
		if len(result.Limitations) >= defaultMaxLimitations {
			return
		}
		message := truncateUTF8(strings.TrimSpace(fmt.Sprintf(format, args...)), 400)
		if message == "" || limSeen[message] {
			return
		}
		limSeen[message] = true
		result.Limitations = append(result.Limitations, message)
	}
	var totalBytes int64
	for _, rawPath := range opts.Paths {
		if err := ctx.Err(); err != nil {
			return Result{}, review.WrapError(review.ErrorClassOf(err), op, err)
		}
		rawPath = strings.TrimSpace(rawPath)
		if rawPath == "" || strings.ContainsRune(rawPath, 0) {
			return Result{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("evidence path must be non-empty without NUL"))
		}
		base, sensitiveReason := evidencePathSensitiveReason(rawPath)
		if sensitiveReason != "" {
			addLimitation("evidence %q was skipped because it is a %s", base, sensitiveReason)
			continue
		}
		data, tooLarge, walkSensitiveReason, err := readEvidenceFile(ctx, rawPath, limits.MaxFileBytes, allowedRoots)
		if walkSensitiveReason != "" {
			addLimitation("evidence %q was skipped because its path contains a %s", base, walkSensitiveReason)
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				return Result{}, review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
			}
			addLimitation("evidence %q could not be inspected: %v", base, err)
			continue
		}
		if tooLarge {
			addLimitation("evidence %q was skipped because it exceeds the %d-byte limit", base, limits.MaxFileBytes)
			continue
		}
		if len(data) == 0 || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			addLimitation("evidence %q was skipped because it is empty, binary, or not valid UTF-8", base)
			continue
		}
		if limits.MaxTotalBytes-totalBytes <= 0 {
			addLimitation("evidence collection stopped at the %d-byte total limit", limits.MaxTotalBytes)
			break
		}
		var blocks []review.LabeledText
		if isSarifPath(base) || looksLikeSarif(data) {
			block, lims, ok := parseSARIF(base, data, changed, limits)
			for _, lim := range lims {
				addLimitation("%s", lim)
			}
			if ok {
				blocks = append(blocks, block)
			} else {
				// Malformed or non-SARIF JSON evidence still degrades to
				// bounded text summary instead of being silently discarded.
				fallback, fallbackLims := summarizeTextEvidence(base, data, changed, limits)
				for _, lim := range fallbackLims {
					addLimitation("%s", lim)
				}
				blocks = append(blocks, fallback)
			}
		} else {
			block, lims := summarizeTextEvidence(base, data, changed, limits)
			for _, lim := range lims {
				addLimitation("%s", lim)
			}
			blocks = append(blocks, block)
		}
		stopped := false
		for _, block := range blocks {
			if err := ctx.Err(); err != nil {
				return Result{}, review.WrapError(review.ErrorClassOf(err), op, err)
			}
			remainingTotal := limits.MaxTotalBytes - totalBytes
			if remainingTotal <= 0 {
				addLimitation("evidence collection stopped at the %d-byte total limit", limits.MaxTotalBytes)
				stopped = true
				break
			}
			textBudget := remainingTotal - int64(len(block.Label))
			if textBudget <= 0 {
				addLimitation("evidence collection stopped at the %d-byte total limit", limits.MaxTotalBytes)
				stopped = true
				break
			}
			if int64(len(block.Text)) > textBudget {
				const notice = "\n[... evidence truncated at the total byte limit ...]"
				if textBudget <= int64(len(notice)) {
					addLimitation("evidence %q was omitted because only %d byte(s) remained before the %d-byte total limit", base, textBudget, limits.MaxTotalBytes)
					stopped = true
					break
				}
				cut := int(textBudget) - len(notice)
				block.Text = truncateUTF8(block.Text, cut) + notice
				addLimitation("evidence %q was truncated at the %d-byte total limit", base, limits.MaxTotalBytes)
			}
			result.Blocks = append(result.Blocks, block)
			totalBytes += int64(len(block.Label) + len(block.Text))
			if totalBytes >= limits.MaxTotalBytes {
				stopped = true
				break
			}
		}
		if stopped {
			break
		}
	}
	return result, nil
}

func evidencePathSensitiveReason(rawPath string) (string, string) {
	base := filepath.Base(filepath.Clean(rawPath))
	rest := rawPath
	if volume := filepath.VolumeName(rest); volume != "" {
		rest = strings.TrimPrefix(rest, volume)
	}
	parts := splitPathComponents(rest)
	if len(parts) == 0 {
		return base, "invalid path"
	}
	// Explicit evidence may live in build-output directories such as build/
	// or target/, so only VCS metadata and secret paths are rejected. Check
	// raw components before any path cleaning so traversal components and
	// sensitive names are never silently collapsed or rewritten.
	var clean []string
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return base, "unsafe traversal component '..'"
		}
		clean = append(clean, part)
	}
	if reason := checkPathPartsPolicy(clean); reason != "" {
		return base, reason
	}
	return base, ""
}

func splitPathComponents(value string) []string {
	var parts []string
	start := 0
	for i := 0; i < len(value); i++ {
		if os.IsPathSeparator(value[i]) {
			if i > start {
				parts = append(parts, value[start:i])
			}
			start = i + 1
		}
	}
	if start < len(value) {
		parts = append(parts, value[start:])
	}
	return parts
}

func splitEvidenceAbsolutePath(abs string) (string, []string, bool) {
	cleaned := filepath.Clean(abs)
	if !filepath.IsAbs(cleaned) {
		return "", nil, false
	}
	volume := filepath.VolumeName(cleaned)
	rest := strings.TrimPrefix(cleaned, volume)
	if rest == "" || !os.IsPathSeparator(rest[0]) {
		return "", nil, false
	}
	anchor := volume + string(filepath.Separator)
	parts := splitPathComponents(rest)
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", nil, false
		}
	}
	return anchor, parts, true
}

func checkPathPartsPolicy(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return ""
		}
	}
	return repoctx.SecretPathReason(strings.Join(parts, "/"))
}

func checkSymlinkTargetPolicy(target string) string {
	if strings.ContainsAny(target, "\x00\r\n") {
		return "invalid path"
	}
	rest := target
	if volume := filepath.VolumeName(rest); volume != "" {
		rest = strings.TrimPrefix(rest, volume)
	}
	var parts []string
	for _, part := range splitPathComponents(rest) {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return "unsafe traversal component '..'"
		}
		parts = append(parts, part)
	}
	return checkPathPartsPolicy(parts)
}

func evidenceAllowedRoots(root string) ([]string, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("resolve evidence root: %w", err)
		}
		root = cwd
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve evidence root: %w", err)
	}
	absRoot = filepath.Clean(absRoot)
	roots := []string{absRoot}
	if resolved, resolveErr := filepath.EvalSymlinks(absRoot); resolveErr == nil && resolved != "" {
		resolved = filepath.Clean(resolved)
		if resolved != absRoot {
			roots = append(roots, resolved)
		}
	}
	return roots, nil
}

func withinAllowedRoots(path string, roots []string) bool {
	if len(roots) == 0 {
		return false
	}
	cleaned := filepath.Clean(path)
	for _, root := range roots {
		rel, err := filepath.Rel(root, cleaned)
		if err != nil || filepath.IsAbs(rel) {
			continue
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		return true
	}
	return false
}

// evidenceWalkHook is a nil-by-default test seam invoked after a directory
// descriptor is opened and bound to its validated Lstat identity. Production
// callers always pass nil.
type evidenceWalkHook func(dirAbs string) error

func readEvidenceFile(ctx context.Context, rawPath string, maxBytes int64, allowedRoots []string) ([]byte, bool, string, error) {
	return readEvidenceFileWithHook(ctx, rawPath, maxBytes, allowedRoots, nil)
}

// readEvidenceFileWithHook walks an explicit evidence path from an anchored
// root descriptor, checking every lexical component and every symlink target
// against the secret/VCS policy and the allowed root before following it.
// Directory and file descriptors are bound to their validated Lstat identity
// so a path swapped after validation fails closed rather than redirecting the
// read.
func readEvidenceFileWithHook(ctx context.Context, rawPath string, maxBytes int64, allowedRoots []string, afterDirectoryValidated evidenceWalkHook) ([]byte, bool, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, "", err
	}
	abs, err := filepath.Abs(rawPath)
	if err != nil {
		return nil, false, "", err
	}
	anchor, components, ok := splitEvidenceAbsolutePath(abs)
	if !ok {
		return nil, false, "invalid path", nil
	}
	root, err := os.OpenRoot(anchor)
	if err != nil {
		return nil, false, "", err
	}
	dirAbs := anchor
	links := 0
	const maxSymlinks = 40
	for i := 0; i < len(components); {
		if err := ctx.Err(); err != nil {
			_ = root.Close()
			return nil, false, "", err
		}
		comp := components[i]
		if reason := checkPathPartsPolicy(components[:i+1]); reason != "" {
			_ = root.Close()
			return nil, false, reason, nil
		}
		info, lstatErr := root.Lstat(comp)
		if lstatErr != nil {
			_ = root.Close()
			return nil, false, "", lstatErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			links++
			if links > maxSymlinks {
				_ = root.Close()
				return nil, false, "", fmt.Errorf("too many symlinks while resolving evidence path")
			}
			target, readErr := root.Readlink(comp)
			if readErr != nil {
				_ = root.Close()
				return nil, false, "", readErr
			}
			if reason := checkSymlinkTargetPolicy(target); reason != "" {
				_ = root.Close()
				return nil, false, reason, nil
			}
			next := target
			if !filepath.IsAbs(next) {
				next = filepath.Join(dirAbs, next)
			}
			if i+1 < len(components) {
				next = filepath.Join(append([]string{next}, components[i+1:]...)...)
			}
			next = filepath.Clean(next)
			if !withinAllowedRoots(next, allowedRoots) {
				_ = root.Close()
				return nil, false, "symlink target outside allowed evidence root", nil
			}
			nextAnchor, nextComponents, splitOK := splitEvidenceAbsolutePath(next)
			if !splitOK {
				_ = root.Close()
				return nil, false, "", fmt.Errorf("symlink target is not an absolute or resolvable path")
			}
			nextRoot, openErr := os.OpenRoot(nextAnchor)
			if openErr != nil {
				_ = root.Close()
				return nil, false, "", openErr
			}
			_ = root.Close()
			root = nextRoot
			anchor = nextAnchor
			dirAbs = anchor
			components = nextComponents
			i = 0
			continue
		}
		if i == len(components)-1 {
			if !info.Mode().IsRegular() {
				_ = root.Close()
				return nil, false, "", fmt.Errorf("evidence path is not a regular file")
			}
			if maxBytes > 0 && info.Size() > maxBytes {
				_ = root.Close()
				return nil, true, "", nil
			}
			f, openErr := root.Open(comp)
			if openErr != nil {
				_ = root.Close()
				return nil, false, "", openErr
			}
			openedInfo, statErr := f.Stat()
			if statErr != nil || !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
				_ = f.Close()
				_ = root.Close()
				return nil, false, "", fmt.Errorf("evidence path changed while reading")
			}
			var reader io.Reader = f
			if maxBytes > 0 {
				reader = io.LimitReader(f, maxBytes+1)
			}
			data, readErr := io.ReadAll(reader)
			closeErr := f.Close()
			_ = root.Close()
			if readErr != nil {
				return nil, false, "", readErr
			}
			if closeErr != nil {
				return nil, false, "", closeErr
			}
			if maxBytes > 0 && int64(len(data)) > maxBytes {
				return nil, true, "", nil
			}
			return data, false, "", nil
		}
		if !info.IsDir() {
			_ = root.Close()
			return nil, false, "", fmt.Errorf("evidence path component is not a directory")
		}
		childRoot, openErr := root.OpenRoot(comp)
		if openErr != nil {
			_ = root.Close()
			return nil, false, "", openErr
		}
		childInfo, statErr := childRoot.Stat(".")
		if statErr != nil || !childInfo.IsDir() || !os.SameFile(info, childInfo) {
			_ = childRoot.Close()
			_ = root.Close()
			return nil, false, "", fmt.Errorf("evidence directory changed while validating")
		}
		_ = root.Close()
		root = childRoot
		dirAbs = filepath.Join(dirAbs, comp)
		if afterDirectoryValidated != nil {
			if hookErr := afterDirectoryValidated(dirAbs); hookErr != nil {
				_ = root.Close()
				return nil, false, "", hookErr
			}
		}
		i++
	}
	_ = root.Close()
	return nil, false, "", fmt.Errorf("evidence path does not name a file")
}

func isSarifPath(base string) bool {
	lower := strings.ToLower(base)
	return strings.HasSuffix(lower, ".sarif") || strings.HasSuffix(lower, ".sarif.json")
}

func looksLikeSarif(data []byte) bool {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	log, err := decodeSARIFLog(trimmed)
	if err != nil {
		return false
	}
	return strings.TrimSpace(log.Version) != "" && log.Runs != nil
}

func decodeSARIFLog(data []byte) (sarifLog, error) {
	var log sarifLog
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&log); err != nil {
		return sarifLog{}, err
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return sarifLog{}, errors.New("multiple JSON values")
		}
		return sarifLog{}, err
	}
	return log, nil
}

type sarifLog struct {
	Version string     `json:"version"`
	Runs    []sarifRun `json:"runs"`
}

type sarifRun struct {
	Tool struct {
		Driver struct {
			Name string `json:"name"`
		} `json:"driver"`
	} `json:"tool"`
	Results []sarifResult `json:"results"`
}

type sarifResult struct {
	RuleID  string `json:"ruleId"`
	Level   string `json:"level"`
	Message struct {
		Text string `json:"text"`
	} `json:"message"`
	Locations []struct {
		PhysicalLocation struct {
			ArtifactLocation struct {
				URI string `json:"uri"`
			} `json:"artifactLocation"`
			Region struct {
				StartLine int `json:"startLine"`
				EndLine   int `json:"endLine"`
			} `json:"region"`
		} `json:"physicalLocation"`
	} `json:"locations"`
}

func parseSARIF(base string, data []byte, changed []string, limits Limits) (review.LabeledText, []string, bool) {
	var lims []string
	log, err := decodeSARIFLog(data)
	if err != nil {
		return review.LabeledText{}, []string{fmt.Sprintf("evidence %q is not valid SARIF JSON: %v", base, err)}, false
	}
	if strings.TrimSpace(log.Version) == "" || log.Runs == nil {
		return review.LabeledText{}, []string{fmt.Sprintf("evidence %q is not a recognized SARIF report", base)}, false
	}
	var lines []string
	lines = append(lines, "Bounded SARIF evidence (untrusted data): "+base)
	totalResults := 0
	filteredResults := 0
	relevantResults := 0
	includedResults := 0
	truncated := false
	truncatedLines := 0
	for _, run := range log.Runs {
		tool := strings.TrimSpace(run.Tool.Driver.Name)
		if tool != "" {
			formattedTool, wasTruncated := sanitizeLineBounded(tool, limits.MaxLineBytes)
			if wasTruncated {
				truncatedLines++
			}
			lines = append(lines, "Tool: "+formattedTool)
		}
		for _, result := range run.Results {
			totalResults++
			uri := ""
			line := 0
			if len(result.Locations) > 0 {
				loc := result.Locations[0].PhysicalLocation
				uri = normalizeSARIFURI(loc.ArtifactLocation.URI)
				line = loc.Region.StartLine
			}
			if len(changed) > 0 && !sarifMatchesChanged(uri, changed) {
				filteredResults++
				continue
			}
			relevantResults++
			if includedResults >= limits.MaxResults {
				truncated = true
				continue
			}
			level, levelTruncated := sanitizeLineBounded(strings.TrimSpace(result.Level), limits.MaxLineBytes)
			if level == "" {
				level = "warning"
			}
			if levelTruncated {
				truncatedLines++
			}
			rule, ruleTruncated := sanitizeLineBounded(strings.TrimSpace(result.RuleID), limits.MaxLineBytes)
			if rule == "" {
				rule = "result"
			}
			if ruleTruncated {
				truncatedLines++
			}
			message, messageTruncated := sanitizeLineBounded(result.Message.Text, limits.MaxLineBytes)
			if messageTruncated {
				truncatedLines++
			}
			location := uri
			if line > 0 {
				location = fmt.Sprintf("%s:%d", uri, line)
			}
			location, locationTruncated := sanitizeLineBounded(location, limits.MaxLineBytes)
			if location == "" {
				location = "(no location)"
			}
			if locationTruncated {
				truncatedLines++
			}
			lines = append(lines, fmt.Sprintf("- [%s] %s at %s: %s", level, rule, location, message))
			includedResults++
		}
	}
	if includedResults == 0 {
		lines = append(lines, "No relevant SARIF results matched the changed files.")
	}
	lines = append(lines, fmt.Sprintf("SARIF summary: %d total, %d relevant, %d shown, %d filtered outside changed files.", totalResults, relevantResults, includedResults, filteredResults))
	if truncated {
		lims = append(lims, fmt.Sprintf("SARIF evidence %q exceeded the %d-result limit; later results were omitted", base, limits.MaxResults))
		lines = append(lines, "[... SARIF results truncated ...]")
	}
	if truncatedLines > 0 {
		lims = append(lims, fmt.Sprintf("SARIF evidence %q had %d line(s) truncated at the %d-byte line limit", base, truncatedLines, limits.MaxLineBytes))
	}
	return review.LabeledText{
		Label: "evidence:sarif:" + sanitizeLabelPart(base, 120),
		Text:  strings.Join(lines, "\n"),
	}, lims, true
}

func normalizeSARIFURI(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if parsed, err := url.Parse(raw); err == nil && parsed.Scheme != "" {
		if parsed.Scheme == "file" {
			raw = parsed.Path
		} else {
			raw = parsed.Path
		}
	}
	raw = strings.ReplaceAll(raw, "\\", "/")
	raw = strings.TrimPrefix(raw, "./")
	return raw
}

func sarifMatchesChanged(uri string, changed []string) bool {
	if uri == "" {
		return false
	}
	for _, changedPath := range changed {
		if uri == changedPath || strings.HasSuffix(uri, "/"+changedPath) {
			return true
		}
	}
	return false
}

func summarizeTextEvidence(base string, data []byte, changed []string, limits Limits) (review.LabeledText, []string) {
	kind := "file"
	lower := strings.ToLower(base)
	switch {
	case strings.Contains(lower, "lint") || strings.Contains(lower, "eslint") || strings.Contains(lower, "golangci") || strings.Contains(lower, "ruff") || strings.Contains(lower, "vet"):
		kind = "lint"
	case strings.Contains(lower, "test") || strings.Contains(lower, "junit") || strings.Contains(lower, "pytest") || strings.Contains(lower, "jest") || strings.Contains(lower, "vitest") || strings.Contains(lower, "coverage"):
		kind = "test"
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	rawLines := strings.Split(text, "\n")
	var selected []string
	omitted := 0
	relevantLines := 0
	truncatedLines := 0
	for i, raw := range rawLines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		relevant := len(changed) == 0
		if !relevant {
			for _, changedPath := range changed {
				if strings.Contains(line, changedPath) || strings.Contains(line, filepath.Base(changedPath)) {
					relevant = true
					break
				}
			}
		}
		if !relevant {
			lowerLine := strings.ToLower(line)
			if strings.Contains(lowerLine, "fail") || strings.Contains(lowerLine, "error") ||
				strings.Contains(lowerLine, "panic") || strings.Contains(lowerLine, "warning") ||
				strings.Contains(lowerLine, "assert") || strings.Contains(lowerLine, "✗") || strings.Contains(lowerLine, "✘") {
				relevant = true
			}
		}
		if !relevant {
			continue
		}
		relevantLines++
		if len(selected) >= limits.MaxLines {
			omitted++
			continue
		}
		formatted, wasTruncated := sanitizeLineBounded(line, limits.MaxLineBytes)
		if wasTruncated {
			truncatedLines++
		}
		selected = append(selected, fmt.Sprintf("%d: %s", i+1, formatted))
	}
	var lines []string
	lines = append(lines, "Bounded "+kind+" evidence (untrusted data): "+base)
	if len(changed) > 0 {
		lines = append(lines, fmt.Sprintf("Filtered to %d changed file(s); %d relevant line(s) found.", len(changed), relevantLines))
	}
	if len(selected) == 0 {
		lines = append(lines, "No evidence lines matched the changed files or failure patterns.")
	} else {
		lines = append(lines, selected...)
	}
	if omitted > 0 {
		lines = append(lines, fmt.Sprintf("[... %d more evidence line(s) omitted at the %d-line limit ...]", omitted, limits.MaxLines))
	}
	var lims []string
	if omitted > 0 {
		lims = append(lims, fmt.Sprintf("text evidence %q exceeded the %d-line limit; %d matching line(s) were omitted", base, limits.MaxLines, omitted))
	}
	if truncatedLines > 0 {
		lims = append(lims, fmt.Sprintf("text evidence %q had %d line(s) truncated at the %d-byte line limit", base, truncatedLines, limits.MaxLineBytes))
	}
	labelKind := "evidence:" + kind + ":" + sanitizeLabelPart(base, 120)
	return review.LabeledText{Label: labelKind, Text: strings.Join(lines, "\n")}, lims
}

func sanitizeLine(value string, max int) string {
	value = strings.ReplaceAll(value, "\x00", " ")
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	value = strings.ReplaceAll(value, "\t", " ")
	value = strings.Join(strings.Fields(value), " ")
	if max > 0 {
		value = truncateUTF8(value, max)
	}
	return value
}

func sanitizeLineBounded(value string, max int) (string, bool) {
	cleaned := sanitizeLine(value, 0)
	if max > 0 && len(cleaned) > max {
		return truncateUTF8(cleaned, max), true
	}
	return cleaned, false
}

func sanitizeLabelPart(value string, max int) string {
	value = sanitizeLine(value, max)
	value = strings.ReplaceAll(value, ":", "_")
	value = strings.ReplaceAll(value, "/", "_")
	value = strings.ReplaceAll(value, "\\", "_")
	if value == "" {
		return "evidence"
	}
	return value
}

func truncateUTF8(value string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(value) <= max {
		return value
	}
	cut := max
	for cut > 0 && cut < len(value) && value[cut]&0xC0 == 0x80 {
		cut--
	}
	return value[:cut]
}

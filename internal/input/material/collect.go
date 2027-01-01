// Package material implements review.InputSource for non-Git material:
// UTF-8 files, stdin, explicit folders, and validated image attachments.
// It never invokes git or gh and is read-only apart from reading the supplied
// paths.
package material

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/input/privacy"
	"github.com/aresowj/minao/internal/review"
)

// Options configures a Collector. Inputs are positional sources: "-" reads
// Stdin, and any other value is an explicit file or folder. Attachments are
// repeatable explicit PNG, JPEG, or WebP files.
type Options struct {
	Inputs      []string
	Attachments []string
	Stdin       io.Reader
	StdinLabel  string
	Limits      Limits
	// Exclusions are trusted narrowing glob patterns from configuration and
	// trusted .minaoignore files. Untrusted repository files are never read as
	// policy.
	Exclusions []string
}

// Collector gathers untrusted review material without Git or GitHub access.
type Collector struct {
	opts Options
}

// New returns a Collector using a defensive copy of opts.
func New(opts Options) *Collector {
	opts.Inputs = append([]string(nil), opts.Inputs...)
	opts.Attachments = append([]string(nil), opts.Attachments...)
	opts.Exclusions = append([]string(nil), opts.Exclusions...)
	return &Collector{opts: opts}
}

// Collect implements review.InputSource. It rejects empty selections, invalid
// explicit inputs, malformed or oversized attachments, and reports skipped
// directory entries as limitations. On error it returns a zero ReviewContext.
func (c *Collector) Collect(ctx context.Context, request review.ReviewRequest) (review.ReviewContext, error) {
	return c.collect(ctx, request, false)
}

// CollectAllowEmpty collects material like Collect but returns collected skip
// limitations and any accepted attachments even when every input was filtered.
// Wrapper sources merge the result into a base context and validate the
// combined material.
func (c *Collector) CollectAllowEmpty(ctx context.Context, request review.ReviewRequest) (review.ReviewContext, error) {
	return c.collect(ctx, request, true)
}

func (c *Collector) collect(ctx context.Context, request review.ReviewRequest, allowEmpty bool) (review.ReviewContext, error) {
	const op = "material.Collect"
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return review.ReviewContext{}, contextError(op, err)
	}
	if c == nil {
		return review.ReviewContext{}, invalidError(op, "collector is nil")
	}
	if err := request.Validate(); err != nil {
		return review.ReviewContext{}, err
	}
	if err := c.opts.Limits.validate(); err != nil {
		return review.ReviewContext{}, invalidError(op, "%v", err)
	}
	limits := c.opts.Limits.normalized()
	if len(c.opts.Attachments) > limits.MaxAttachments {
		return review.ReviewContext{}, invalidError(op, "too many attachments: %d provided, maximum is %d", len(c.opts.Attachments), limits.MaxAttachments)
	}

	policy, err := privacy.NewPolicy(c.opts.Exclusions)
	if err != nil {
		return review.ReviewContext{}, invalidError(op, "invalid exclusions: %v", err)
	}
	state := &collectState{
		limits:      limits,
		policy:      policy,
		seenSources: map[string]bool{},
		usedLabels:  map[string]bool{},
	}
	stdinUsed := false
	for _, input := range c.opts.Inputs {
		if err := ctx.Err(); err != nil {
			return review.ReviewContext{}, contextError(op, err)
		}
		if input == "" {
			return review.ReviewContext{}, invalidError(op, "input path must not be empty")
		}
		if strings.ContainsRune(input, '\x00') {
			return review.ReviewContext{}, invalidError(op, "input path %q contains a NUL byte", input)
		}
		if input == "-" {
			if stdinUsed {
				return review.ReviewContext{}, invalidError(op, "standard input (\"-\") may only be selected once")
			}
			stdinUsed = true
			if err := state.collectStdin(ctx, c.opts.Stdin, c.opts.StdinLabel, op); err != nil {
				return review.ReviewContext{}, err
			}
			continue
		}
		info, err := os.Stat(input)
		if err != nil {
			return review.ReviewContext{}, invalidError(op, "input %q: %v", input, err)
		}
		switch {
		case info.IsDir():
			if err := state.collectDirectory(ctx, input, op); err != nil {
				return review.ReviewContext{}, err
			}
		case info.Mode().IsRegular():
			if err := state.collectExplicitFile(ctx, input, info, op); err != nil {
				return review.ReviewContext{}, err
			}
		default:
			return review.ReviewContext{}, invalidError(op, "input %q is not a regular file or directory", input)
		}
	}

	for _, attachment := range c.opts.Attachments {
		if err := ctx.Err(); err != nil {
			return review.ReviewContext{}, contextError(op, err)
		}
		if err := state.collectAttachment(ctx, attachment, op); err != nil {
			return review.ReviewContext{}, err
		}
	}

	if len(state.text) == 0 && len(state.attachments) == 0 {
		if allowEmpty {
			return review.ReviewContext{Limitations: append([]string(nil), state.limitations...)}, nil
		}
		return review.ReviewContext{}, invalidError(op, "no review material collected: provide at least one UTF-8 file, directory file, stdin, or valid image attachment")
	}
	result := review.ReviewContext{
		Text:        state.text,
		Attachments: state.attachments,
		Units:       state.units,
		Coverage:    &state.coverage,
		Limitations: state.limitations,
	}
	if err := result.Validate(); err != nil {
		return review.ReviewContext{}, err
	}
	return result, nil
}

type collectState struct {
	limits      Limits
	policy      *privacy.Policy
	text        []review.LabeledText
	attachments []review.Attachment
	units       []review.ReviewUnit
	coverage    review.Coverage
	limitations []string
	seenSources map[string]bool
	usedLabels  map[string]bool

	fileCount            int
	textBytes            int64
	limitationsTruncated bool
	stopped              bool
}

func canonicalSourceIdentity(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	} else {
		abs = filepath.Clean(abs)
	}
	if resolved, resolveErr := filepath.EvalSymlinks(abs); resolveErr == nil {
		return filepath.Clean(resolved)
	}
	return abs
}

func (s *collectState) hasSource(identity string) bool {
	return s.seenSources != nil && s.seenSources[identity]
}

func (s *collectState) markSource(identity string) {
	if s.seenSources == nil {
		s.seenSources = map[string]bool{}
	}
	s.seenSources[identity] = true
}

func (s *collectState) uniqueLabel(label string) string {
	if s.usedLabels == nil {
		s.usedLabels = map[string]bool{}
	}
	candidate := label
	for suffix := 2; s.usedLabels[candidate]; suffix++ {
		candidate = fmt.Sprintf("%s (%d)", label, suffix)
	}
	s.usedLabels[candidate] = true
	return candidate
}

func (s *collectState) addText(desiredLabel, text string) {
	label := s.uniqueLabel(desiredLabel)
	s.text = append(s.text, review.LabeledText{Label: label, Text: text})
	s.units = append(s.units, review.ReviewUnit{
		ID:          label,
		Label:       label,
		SourceLabel: label,
		Path:        label,
		Kind:        "text",
		Text:        text,
		Index:       1,
		Count:       1,
	})
	s.coverage.Selected++
}

func (s *collectState) addLimitation(format string, args ...any) {
	if s.limitationsTruncated {
		return
	}
	if len(s.limitations) >= defaultMaxLimitations {
		s.limitations = append(s.limitations, fmt.Sprintf("additional skipped material omitted after %d entries", defaultMaxLimitations))
		s.limitationsTruncated = true
		return
	}
	message, _ := privacy.RedactContent(fmt.Sprintf(format, args...))
	s.limitations = append(s.limitations, message)
}

func (s *collectState) collectExplicitFile(ctx context.Context, path string, info os.FileInfo, op string) error {
	if err := ctx.Err(); err != nil {
		return contextError(op, err)
	}
	sourceID := canonicalSourceIdentity(path)
	if s.hasSource(sourceID) {
		return nil
	}
	abs, absErr := filepath.Abs(path)
	if absErr != nil {
		abs = path
	}
	resolved := abs
	if evaluated, resolveErr := filepath.EvalSymlinks(abs); resolveErr == nil {
		resolved = evaluated
	}
	if decision := s.checkExplicitFile(path, resolved); decision.Excluded {
		s.coverage.Excluded++
		if !decision.Silent {
			label := sanitizeLabel(filepath.ToSlash(filepath.Clean(path)))
			s.addLimitation("skipped %s %q", decision.Reason, label)
		}
		return nil
	}
	label := sanitizeLabel(filepath.ToSlash(filepath.Clean(path)))
	if redactedLabel, changed := privacy.RedactContent(label); changed {
		s.coverage.Excluded++
		s.addLimitation("skipped sensitive-content path %q", redactedLabel)
		return nil
	}
	if s.fileCount >= s.limits.MaxFiles {
		return invalidError(op, "input %q: maximum of %d text inputs exceeded", path, s.limits.MaxFiles)
	}
	if info.Size() > s.limits.MaxTextBytes {
		return invalidError(op, "input %q is %d bytes, exceeding the %d-byte text input limit", path, info.Size(), s.limits.MaxTextBytes)
	}
	if s.textBytes+info.Size() > s.limits.MaxTotalTextBytes {
		return invalidError(op, "input %q would exceed the %d-byte total text limit", path, s.limits.MaxTotalTextBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return invalidError(op, "input %q: %v", path, err)
	}
	defer f.Close()
	data, tooLarge, err := readLimited(ctx, f, s.limits.MaxTextBytes)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return contextError(op, ctxErr)
		}
		return invalidError(op, "input %q could not be read: %v", path, err)
	}
	if tooLarge {
		return invalidError(op, "input %q exceeds the %d-byte text input limit", path, s.limits.MaxTextBytes)
	}
	if int64(len(data)) > s.limits.MaxTotalTextBytes-s.textBytes {
		return invalidError(op, "input %q would exceed the %d-byte total text limit", path, s.limits.MaxTotalTextBytes)
	}
	if err := validateTextBytes(data); err != nil {
		return invalidError(op, "input %q %v", path, err)
	}
	text, changed := privacy.RedactContent(string(data))
	if changed {
		s.addLimitation("redacted sensitive content in %q", label)
	}
	s.markSource(sourceID)
	s.addText(label, text)
	s.fileCount++
	s.textBytes += int64(len(text))
	return nil
}

func (s *collectState) collectStdin(ctx context.Context, r io.Reader, label, op string) error {
	if r == nil {
		return invalidError(op, "standard input (\"-\") was selected but no stdin reader is configured")
	}
	if err := ctx.Err(); err != nil {
		return contextError(op, err)
	}
	if s.fileCount >= s.limits.MaxFiles {
		return invalidError(op, "standard input: maximum of %d text inputs exceeded", s.limits.MaxFiles)
	}
	if s.textBytes >= s.limits.MaxTotalTextBytes {
		return invalidError(op, "standard input would exceed the %d-byte total text limit", s.limits.MaxTotalTextBytes)
	}
	remaining := s.limits.MaxTotalTextBytes - s.textBytes
	limit := s.limits.MaxTextBytes
	if remaining < limit {
		limit = remaining
	}
	data, tooLarge, err := readLimited(ctx, r, limit)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return contextError(op, ctxErr)
		}
		return invalidError(op, "standard input could not be read: %v", err)
	}
	if tooLarge {
		if limit < s.limits.MaxTextBytes {
			return invalidError(op, "standard input would exceed the %d-byte total text limit", s.limits.MaxTotalTextBytes)
		}
		return invalidError(op, "standard input exceeds the %d-byte text input limit", s.limits.MaxTextBytes)
	}
	if err := validateTextBytes(data); err != nil {
		return invalidError(op, "standard input %v", err)
	}
	if strings.TrimSpace(label) == "" {
		label = "stdin"
	}
	label = sanitizeLabel(label)
	if redactedLabel, labelChanged := privacy.RedactContent(label); labelChanged {
		label = redactedLabel
		s.addLimitation("redacted sensitive content in the stdin label")
	}
	text, changed := privacy.RedactContent(string(data))
	if changed {
		s.addLimitation("redacted sensitive content in %q", label)
	}
	s.addText(label, text)
	s.fileCount++
	s.textBytes += int64(len(text))
	return nil
}

func validateTextBytes(data []byte) error {
	if len(data) == 0 || strings.TrimSpace(string(data)) == "" {
		return errors.New("is empty")
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return errors.New("is binary or not valid UTF-8")
	}
	return nil
}

// readLimited reads at most limit bytes and reports whether more data exists.
func readLimited(ctx context.Context, r io.Reader, limit int64) ([]byte, bool, error) {
	if limit < 0 {
		limit = 0
	}
	readBytes := limit
	if readBytes < math.MaxInt64 {
		readBytes++
	}
	limited := io.LimitReader(r, readBytes)
	initial := int64(32 * 1024)
	if limit < initial {
		initial = limit
	}
	if initial < 0 {
		initial = 0
	}
	buf := bytes.NewBuffer(make([]byte, 0, int(initial)))
	tmp := make([]byte, 32*1024)
	zeroReads := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		n, err := limited.Read(tmp)
		if n > 0 {
			zeroReads = 0
			buf.Write(tmp[:n])
		} else if err == nil {
			zeroReads++
			if zeroReads > 100 {
				return nil, false, io.ErrNoProgress
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, false, err
		}
	}
	data := buf.Bytes()
	if int64(len(data)) > limit {
		return data[:limit], true, nil
	}
	return data, false, nil
}

// sanitizeLabel keeps a usable source label while escaping control characters
// that could break delimiters or forge lines in prompts.
func sanitizeLabel(value string) string {
	if value == "" {
		return "unnamed"
	}
	var b strings.Builder
	for _, r := range value {
		switch r {
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f || r == '\u2028' || r == '\u2029' {
				b.WriteString(fmt.Sprintf(`\u%04x`, r))
				continue
			}
			b.WriteRune(r)
		}
	}
	result := b.String()
	if strings.TrimSpace(result) == "" {
		return "unnamed"
	}
	return result
}

func invalidError(op, format string, args ...any) error {
	return review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf(format, args...))
}

func contextError(op string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return review.WrapError(review.ClassTimeout, op, err)
	}
	return review.WrapError(review.ClassCanceled, op, err)
}

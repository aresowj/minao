// Package repoctx collects bounded, provider-independent repository context
// from a pinned Git tree, staged index, or working tree. Collected material is
// untrusted labeled text so text-only backends receive the same evidence as
// workspace-capable backends. Collection is read-only and never changes the
// repository or index.
package repoctx

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

const (
	// DefaultMaxContextBytes bounds the rendered repository context text.
	DefaultMaxContextBytes int64 = 64 * 1024
	// DefaultMaxFileBytes bounds one repository file read.
	DefaultMaxFileBytes int64 = 128 * 1024
	// DefaultMaxFilesListed bounds the repository file listing used for search.
	DefaultMaxFilesListed = 4000
	// DefaultMaxScanBytes bounds total bytes read while searching related files.
	DefaultMaxScanBytes int64 = 8 * 1024 * 1024
	// DefaultMaxScanFiles bounds the number of candidate files inspected.
	DefaultMaxScanFiles = 800
	// DefaultMaxSymbols bounds distinct symbols extracted and searched.
	DefaultMaxSymbols = 32
	// DefaultMaxRelatedFiles bounds related files included in context.
	DefaultMaxRelatedFiles = 16
	// DefaultMaxSnippetLines bounds lines shown for one match window.
	DefaultMaxSnippetLines = 16
	// DefaultMaxSnippetsPerFile bounds match windows rendered for one file.
	DefaultMaxSnippetsPerFile = 4
	// DefaultMaxChangedFiles bounds changed files analyzed for symbols.
	DefaultMaxChangedFiles = 40

	defaultMaxLimitations = 32
)

// ErrNotFound reports that a path is absent from the selected tree or index.
var ErrNotFound = errors.New("repoctx: path not found")

// FileTree is a read-only view over repository files. Implementations must be
// bounded by the caller-provided limits and must not fall back to another view
// (for example, an index tree must never read the working tree).
type FileTree interface {
	Label() string
	List(ctx context.Context, limit int) (paths []string, truncated bool, err error)
	Read(ctx context.Context, path string, maxBytes int64) (data []byte, tooLarge bool, err error)
}

// ChangeSet is the changed-file scope used to focus repository context.
type ChangeSet struct {
	Files []string
	Diff  string
}

// Limits bounds repository context collection. A zero field selects its
// default; negative values are rejected.
type Limits struct {
	MaxContextBytes    int64
	MaxFileBytes       int64
	MaxFilesListed     int
	MaxScanBytes       int64
	MaxScanFiles       int
	MaxSymbols         int
	MaxRelatedFiles    int
	MaxSnippetLines    int
	MaxSnippetsPerFile int
	MaxChangedFiles    int
}

// DefaultLimits returns the default bounded collection limits.
func DefaultLimits() Limits {
	return Limits{
		MaxContextBytes:    DefaultMaxContextBytes,
		MaxFileBytes:       DefaultMaxFileBytes,
		MaxFilesListed:     DefaultMaxFilesListed,
		MaxScanBytes:       DefaultMaxScanBytes,
		MaxScanFiles:       DefaultMaxScanFiles,
		MaxSymbols:         DefaultMaxSymbols,
		MaxRelatedFiles:    DefaultMaxRelatedFiles,
		MaxSnippetLines:    DefaultMaxSnippetLines,
		MaxSnippetsPerFile: DefaultMaxSnippetsPerFile,
		MaxChangedFiles:    DefaultMaxChangedFiles,
	}
}

// Validate rejects negative limits.
func (l Limits) Validate() error {
	checks := []struct {
		name  string
		value int64
	}{
		{"MaxContextBytes", l.MaxContextBytes},
		{"MaxFileBytes", l.MaxFileBytes},
		{"MaxFilesListed", int64(l.MaxFilesListed)},
		{"MaxScanBytes", l.MaxScanBytes},
		{"MaxScanFiles", int64(l.MaxScanFiles)},
		{"MaxSymbols", int64(l.MaxSymbols)},
		{"MaxRelatedFiles", int64(l.MaxRelatedFiles)},
		{"MaxSnippetLines", int64(l.MaxSnippetLines)},
		{"MaxSnippetsPerFile", int64(l.MaxSnippetsPerFile)},
		{"MaxChangedFiles", int64(l.MaxChangedFiles)},
	}
	for _, check := range checks {
		if check.value < 0 {
			return fmt.Errorf("limits.%s must not be negative", check.name)
		}
	}
	return nil
}

func (l Limits) normalized() Limits {
	d := DefaultLimits()
	if l.MaxContextBytes == 0 {
		l.MaxContextBytes = d.MaxContextBytes
	}
	if l.MaxFileBytes == 0 {
		l.MaxFileBytes = d.MaxFileBytes
	}
	if l.MaxFilesListed == 0 {
		l.MaxFilesListed = d.MaxFilesListed
	}
	if l.MaxScanBytes == 0 {
		l.MaxScanBytes = d.MaxScanBytes
	}
	if l.MaxScanFiles == 0 {
		l.MaxScanFiles = d.MaxScanFiles
	}
	if l.MaxSymbols == 0 {
		l.MaxSymbols = d.MaxSymbols
	}
	if l.MaxRelatedFiles == 0 {
		l.MaxRelatedFiles = d.MaxRelatedFiles
	}
	if l.MaxSnippetLines == 0 {
		l.MaxSnippetLines = d.MaxSnippetLines
	}
	if l.MaxSnippetsPerFile == 0 {
		l.MaxSnippetsPerFile = d.MaxSnippetsPerFile
	}
	if l.MaxChangedFiles == 0 {
		l.MaxChangedFiles = d.MaxChangedFiles
	}
	return l
}

// Request configures one repository context collection.
type Request struct {
	Tree         FileTree
	ChangedFiles []string
	Diff         string
	Limits       Limits
}

// Result is the bounded repository context material.
type Result struct {
	Blocks      []review.LabeledText
	Limitations []string
}

// Collect gathers related definitions, direct callers, direct callees, tests,
// and config/schema context for the changed files. The returned blocks are
// untrusted labeled text and always include a repo:coverage summary.
func Collect(ctx context.Context, req Request) (Result, error) {
	const op = "repoctx.Collect"
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Result{}, review.WrapError(review.ErrorClassOf(err), op, err)
	}
	if err := req.Limits.Validate(); err != nil {
		return Result{}, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	if req.Tree == nil {
		return Result{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("file tree is required"))
	}
	limits := req.Limits.normalized()
	result := collect(ctx, req, limits)
	if err := ctx.Err(); err != nil {
		return Result{}, review.WrapError(review.ErrorClassOf(err), op, err)
	}
	return result, nil
}

// Append adds the result's labeled blocks and limitations to a context.
func (r Result) Append(ctx *review.ReviewContext) {
	if ctx == nil {
		return
	}
	ctx.Text = append(ctx.Text, r.Blocks...)
	ctx.Limitations = append(ctx.Limitations, r.Limitations...)
}

func sanitizeOneLine(value string) string {
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	return strings.TrimSpace(value)
}

func truncateUTF8Bytes(value string, max int) string {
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

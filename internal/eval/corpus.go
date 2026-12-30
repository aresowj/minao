package eval

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

//go:embed testdata/corpus
var embeddedCorpusFS embed.FS

var caseIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// LoadEmbeddedCorpus loads and validates the corpus embedded in the minao-eval
// tool. The returned fs.FS is rooted at the corpus directory and can be used
// with ReplayCase.
func LoadEmbeddedCorpus() (*Corpus, fs.FS, error) {
	root, err := fs.Sub(embeddedCorpusFS, "testdata/corpus")
	if err != nil {
		return nil, nil, fmt.Errorf("eval: embedded corpus: %w", err)
	}
	return loadCorpusFS(root)
}

// LoadCorpusDir loads and validates a corpus directory containing cases.json
// and its referenced fixture files.
func LoadCorpusDir(dir string) (*Corpus, fs.FS, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil, errors.New("eval: corpus directory is required")
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("eval: corpus directory %q: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("eval: corpus path %q is not a directory", dir)
	}
	return loadCorpusFS(os.DirFS(dir))
}

func loadCorpusFS(root fs.FS) (*Corpus, fs.FS, error) {
	data, err := fs.ReadFile(root, "cases.json")
	if err != nil {
		return nil, nil, fmt.Errorf("eval: read cases.json: %w", err)
	}
	var corpus Corpus
	if err := decodeStrictJSON(data, &corpus, "corpus"); err != nil {
		return nil, nil, err
	}
	if err := ValidateCorpus(&corpus, root); err != nil {
		return nil, nil, err
	}
	return &corpus, root, nil
}

// ValidateCorpus checks schema, labels, references, and fixture replayability.
func ValidateCorpus(corpus *Corpus, root fs.FS) error {
	if corpus == nil {
		return errors.New("eval: corpus is nil")
	}
	if corpus.SchemaVersion != SchemaVersion {
		return fmt.Errorf("eval: unsupported corpus schema_version %d (want %d)", corpus.SchemaVersion, SchemaVersion)
	}
	if strings.TrimSpace(corpus.Name) == "" {
		return errors.New("eval: corpus name is required")
	}
	if len(corpus.Cases) == 0 {
		return errors.New("eval: corpus must contain at least one case")
	}
	if root == nil {
		return errors.New("eval: corpus fixture filesystem is nil")
	}
	seenCases := make(map[string]bool, len(corpus.Cases))
	for i := range corpus.Cases {
		c := &corpus.Cases[i]
		if !caseIDPattern.MatchString(c.ID) {
			return fmt.Errorf("eval: cases[%d]: invalid id %q (want lowercase letters, digits, and hyphens)", i, c.ID)
		}
		if seenCases[c.ID] {
			return fmt.Errorf("eval: duplicate case id %q", c.ID)
		}
		seenCases[c.ID] = true
		if err := validateCase(c, root); err != nil {
			return fmt.Errorf("eval: case %q: %w", c.ID, err)
		}
	}
	return nil
}

func validateCase(c *Case, root fs.FS) error {
	if strings.TrimSpace(c.Title) == "" {
		return errors.New("title is required")
	}
	switch c.Mode {
	case ModeLocal, ModePR:
	default:
		return fmt.Errorf("mode %q must be %q or %q", c.Mode, ModeLocal, ModePR)
	}
	switch c.Source {
	case SourceRepositoryHistory, SourceSynthetic:
	default:
		return fmt.Errorf("source %q must be %q or %q", c.Source, SourceRepositoryHistory, SourceSynthetic)
	}
	if c.Source == SourceRepositoryHistory {
		if c.Provenance == nil {
			return errors.New("repository-history cases require provenance")
		}
		if strings.TrimSpace(c.Provenance.Sanitization) == "" {
			return errors.New("repository-history provenance requires a sanitization description")
		}
		if c.Provenance.Commit != "" && !review.ValidPinnedCommit(c.Provenance.Commit) {
			return fmt.Errorf("provenance commit %q must be a full lowercase commit id", c.Provenance.Commit)
		}
		if c.Provenance.PullRequest < 0 {
			return errors.New("provenance pull_request must not be negative")
		}
	}
	if !c.ExpectedVerdict.Valid() {
		return fmt.Errorf("expected_verdict %q is invalid", c.ExpectedVerdict)
	}
	if len(c.Materials) == 0 {
		return errors.New("at least one material fixture is required")
	}
	seenLabels := make(map[string]bool, len(c.Materials))
	for i, material := range c.Materials {
		if strings.TrimSpace(material.Label) == "" {
			return fmt.Errorf("materials[%d].label is required", i)
		}
		if seenLabels[material.Label] {
			return fmt.Errorf("duplicate material label %q", material.Label)
		}
		seenLabels[material.Label] = true
		if err := validateFixturePath(material.File); err != nil {
			return fmt.Errorf("materials[%d].file: %w", i, err)
		}
		data, err := fs.ReadFile(root, material.File)
		if err != nil {
			return fmt.Errorf("materials[%d].file %q: %w", i, material.File, err)
		}
		if strings.TrimSpace(string(data)) == "" {
			return fmt.Errorf("materials[%d].file %q is empty", i, material.File)
		}
	}
	if c.Clean && len(c.ExpectedFindings) != 0 {
		return errors.New("clean cases must not declare expected_findings")
	}
	if !c.Clean && len(c.ExpectedFindings) == 0 {
		return errors.New("known-bad cases must declare at least one expected finding")
	}
	if c.Clean && c.ExpectedVerdict != review.VerdictPass {
		return errors.New("clean cases must expect a pass verdict")
	}
	if !c.Clean && c.ExpectedVerdict == review.VerdictPass {
		return errors.New("cases with expected findings must not expect a pass verdict")
	}
	seenFindings := make(map[string]bool, len(c.ExpectedFindings))
	for i := range c.ExpectedFindings {
		finding := &c.ExpectedFindings[i]
		if strings.TrimSpace(finding.ID) == "" {
			return fmt.Errorf("expected_findings[%d].id is required", i)
		}
		if seenFindings[finding.ID] {
			return fmt.Errorf("duplicate expected finding id %q", finding.ID)
		}
		seenFindings[finding.ID] = true
		if !finding.Severity.Valid() {
			return fmt.Errorf("expected finding %q has invalid severity %q", finding.ID, finding.Severity)
		}
		if err := validateRepoPath(finding.Path); err != nil {
			return fmt.Errorf("expected finding %q path: %w", finding.ID, err)
		}
		if finding.StartLine < 1 {
			return fmt.Errorf("expected finding %q start_line must be at least 1", finding.ID)
		}
		if finding.EndLine < finding.StartLine {
			return fmt.Errorf("expected finding %q end_line must not precede start_line", finding.ID)
		}
		if strings.TrimSpace(finding.Description) == "" {
			return fmt.Errorf("expected finding %q description is required", finding.ID)
		}
		if len(finding.Keywords) == 0 {
			return fmt.Errorf("expected finding %q requires at least one keyword", finding.ID)
		}
		seenKeywords := make(map[string]bool, len(finding.Keywords))
		for _, keyword := range finding.Keywords {
			normalized := strings.ToLower(strings.TrimSpace(keyword))
			if normalized == "" {
				return fmt.Errorf("expected finding %q has an empty keyword", finding.ID)
			}
			if seenKeywords[normalized] {
				return fmt.Errorf("expected finding %q has duplicate keyword %q", finding.ID, keyword)
			}
			seenKeywords[normalized] = true
		}
	}
	return nil
}

func validateFixturePath(file string) error {
	if strings.TrimSpace(file) == "" {
		return errors.New("path is required")
	}
	if strings.ContainsRune(file, '\x00') {
		return errors.New("path contains NUL")
	}
	if strings.Contains(file, "\\") {
		return errors.New("path must use forward slashes")
	}
	if path.IsAbs(file) || path.Clean(file) != file || strings.HasPrefix(file, "../") || file == ".." {
		return fmt.Errorf("path %q must be a clean relative path", file)
	}
	if !fs.ValidPath(file) {
		return fmt.Errorf("path %q is not a valid fixture path", file)
	}
	return nil
}

func validateRepoPath(value string) error {
	raw := strings.ReplaceAll(strings.TrimSpace(value), "\\", "/")
	if raw == "" {
		return errors.New("path is required")
	}
	if strings.HasPrefix(raw, "/") {
		return fmt.Errorf("path %q must be relative", value)
	}
	for _, segment := range strings.Split(raw, "/") {
		if segment == ".." {
			return fmt.Errorf("path %q must not contain ..", value)
		}
	}
	if normalizeRepoPath(raw) == "" {
		return fmt.Errorf("path %q is empty after normalization", value)
	}
	return nil
}

// ReplayCase builds the deterministic review context for one corpus case from
// its material fixtures. It performs no model, network, or Git calls.
func ReplayCase(c Case, root fs.FS) (review.ReviewContext, error) {
	if root == nil {
		return review.ReviewContext{}, errors.New("eval: fixture filesystem is nil")
	}
	blocks := make([]review.LabeledText, 0, len(c.Materials))
	for _, material := range c.Materials {
		data, err := fs.ReadFile(root, material.File)
		if err != nil {
			return review.ReviewContext{}, fmt.Errorf("eval: case %q material %q: %w", c.ID, material.File, err)
		}
		blocks = append(blocks, review.LabeledText{Label: material.Label, Text: string(data)})
	}
	context := review.ReviewContext{Text: blocks}
	if err := context.Validate(); err != nil {
		return review.ReviewContext{}, fmt.Errorf("eval: case %q replay context: %w", c.ID, err)
	}
	return context, nil
}

// CaseSummary is a compact human and machine-readable view of one corpus case.
type CaseSummary struct {
	ID               string         `json:"id"`
	Title            string         `json:"title"`
	Mode             string         `json:"mode"`
	Source           string         `json:"source"`
	Clean            bool           `json:"clean"`
	ExpectedVerdict  review.Verdict `json:"expected_verdict"`
	ExpectedFindings int            `json:"expected_findings"`
	CriticalFindings int            `json:"critical_findings"`
	MaterialLabels   []string       `json:"material_labels"`
	Provenance       *Provenance    `json:"provenance,omitempty"`
}

// CorpusSummary is the machine-readable output of "minao-eval cases".
type CorpusSummary struct {
	SchemaVersion int           `json:"schema_version"`
	Name          string        `json:"name"`
	Description   string        `json:"description,omitempty"`
	Cases         []CaseSummary `json:"cases"`
}

// SummarizeCorpus returns deterministic metadata for every corpus case.
func SummarizeCorpus(corpus *Corpus) CorpusSummary {
	out := CorpusSummary{
		SchemaVersion: corpus.SchemaVersion,
		Name:          corpus.Name,
		Description:   corpus.Description,
		Cases:         make([]CaseSummary, 0, len(corpus.Cases)),
	}
	for _, c := range corpus.Cases {
		critical := 0
		for _, finding := range c.ExpectedFindings {
			if finding.Critical() {
				critical++
			}
		}
		labels := make([]string, 0, len(c.Materials))
		for _, material := range c.Materials {
			labels = append(labels, material.Label)
		}
		out.Cases = append(out.Cases, CaseSummary{
			ID:               c.ID,
			Title:            c.Title,
			Mode:             c.Mode,
			Source:           c.Source,
			Clean:            c.Clean,
			ExpectedVerdict:  c.ExpectedVerdict,
			ExpectedFindings: len(c.ExpectedFindings),
			CriticalFindings: critical,
			MaterialLabels:   labels,
			Provenance:       c.Provenance,
		})
	}
	return out
}

// CaseByID returns the case with the given id.
func CaseByID(corpus *Corpus, id string) (Case, bool) {
	if corpus == nil {
		return Case{}, false
	}
	for _, c := range corpus.Cases {
		if c.ID == id {
			return c, true
		}
	}
	return Case{}, false
}

func decodeStrictJSON(data []byte, out any, name string) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return fmt.Errorf("eval: decode %s: %w", name, err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("eval: decode %s: unexpected trailing data", name)
	}
	return nil
}

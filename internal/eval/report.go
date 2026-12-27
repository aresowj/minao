package eval

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aresowj/minao/internal/review"
)

// Sidecar is the optional metadata sidecar for a raw review report. It is
// stored next to a raw report as <report-base>.meta.json.
type Sidecar struct {
	CaseID string `json:"case_id,omitempty"`
	RunMetadata
}

// LoadReports loads saved reports from a JSON file or a directory tree. Raw
// minao review results may be paired with a .meta.json sidecar and named after
// a corpus case id (optionally followed by '.', '__', or '@' and a variant).
func LoadReports(path string, corpus *Corpus) ([]Report, error) {
	if corpus == nil {
		return nil, errors.New("eval: corpus is required")
	}
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("eval: reports path is required")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("eval: reports path %q: %w", path, err)
	}
	var files []string
	if info.IsDir() {
		err = filepath.WalkDir(path, func(current string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			name := entry.Name()
			if !strings.EqualFold(filepath.Ext(name), ".json") {
				return nil
			}
			if strings.HasSuffix(strings.ToLower(name), ".meta.json") {
				return nil
			}
			files = append(files, current)
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("eval: walk reports %q: %w", path, err)
		}
	} else {
		if strings.HasSuffix(strings.ToLower(filepath.Base(path)), ".meta.json") {
			return nil, fmt.Errorf("eval: %q is a metadata sidecar, not a report", path)
		}
		files = []string{path}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("eval: no saved report files found under %q", path)
	}
	sort.Strings(files)
	reports := make([]Report, 0, len(files))
	for _, file := range files {
		report, loadErr := loadReportFile(file, corpus)
		if loadErr != nil {
			return nil, loadErr
		}
		reports = append(reports, report)
	}
	sort.SliceStable(reports, func(i, j int) bool {
		if reports[i].SourcePath != reports[j].SourcePath {
			return reports[i].SourcePath < reports[j].SourcePath
		}
		return reports[i].CaseID < reports[j].CaseID
	})
	return reports, nil
}

func loadReportFile(file string, corpus *Corpus) (Report, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return Report{}, fmt.Errorf("eval: read report %q: %w", file, err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return Report{}, fmt.Errorf("eval: decode report %q: %w", file, err)
	}
	if top == nil {
		return Report{}, fmt.Errorf("eval: decode report %q: expected a JSON object", file)
	}
	_, hasResult := top["result"]
	_, hasSchema := top["schema_version"]
	_, hasCase := top["case_id"]
	if hasResult && hasSchema && hasCase {
		var envelope SavedReport
		if err := decodeStrictJSON(data, &envelope, "saved report "+filepath.Base(file)); err != nil {
			return Report{}, err
		}
		if envelope.SchemaVersion != SchemaVersion {
			return Report{}, fmt.Errorf("eval: report %q: unsupported schema_version %d (want %d)", file, envelope.SchemaVersion, SchemaVersion)
		}
		caseID := strings.TrimSpace(envelope.CaseID)
		if _, ok := CaseByID(corpus, caseID); !ok {
			return Report{}, fmt.Errorf("eval: report %q references unknown case %q", file, caseID)
		}
		metadata := envelope.Metadata
		result := envelope.Result
		resolved, err := resolveReportMetadata(metadata, result, caseByIDMust(corpus, caseID))
		if err != nil {
			return Report{}, fmt.Errorf("eval: report %q: %w", file, err)
		}
		if err := validateReportResult(result); err != nil {
			return Report{}, fmt.Errorf("eval: report %q: %w", file, err)
		}
		return Report{SourcePath: filepath.ToSlash(file), CaseID: caseID, Metadata: resolved, Result: result}, nil
	}

	var result review.ReviewResult
	if err := json.Unmarshal(data, &result); err != nil {
		return Report{}, fmt.Errorf("eval: decode raw report %q: %w", file, err)
	}
	if err := validateReportResult(result); err != nil {
		return Report{}, fmt.Errorf("eval: raw report %q: %w", file, err)
	}
	var metadata RunMetadata
	caseID := ""
	sidecarPath := strings.TrimSuffix(file, filepath.Ext(file)) + ".meta.json"
	sidecarData, sidecarErr := os.ReadFile(sidecarPath)
	switch {
	case sidecarErr == nil:
		var sidecar Sidecar
		if err := decodeStrictJSON(sidecarData, &sidecar, "sidecar "+filepath.Base(sidecarPath)); err != nil {
			return Report{}, err
		}
		metadata = sidecar.RunMetadata
		caseID = strings.TrimSpace(sidecar.CaseID)
	case !errors.Is(sidecarErr, os.ErrNotExist):
		return Report{}, fmt.Errorf("eval: read sidecar %q: %w", sidecarPath, sidecarErr)
	}
	if caseID == "" {
		inferred, err := inferCaseIDFromFilename(file, corpus)
		if err != nil {
			return Report{}, err
		}
		caseID = inferred
	}
	corpusCase, ok := CaseByID(corpus, caseID)
	if !ok {
		return Report{}, fmt.Errorf("eval: report %q references unknown case %q", file, caseID)
	}
	resolved, err := resolveReportMetadata(metadata, result, corpusCase)
	if err != nil {
		return Report{}, fmt.Errorf("eval: report %q: %w", file, err)
	}
	return Report{SourcePath: filepath.ToSlash(file), CaseID: caseID, Metadata: resolved, Result: result}, nil
}

func caseByIDMust(corpus *Corpus, id string) Case {
	c, _ := CaseByID(corpus, id)
	return c
}

func inferCaseIDFromFilename(file string, corpus *Corpus) (string, error) {
	base := filepath.Base(file)
	ext := filepath.Ext(base)
	name := strings.TrimSuffix(base, ext)
	best := ""
	for _, c := range corpus.Cases {
		if name == c.ID ||
			strings.HasPrefix(name, c.ID+".") ||
			strings.HasPrefix(name, c.ID+"__") ||
			strings.HasPrefix(name, c.ID+"@") {
			if len(c.ID) > len(best) {
				best = c.ID
			}
		}
	}
	if best == "" {
		return "", fmt.Errorf("eval: cannot map raw report %q to a corpus case; use a <case-id>.json filename, a .meta.json sidecar with case_id, or the saved report envelope", file)
	}
	return best, nil
}

// resolveReportMetadata fills provider/model and latency from actual attempt
// records when explicit metadata is absent and validates metadata values.
func resolveReportMetadata(metadata RunMetadata, result review.ReviewResult, corpusCase Case) (RunMetadata, error) {
	resolved := metadata
	resolved.Mode = strings.TrimSpace(resolved.Mode)
	if resolved.Mode == "" {
		resolved.Mode = corpusCase.Mode
	}
	if resolved.Mode != corpusCase.Mode {
		return RunMetadata{}, fmt.Errorf("metadata mode %q does not match corpus case mode %q", resolved.Mode, corpusCase.Mode)
	}
	resolved.Provider = strings.TrimSpace(resolved.Provider)
	resolved.Model = strings.TrimSpace(resolved.Model)
	resolved.PromptVersion = strings.TrimSpace(resolved.PromptVersion)
	resolved.ContextStrategy = strings.TrimSpace(resolved.ContextStrategy)

	if len(result.Attempts) > 0 {
		if resolved.Provider == "" {
			for _, attempt := range result.Attempts {
				if provider := strings.TrimSpace(attempt.Model.Provider); provider != "" {
					resolved.Provider = provider
					break
				}
			}
		}
		if resolved.Model == "" {
			for _, attempt := range result.Attempts {
				if model := strings.TrimSpace(attempt.Model.String()); model != "" {
					resolved.Model = model
					break
				}
			}
		}
	}
	if resolved.Provider == "" && resolved.Model != "" {
		if provider, _, ok := strings.Cut(resolved.Model, "/"); ok && provider != "" {
			resolved.Provider = provider
		}
	}
	if resolved.LatencyMS == nil {
		var total int64
		for _, attempt := range result.Attempts {
			if attempt.DurationMilliseconds > 0 {
				total += attempt.DurationMilliseconds
			}
		}
		if total > 0 {
			resolved.LatencyMS = &total
		}
	}
	if resolved.LatencyMS != nil && *resolved.LatencyMS < 0 {
		return RunMetadata{}, errors.New("metadata latency_ms must not be negative")
	}
	if resolved.Tokens != nil {
		if resolved.Tokens.Input < 0 || resolved.Tokens.Output < 0 || resolved.Tokens.Total < 0 {
			return RunMetadata{}, errors.New("metadata tokens must not be negative")
		}
		if resolved.Tokens.Input == 0 && resolved.Tokens.Output == 0 && resolved.Tokens.Total == 0 {
			return RunMetadata{}, errors.New("metadata tokens must report a non-zero value")
		}
	}
	if resolved.CostUSD != nil && (*resolved.CostUSD < 0 || *resolved.CostUSD != *resolved.CostUSD) {
		return RunMetadata{}, errors.New("metadata cost_usd must be a non-negative number")
	}
	if resolved.Fix != nil {
		if !resolved.Fix.Attempted && resolved.Fix.Success != nil {
			return RunMetadata{}, errors.New("metadata fix.success requires fix.attempted=true")
		}
	}
	return resolved, nil
}

func missingMetadata(metadata RunMetadata) []string {
	var missing []string
	if metadata.Provider == "" {
		missing = append(missing, MissingProvider)
	}
	if metadata.Model == "" {
		missing = append(missing, MissingModel)
	}
	if metadata.PromptVersion == "" {
		missing = append(missing, MissingPromptVersion)
	}
	if metadata.ContextStrategy == "" {
		missing = append(missing, MissingContextStrategy)
	}
	if metadata.LatencyMS == nil {
		missing = append(missing, MissingLatencyMS)
	}
	if metadata.Tokens == nil {
		missing = append(missing, MissingTokens)
	}
	if metadata.CostUSD == nil {
		missing = append(missing, MissingCostUSD)
	}
	if metadata.Fix == nil || (metadata.Fix.Attempted && metadata.Fix.Success == nil) {
		missing = append(missing, MissingFixOutcome)
	}
	return missing
}

func validateReportResult(result review.ReviewResult) error {
	if !result.Status.Valid() {
		return fmt.Errorf("result status %q is missing or invalid", result.Status)
	}
	if result.Status == review.StatusCompleted {
		if !result.Verdict.Valid() {
			return fmt.Errorf("completed result verdict %q is missing or invalid", result.Verdict)
		}
	} else if result.Verdict != "" {
		return fmt.Errorf("result verdict must be empty when status is %q", result.Status)
	}
	for i, finding := range result.Findings {
		if err := finding.Validate(); err != nil {
			return fmt.Errorf("result findings[%d]: %w", i, err)
		}
	}
	for i, attempt := range result.Attempts {
		if !attempt.Status.Valid() {
			return fmt.Errorf("result attempts[%d].status %q is invalid", i, attempt.Status)
		}
		if attempt.Verdict != "" {
			if !attempt.Verdict.Valid() {
				return fmt.Errorf("result attempts[%d].verdict %q is invalid", i, attempt.Verdict)
			}
			if attempt.Status != review.StatusCompleted {
				return fmt.Errorf("result attempts[%d].verdict must be empty when status is %q", i, attempt.Status)
			}
		}
	}
	return nil
}

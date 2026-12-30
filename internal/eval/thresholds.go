package eval

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
)

// Thresholds configures regression gates for aggregated evaluation metrics.
// A configured threshold fails closed when its metric has no available data.
type Thresholds struct {
	SchemaVersion            int      `json:"schema_version"`
	MinPrecision             *float64 `json:"min_precision,omitempty"`
	MinRecall                *float64 `json:"min_recall,omitempty"`
	MinCriticalRecall        *float64 `json:"min_critical_recall,omitempty"`
	MinLocationAccuracy      *float64 `json:"min_location_accuracy,omitempty"`
	MinFixSuccessRate        *float64 `json:"min_fix_success_rate,omitempty"`
	MaxFalseApprovals        *int     `json:"max_false_approvals,omitempty"`
	MaxDuplicates            *int     `json:"max_duplicates,omitempty"`
	MaxP95LatencyMS          *float64 `json:"max_p95_latency_ms,omitempty"`
	MaxTokensPerValidFinding *float64 `json:"max_tokens_per_valid_finding,omitempty"`
	MaxCostPerValidFinding   *float64 `json:"max_cost_per_valid_finding,omitempty"`
}

// ThresholdCheck is one evaluated regression threshold.
type ThresholdCheck struct {
	Name       string   `json:"name"`
	Comparison string   `json:"comparison"`
	Limit      float64  `json:"limit"`
	Actual     *float64 `json:"actual"`
	Passed     bool     `json:"passed"`
	Reason     string   `json:"reason,omitempty"`
}

// ThresholdReport is the complete threshold evaluation result.
type ThresholdReport struct {
	Passed bool             `json:"passed"`
	Checks []ThresholdCheck `json:"checks"`
}

// LoadThresholdsFile loads and validates one thresholds document.
func LoadThresholdsFile(path string) (*Thresholds, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("eval: thresholds path is required")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("eval: read thresholds %q: %w", path, err)
	}
	return ParseThresholds(data)
}

// ParseThresholds decodes and validates a thresholds document.
func ParseThresholds(data []byte) (*Thresholds, error) {
	var thresholds Thresholds
	if err := decodeStrictJSON(data, &thresholds, "thresholds"); err != nil {
		return nil, err
	}
	if err := ValidateThresholds(&thresholds); err != nil {
		return nil, err
	}
	return &thresholds, nil
}

// ValidateThresholds rejects unsupported versions and out-of-range values.
func ValidateThresholds(thresholds *Thresholds) error {
	if thresholds == nil {
		return errors.New("eval: thresholds are nil")
	}
	if thresholds.SchemaVersion != SchemaVersion {
		return fmt.Errorf("eval: unsupported thresholds schema_version %d (want %d)", thresholds.SchemaVersion, SchemaVersion)
	}
	rateChecks := []struct {
		name  string
		value *float64
	}{
		{"min_precision", thresholds.MinPrecision},
		{"min_recall", thresholds.MinRecall},
		{"min_critical_recall", thresholds.MinCriticalRecall},
		{"min_location_accuracy", thresholds.MinLocationAccuracy},
		{"min_fix_success_rate", thresholds.MinFixSuccessRate},
	}
	for _, check := range rateChecks {
		if check.value == nil {
			continue
		}
		if err := validateFiniteInRange(check.name, *check.value, 0, 1); err != nil {
			return err
		}
	}
	countChecks := []struct {
		name  string
		value *int
	}{
		{"max_false_approvals", thresholds.MaxFalseApprovals},
		{"max_duplicates", thresholds.MaxDuplicates},
	}
	for _, check := range countChecks {
		if check.value == nil {
			continue
		}
		if *check.value < 0 {
			return fmt.Errorf("eval: thresholds %s must not be negative", check.name)
		}
	}
	nonNegativeChecks := []struct {
		name  string
		value *float64
	}{
		{"max_p95_latency_ms", thresholds.MaxP95LatencyMS},
		{"max_tokens_per_valid_finding", thresholds.MaxTokensPerValidFinding},
		{"max_cost_per_valid_finding", thresholds.MaxCostPerValidFinding},
	}
	for _, check := range nonNegativeChecks {
		if check.value == nil {
			continue
		}
		if err := validateFiniteInRange(check.name, *check.value, 0, math.MaxFloat64); err != nil {
			return err
		}
	}
	return nil
}

func validateFiniteInRange(name string, value, min, max float64) error {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return fmt.Errorf("eval: thresholds %s must be finite", name)
	}
	if value < min || value > max {
		return fmt.Errorf("eval: thresholds %s must be between %g and %g", name, min, max)
	}
	return nil
}

// EvaluateThresholds evaluates every configured threshold against metrics.
// Regression gates always require zero incomplete (failed/skipped) runs and
// fail closed when any report did not complete.
func EvaluateThresholds(metrics Metrics, thresholds *Thresholds) ThresholdReport {
	report := ThresholdReport{Passed: true}
	if thresholds == nil {
		return report
	}
	incompleteActual := float64(metrics.IncompleteRuns)
	incompleteCheck := ThresholdCheck{
		Name:       "incomplete_runs",
		Comparison: "max",
		Limit:      0,
		Actual:     &incompleteActual,
		Passed:     metrics.IncompleteRuns == 0,
	}
	if !incompleteCheck.Passed {
		incompleteCheck.Reason = fmt.Sprintf("%d saved report(s) did not complete (failed or skipped); regression gate fails closed", metrics.IncompleteRuns)
		report.Passed = false
	}
	report.Checks = append(report.Checks, incompleteCheck)
	add := func(name, comparison string, limit float64, actual *float64, unavailableReason string) {
		check := ThresholdCheck{Name: name, Comparison: comparison, Limit: limit, Actual: actual}
		switch {
		case actual == nil:
			check.Passed = false
			check.Reason = unavailableReason
		case comparison == "min":
			check.Passed = *actual >= limit
			if !check.Passed {
				check.Reason = fmt.Sprintf("actual %g is below minimum %g", *actual, limit)
			}
		default:
			check.Passed = *actual <= limit
			if !check.Passed {
				check.Reason = fmt.Sprintf("actual %g exceeds maximum %g", *actual, limit)
			}
		}
		if !check.Passed {
			report.Passed = false
		}
		report.Checks = append(report.Checks, check)
	}
	if thresholds.MinPrecision != nil {
		add("min_precision", "min", *thresholds.MinPrecision, metrics.Precision, "metric unavailable: no reports were scored")
	}
	if thresholds.MinRecall != nil {
		add("min_recall", "min", *thresholds.MinRecall, metrics.Recall, "metric unavailable: no expected findings were scored")
	}
	if thresholds.MinCriticalRecall != nil {
		add("min_critical_recall", "min", *thresholds.MinCriticalRecall, metrics.CriticalRecall, "metric unavailable: corpus has no critical findings")
	}
	if thresholds.MinLocationAccuracy != nil {
		add("min_location_accuracy", "min", *thresholds.MinLocationAccuracy, metrics.LocationAccuracy, "metric unavailable: no expected findings were matched")
	}
	if thresholds.MinFixSuccessRate != nil {
		add("min_fix_success_rate", "min", *thresholds.MinFixSuccessRate, metrics.FixSuccessRate, "metric unavailable: no fix attempts with known outcomes were reported")
	}
	if thresholds.MaxFalseApprovals != nil {
		actual := float64(metrics.FalseApprovals)
		add("max_false_approvals", "max", float64(*thresholds.MaxFalseApprovals), &actual, "metric unavailable: false approvals were not scored")
	}
	if thresholds.MaxDuplicates != nil {
		actual := float64(metrics.DuplicateFindings)
		add("max_duplicates", "max", float64(*thresholds.MaxDuplicates), &actual, "metric unavailable: duplicate findings were not scored")
	}
	if thresholds.MaxP95LatencyMS != nil {
		add("max_p95_latency_ms", "max", *thresholds.MaxP95LatencyMS, metrics.LatencyP95MS, "metric unavailable: no saved report supplied latency_ms or attempt duration_ms")
	}
	if thresholds.MaxTokensPerValidFinding != nil {
		reason := metrics.Tokens.Note
		if reason == "" {
			reason = "metric unavailable: no saved report supplied token usage"
		}
		add("max_tokens_per_valid_finding", "max", *thresholds.MaxTokensPerValidFinding, metrics.Tokens.PerValidFinding, "metric unavailable: "+reason)
	}
	if thresholds.MaxCostPerValidFinding != nil {
		reason := metrics.Cost.Note
		if reason == "" {
			reason = "metric unavailable: no saved report supplied cost_usd"
		}
		add("max_cost_per_valid_finding", "max", *thresholds.MaxCostPerValidFinding, metrics.Cost.PerValidFinding, "metric unavailable: "+reason)
	}
	return report
}

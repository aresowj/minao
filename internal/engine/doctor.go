package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
	rt "github.com/aresowj/minao/internal/runtime"
)

const (
	// DefaultDoctorProbeTimeout bounds one live connectivity probe.
	DefaultDoctorProbeTimeout = 45 * time.Second
)

// DoctorOptions controls local discovery and optional live connectivity probes.
type DoctorOptions struct {
	Provider       string
	ModelOverride  string
	EffortOverride string
	DiscoveryOnly  bool
	Timeout        time.Duration
	ProjectRoot    string
	Home           string
	PathEnv        string
	Check          provider.CheckOptions
	BinaryResolver func(provider.ResolvedProvider) (string, error)
}

// DoctorProvider is one provider's secret-free diagnostic record. JSON field
// names preserve the legacy doctor report contract.
type DoctorProvider struct {
	Provider       string   `json:"provider"`
	Harness        string   `json:"harness"`
	Binary         string   `json:"binary"`
	ResolvedBinary string   `json:"resolvedBinary,omitempty"`
	BinaryStatus   string   `json:"binaryStatus"`
	Model          string   `json:"model"`
	Effort         string   `json:"effort"`
	PromptFile     string   `json:"promptFile"`
	PromptExists   bool     `json:"promptExists"`
	AuthStatus     string   `json:"authStatus"`
	AuthDetail     string   `json:"authDetail,omitempty"`
	AuthEnvFound   []string `json:"authEnvFound,omitempty"`
	ProfilesFound  []string `json:"profilesFound,omitempty"`
	ProbeStatus    string   `json:"probeStatus"`
	ProbeDetail    string   `json:"probeDetail"`
}

// DoctorReport is the result of Doctor. Provider probe failures are reported
// in the entries and make OK false rather than hiding earlier entries behind
// an error return.
type DoctorReport struct {
	Providers []DoctorProvider `json:"providers"`
}

// OK reports whether every provider entry passed its discovery or live probe.
func (r DoctorReport) OK() bool {
	for _, entry := range r.Providers {
		if entry.ProbeStatus != "OK" && entry.ProbeStatus != "SKIPPED" {
			return false
		}
	}
	return true
}

// ExitCode maps the report to the legacy doctor exit status.
func (r DoctorReport) ExitCode() int {
	if r.OK() {
		return ExitSuccess
	}
	return ExitFailure
}

// Prober is implemented by backends that expose a bounded live connectivity
// probe distinct from a review execution.
type Prober interface {
	Probe(ctx context.Context, model review.Model) error
}

// Doctor ports pr-review-doctor.sh: local binary, prompt, credential, backend,
// and capability evaluation, optionally followed by one live probe per
// provider. It never logs credential values or raw model output.
func (e *Engine) Doctor(ctx context.Context, opts DoctorOptions) (DoctorReport, error) {
	if e == nil || e.registry == nil {
		return DoctorReport{}, review.WrapError(review.ClassInvalidRequest, "engine.Doctor", errors.New("registry is nil"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return DoctorReport{}, wrapContextError("engine.Doctor", err)
	}
	if err := e.registry.Validate(); err != nil {
		return DoctorReport{}, review.WrapError(review.ClassInvalidRequest, "engine.Doctor", err)
	}
	if opts.Timeout < 0 {
		return DoctorReport{}, review.WrapError(review.ClassInvalidRequest, "engine.Doctor", errors.New("timeout must not be negative"))
	}
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = DefaultDoctorProbeTimeout
	}
	if timeout < time.Second {
		return DoctorReport{}, review.WrapError(review.ClassInvalidRequest, "engine.Doctor", errors.New("timeout must be at least one second"))
	}

	var providerNames []string
	if strings.TrimSpace(opts.Provider) != "" {
		rp, err := e.registry.ValidateProvider(opts.Provider)
		if err != nil {
			return DoctorReport{}, review.WrapError(review.ClassInvalidRequest, "engine.Doctor", err)
		}
		providerNames = []string{rp.Name}
	} else {
		providerNames = make([]string, 0, len(e.registry.Providers))
		for name := range e.registry.Providers {
			providerNames = append(providerNames, name)
		}
		sort.Strings(providerNames)
	}

	report := DoctorReport{Providers: make([]DoctorProvider, 0, len(providerNames))}
	home := opts.Home
	if strings.TrimSpace(home) == "" {
		if resolved, err := e.discovery.HomeDir(); err == nil {
			home = resolved
		} else if resolved, err := os.UserHomeDir(); err == nil {
			home = resolved
		}
	}
	pathEnv := opts.PathEnv
	if pathEnv == "" {
		pathEnv = os.Getenv("PATH")
	}

	for _, providerName := range providerNames {
		if err := ctx.Err(); err != nil {
			return report, wrapContextError("engine.Doctor", err)
		}
		rp, err := e.registry.ValidateProvider(providerName)
		if err != nil {
			return report, review.WrapError(review.ClassInvalidRequest, "engine.Doctor", err)
		}
		entry := DoctorProvider{
			Provider:     rp.Name,
			Harness:      rp.HarnessName,
			Binary:       rp.Harness.Binary,
			Model:        rp.Provider.Model,
			Effort:       effectiveProviderEffort(rp.Provider),
			PromptFile:   rp.Harness.PromptFile,
			AuthStatus:   "MISSING",
			ProbeStatus:  "ERROR",
			PromptExists: true,
		}
		if strings.TrimSpace(opts.Provider) != "" {
			if strings.TrimSpace(opts.ModelOverride) != "" {
				entry.Model = strings.TrimSpace(opts.ModelOverride)
			}
			if strings.TrimSpace(opts.EffortOverride) != "" {
				entry.Effort = strings.TrimSpace(opts.EffortOverride)
			}
		}

		// Binary discovery.
		binaryFailed := false
		if rp.Harness.Kind == "http" {
			entry.BinaryStatus = "N/A"
		} else {
			resolved, resolveErr := resolveDoctorBinary(rp, opts.BinaryResolver, home, pathEnv)
			if resolveErr != nil || strings.TrimSpace(resolved) == "" {
				entry.BinaryStatus = "MISSING"
				probeDetail := fmt.Sprintf("Binary '%s' not found", rp.Harness.Binary)
				if opts.BinaryResolver == nil && strings.TrimSpace(pathEnv) == "" {
					probeDetail = fmt.Sprintf("Binary '%s' not found on PATH", rp.Harness.Binary)
				}
				entry.ProbeStatus = "MISSING_BINARY"
				entry.ProbeDetail = probeDetail
				binaryFailed = true
			} else {
				entry.BinaryStatus = "FOUND"
				entry.ResolvedBinary = resolved
			}
		}

		// Prompt asset availability. Embedded prompts are always present unless
		// the caller explicitly asks to inspect a project asset root.
		if strings.TrimSpace(opts.ProjectRoot) != "" && rp.Harness.PromptFile != "" {
			path := filepath.Join(opts.ProjectRoot, filepath.FromSlash(rp.Harness.PromptFile))
			if info, statErr := os.Stat(path); statErr != nil || info.IsDir() {
				entry.PromptExists = false
			}
		}
		promptFailed := !entry.PromptExists

		// Credential/profile discovery uses the injected Discovery port only.
		entry.AuthEnvFound = doctorAuthEnvs(e.discovery, rp.Provider)
		if !opts.Check.DisableProfileAuth {
			entry.ProfilesFound = doctorProfiles(e.discovery, rp.Provider)
		}
		authOK, authReason := provider.CheckCandidateUsability(ctx, e.registry, rp.Name, entry.Model, e.discovery, opts.Check)
		if err := ctx.Err(); err != nil {
			return report, wrapContextError("engine.Doctor", err)
		}
		if authOK {
			entry.AuthStatus = "FOUND"
		}
		entry.AuthDetail = safeDetail(authReason)

		if binaryFailed || promptFailed || !authOK {
			switch {
			case binaryFailed:
				// Already set MISSING_BINARY.
			case promptFailed:
				entry.ProbeStatus = "MISSING_PROMPT"
				entry.ProbeDetail = fmt.Sprintf("Prompt file '%s' not found", rp.Harness.PromptFile)
			default:
				entry.ProbeStatus = "MISSING_AUTH"
				entry.ProbeDetail = safeDetail(authReason)
				if entry.ProbeDetail == "" {
					entry.ProbeDetail = "no usable credential or profile authentication"
				}
			}
			report.Providers = append(report.Providers, entry)
			continue
		}

		// Local backend and capability validation before any live model call.
		sel := provider.Selection{
			Provider: rp.Name,
			Harness:  rp.HarnessName,
			Model:    entry.Model,
			Effort:   entry.Effort,
			Source:   "provider",
		}
		route, planErr := e.planSelection(ctx, sel, RouteInput{RequireAuth: false}, false)
		if planErr != nil {
			entry.ProbeStatus = classifyDoctorFailure(planErr, planErr.Error())
			entry.ProbeDetail = safeDetail(planErr.Error())
			report.Providers = append(report.Providers, entry)
			continue
		}
		localCtx, localCancel := context.WithTimeout(ctx, timeout)
		localErr := route.Backend.Doctor(localCtx, route.Model)
		localTimedOut := localCtx.Err() == context.DeadlineExceeded
		localCancel()
		if err := ctx.Err(); err != nil {
			return report, wrapContextError("engine.Doctor", err)
		}
		if localErr != nil || localTimedOut {
			if localErr == nil {
				localErr = fmt.Errorf("local doctor check timed out after %s", timeout)
			}
			entry.ProbeStatus = classifyDoctorFailure(localErr, localErr.Error())
			if entry.ProbeStatus == "ERROR" && localTimedOut {
				entry.ProbeStatus = "TIMEOUT"
			}
			if entry.ProbeStatus == "TIMEOUT" {
				entry.ProbeDetail = fmt.Sprintf("local check timed out after %s", timeout)
			} else {
				entry.ProbeDetail = safeDetail(localErr.Error())
			}
			report.Providers = append(report.Providers, entry)
			continue
		}

		if opts.DiscoveryOnly {
			entry.ProbeStatus = "SKIPPED"
			entry.ProbeDetail = "discovery-only"
			report.Providers = append(report.Providers, entry)
			continue
		}

		probeCtx, probeCancel := context.WithTimeout(ctx, timeout)
		probeResult, probeErr := runLiveProbe(probeCtx, route, timeout)
		probeTimedOut := probeCtx.Err() == context.DeadlineExceeded
		probeCancel()
		if err := ctx.Err(); err != nil {
			return report, wrapContextError("engine.Doctor", err)
		}
		if probeTimedOut && (probeErr == nil || !isTimeoutError(probeErr)) {
			probeErr = context.DeadlineExceeded
		}
		success := false
		text := ""
		switch {
		case probeErr != nil:
			text = probeErr.Error()
		case probeTimedOut:
			text = "probe timed out"
		case probeResult.Status == review.StatusCompleted:
			success = true
		default:
			text = probeResult.Reason
			if text == "" {
				text = "probe returned status " + string(probeResult.Status)
			}
		}
		if success {
			entry.ProbeStatus = "OK"
			entry.ProbeDetail = "Model responded"
		} else {
			if probeTimedOut {
				entry.ProbeStatus = "TIMEOUT"
				entry.ProbeDetail = fmt.Sprintf("probe timed out after %s", timeout)
			} else {
				entry.ProbeStatus = classifyDoctorFailure(probeErr, text)
				entry.ProbeDetail = safeDetail(text)
			}
		}
		report.Providers = append(report.Providers, entry)
	}
	return report, nil
}

func resolveDoctorBinary(rp provider.ResolvedProvider, resolver func(provider.ResolvedProvider) (string, error), home, pathEnv string) (string, error) {
	if resolver != nil {
		return resolver(rp)
	}
	names := make([]string, 0, 1+len(rp.Harness.FallbackBinaries))
	if strings.TrimSpace(rp.Harness.Binary) != "" {
		names = append(names, rp.Harness.Binary)
	}
	for _, fallback := range rp.Harness.FallbackBinaries {
		if strings.TrimSpace(fallback) != "" {
			names = append(names, fallback)
		}
	}
	if len(names) == 0 {
		return "", errors.New("harness declares no binary")
	}
	return rt.ResolveBinary(home, pathEnv, names...)
}

func doctorAuthEnvs(discovery provider.Discovery, p provider.Provider) []string {
	if discovery == nil {
		return nil
	}
	found := make([]string, 0, len(p.AuthEnvVars))
	for _, name := range p.AuthEnvVars {
		if strings.TrimSpace(name) == "" {
			continue
		}
		if discovery.HasEnv(name) {
			found = append(found, name)
		}
	}
	return found
}

func doctorProfiles(discovery provider.Discovery, p provider.Provider) []string {
	if discovery == nil {
		return nil
	}
	found := make([]string, 0, len(p.ProfilePaths))
	for _, pattern := range p.ProfilePaths {
		expanded := pattern
		if pattern == "~" || strings.HasPrefix(pattern, "~/") {
			if home, err := discovery.HomeDir(); err == nil && home != "" {
				if pattern == "~" {
					expanded = home
				} else {
					expanded = filepath.Join(home, filepath.FromSlash(strings.TrimPrefix(pattern, "~/")))
				}
			}
		}
		if expanded != "" && discovery.Exists(expanded) {
			found = append(found, pattern)
		}
	}
	return found
}

func runLiveProbe(ctx context.Context, route RoutePlan, timeout time.Duration) (review.ExecutionResult, error) {
	if prober, ok := route.Backend.(Prober); ok {
		if err := prober.Probe(ctx, route.Model); err != nil {
			return review.ExecutionResult{}, err
		}
		return review.ExecutionResult{Status: review.StatusCompleted}, nil
	}
	timeoutSeconds := int(timeout / time.Second)
	if timeoutSeconds <= 0 {
		timeoutSeconds = 1
	}
	req := review.ExecutionRequest{
		RequestID:    "doctor-" + route.Selection.Provider,
		Model:        route.Model,
		Instructions: "Connectivity check. Reply with exactly: OK",
		Context: review.ReviewContext{
			Text: []review.LabeledText{{Label: "doctor-connectivity", Text: "Connectivity check. Reply with exactly: OK"}},
		},
		TimeoutSeconds: timeoutSeconds,
	}
	return route.Backend.Execute(ctx, req, review.NopObserver)
}

var (
	doctorTimeoutPattern = regexp.MustCompile(`(?i)(timed out|timeout|deadline exceeded)`)
	doctorQuotaPattern   = regexp.MustCompile(`(?i)(429|rate[ _-]?limit|quota|cooldown|resource[ _-]?exhausted|insufficient[ _-]?quota|credit balance|overloaded)`)
	doctorAuthPattern    = regexp.MustCompile(`(?i)(401|403|unauthori[sz]ed|unauthenticated|api[ _-]?key|not logged in|login|expired|invalid.{0,12}key|credentials?|forbidden|authentication)`)
	doctorModelPattern   = regexp.MustCompile(`(?i)(model.{0,20}not found|unknown model|invalid model|unsupported model|404)`)
)

func classifyDoctorFailure(err error, text string) string {
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, review.ErrTimeout) || review.ErrorClassOf(err) == review.ClassTimeout {
			return "TIMEOUT"
		}
	}
	combined := text
	if err != nil {
		combined += " " + err.Error()
	}
	switch {
	case doctorTimeoutPattern.MatchString(combined):
		return "TIMEOUT"
	case doctorQuotaPattern.MatchString(combined):
		return "QUOTA_OR_COOLDOWN"
	case doctorAuthPattern.MatchString(combined):
		return "UNAUTHENTICATED"
	case doctorModelPattern.MatchString(combined):
		return "MODEL_UNAVAILABLE"
	default:
		return "ERROR"
	}
}

func safeDetail(value string) string {
	cleaned := safeText(value)
	if len(cleaned) > 180 {
		cleaned = cleaned[:177] + "..."
	}
	return cleaned
}

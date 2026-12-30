package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/aresowj/minao/internal/input/privacy"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/rules"
)

// Preview is the safe, content-free description of a dry run.
type Preview struct {
	Provider          string              `json:"provider"`
	Harness           string              `json:"harness"`
	Model             string              `json:"model"`
	Effort            string              `json:"effort,omitempty"`
	Source            string              `json:"source"`
	Backend           string              `json:"backend"`
	TimeoutSeconds    int                 `json:"timeout_seconds"`
	Profile           string              `json:"profile,omitempty"`
	Candidates        []PreviewCandidate  `json:"candidates,omitempty"`
	Limits            PreviewLimits       `json:"limits"`
	AutoFix           bool                `json:"auto_fix"`
	DryRun            bool                `json:"dry_run"`
	PromptFile        string              `json:"prompt_file,omitempty"`
	PromptBytes       int                 `json:"prompt_bytes"`
	PromptSHA256      string              `json:"prompt_sha256"`
	InstructionsBytes int                 `json:"instructions_bytes"`
	PathRules         []PreviewPathRule   `json:"path_rules,omitempty"`
	Excluded          []string            `json:"excluded,omitempty"`
	Input             InputPreview        `json:"input"`
	Capabilities      review.Capabilities `json:"capabilities"`
	Limitations       []string            `json:"limitations,omitempty"`
}

// PreviewCandidate identifies one effective provider/model candidate in route
// order without exposing credentials, endpoints, or executable paths.
type PreviewCandidate struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// PreviewPathRule identifies one applicable trusted path rule without exposing
// its instructions. MatchedPaths names the specific changed paths that
// triggered the rule, sanitized and bounded.
type PreviewPathRule struct {
	ID           string   `json:"id"`
	MatchedPaths []string `json:"matched_paths,omitempty"`
}

// PreviewLimits reports the effective bounded run limits for a preview.
type PreviewLimits struct {
	MaxAttempts            int `json:"max_attempts"`
	TimeoutSeconds         int `json:"timeout_seconds,omitempty"`
	AttemptTimeoutSeconds  int `json:"attempt_timeout_seconds,omitempty"`
	TotalBudgetSeconds     int `json:"total_budget_seconds,omitempty"`
	StepBudgetSeconds      int `json:"step_budget_seconds,omitempty"`
	TimeoutOverrideSeconds int `json:"timeout_override_seconds,omitempty"`
}

// InputPreview describes collected material without its content or image bytes.
type InputPreview struct {
	Text           []TextPreview       `json:"text,omitempty"`
	Attachments    []AttachmentPreview `json:"attachments,omitempty"`
	Git            *review.GitScope    `json:"git,omitempty"`
	Limitations    []string            `json:"limitations,omitempty"`
	WorkspaceGiven bool                `json:"workspace_given"`
}

// TextPreview describes one labeled material block. Preview is populated only
// when the caller explicitly opts into a bounded, redacted dry-run preview.
type TextPreview struct {
	Label   string `json:"label"`
	Bytes   int    `json:"bytes"`
	Preview string `json:"preview,omitempty"`
}

// AttachmentPreview describes one attachment without its path or bytes.
type AttachmentPreview struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
}

func (e *Engine) buildPreview(route RoutePlan, composed, instructions string, material review.ReviewContext, opts RunOptions, profile *effectiveProfile, matchedRules []rules.Matched) Preview {
	digest := sha256.Sum256([]byte(composed))
	timeout := previewTimeoutSeconds(route.TimeoutSeconds, profile)
	preview := Preview{
		Provider:          route.Selection.Provider,
		Harness:           route.Selection.Harness,
		Model:             route.Selection.Model,
		Effort:            route.Selection.Effort,
		Source:            route.Selection.Source,
		Backend:           route.BackendID,
		TimeoutSeconds:    timeout,
		Profile:           previewProfileName(profile),
		Candidates:        e.previewCandidates(route, profile),
		Limits:            previewLimits(opts, timeout, profile),
		AutoFix:           opts.AutoFix,
		DryRun:            true,
		PromptFile:        route.Resolved.Harness.PromptFile,
		PromptBytes:       len(composed),
		PromptSHA256:      hex.EncodeToString(digest[:]),
		InstructionsBytes: len(instructions),
		PathRules:         previewPathRules(matchedRules),
		Excluded:          normalizeExcludes(opts.Excludes),
		Capabilities:      route.Capabilities,
		Limitations:       append([]string(nil), material.Limitations...),
		Input: InputPreview{
			Git:            cloneGitScope(material.Git),
			Limitations:    append([]string(nil), material.Limitations...),
			WorkspaceGiven: strings.TrimSpace(material.Workspace) != "",
		},
	}
	previewBudget := privacy.MaxTotalPreviewBytes
	for _, block := range material.Text {
		item := TextPreview{
			Label: safeLabel(block.Label),
			Bytes: len(block.Text),
		}
		if opts.PreviewFiles && previewBudget > 0 {
			limit := privacy.MaxPreviewBytes
			if previewBudget < limit {
				limit = previewBudget
			}
			previewText, _ := privacy.SanitizePreview(block.Text, limit)
			item.Preview = previewText
			previewBudget -= len(previewText)
		}
		preview.Input.Text = append(preview.Input.Text, item)
	}
	for _, attachment := range material.Attachments {
		preview.Input.Attachments = append(preview.Input.Attachments, AttachmentPreview{
			Name:      safeLabel(attachment.Name),
			MediaType: strings.ToLower(strings.TrimSpace(attachment.MediaType)),
			SizeBytes: attachment.SizeBytes,
			SHA256:    attachment.SHA256,
		})
	}
	return preview
}

func previewPathRules(matched []rules.Matched) []PreviewPathRule {
	if len(matched) == 0 {
		return nil
	}
	out := make([]PreviewPathRule, 0, len(matched))
	for _, item := range matched {
		entry := PreviewPathRule{ID: item.Rule.ID}
		seen := make(map[string]bool)
		for _, change := range item.Changes {
			label := previewChangeLabel(change)
			if label == "" || seen[label] {
				continue
			}
			seen[label] = true
			entry.MatchedPaths = append(entry.MatchedPaths, label)
			if len(entry.MatchedPaths) >= 8 {
				break
			}
		}
		out = append(out, entry)
	}
	return out
}

func previewChangeLabel(change rules.Change) string {
	label := safeLabel(change.Path)
	if change.OldPath != "" && change.OldPath != change.Path {
		label = truncateLabel(safeLabel(change.OldPath)+" -> "+label, 200)
	}
	return label
}

func previewProfileName(profile *effectiveProfile) string {
	if profile == nil {
		return ""
	}
	return safeLabel(profile.name)
}

func previewTimeoutSeconds(routeTimeout int, profile *effectiveProfile) int {
	if profile != nil && profile.profile.TotalBudgetSeconds > 0 &&
		routeTimeout > profile.profile.TotalBudgetSeconds {
		return profile.profile.TotalBudgetSeconds
	}
	return routeTimeout
}

func previewLimits(opts RunOptions, timeoutSeconds int, profile *effectiveProfile) PreviewLimits {
	limits := PreviewLimits{
		MaxAttempts:            opts.MaxAttempts,
		TimeoutSeconds:         timeoutSeconds,
		StepBudgetSeconds:      durationSeconds(opts.StepBudget),
		TimeoutOverrideSeconds: durationSeconds(opts.TimeoutOverride),
	}
	if profile != nil {
		limits.AttemptTimeoutSeconds = profile.profile.AttemptTimeoutSeconds
		limits.TotalBudgetSeconds = profile.profile.TotalBudgetSeconds
		if limits.MaxAttempts == 0 {
			limits.MaxAttempts = profile.profile.MaxAttempts
		}
	}
	if limits.MaxAttempts == 0 {
		limits.MaxAttempts = DefaultMaxAttempts
	}
	return limits
}

func (e *Engine) previewCandidates(route RoutePlan, profile *effectiveProfile) []PreviewCandidate {
	out := make([]PreviewCandidate, 0, 4)
	seen := make(map[string]bool)
	add := func(providerName, model string) {
		providerName = strings.TrimSpace(providerName)
		model = strings.TrimSpace(model)
		if providerName == "" && model == "" {
			return
		}
		key := routeKey(providerName, model)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, PreviewCandidate{Provider: providerName, Model: model})
	}
	add(route.Selection.Provider, route.Selection.Model)
	if profile != nil {
		add(profile.profile.Provider, profile.profile.Model)
		for _, entry := range profile.policy.FallbackList {
			add(entry.Provider, entry.Model)
		}
	} else if e != nil && e.registry != nil {
		for _, entry := range e.registry.FallbackList {
			add(entry.Provider, entry.Model)
		}
	}
	return out
}

func requiredMediaTypes(material review.ReviewContext) []string {
	out := make([]string, 0, len(material.Attachments))
	seen := make(map[string]bool, len(material.Attachments))
	for _, attachment := range material.Attachments {
		media := strings.ToLower(strings.TrimSpace(attachment.MediaType))
		if media != "" && !seen[media] {
			seen[media] = true
			out = append(out, media)
		}
	}
	return out
}

func estimateInputBytes(instructions string, material review.ReviewContext) int64 {
	total := int64(len(instructions))
	for _, block := range material.Text {
		total += int64(len(block.Label) + len(block.Text) + 16)
	}
	if material.Git != nil {
		total += int64(len(material.Git.BaseSHA) + len(material.Git.HeadSHA) + len(material.Git.MergeBase) + 128)
	}
	for _, limitation := range material.Limitations {
		total += int64(len(limitation) + 3)
	}
	for _, attachment := range material.Attachments {
		total += attachment.SizeBytes
		total += int64(len(attachment.Name) + len(attachment.MediaType) + len(attachment.SHA256) + 64)
	}
	return total
}

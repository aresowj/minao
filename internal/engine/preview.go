package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/aresowj/freshayes/internal/review"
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
	AutoFix           bool                `json:"auto_fix"`
	DryRun            bool                `json:"dry_run"`
	PromptFile        string              `json:"prompt_file,omitempty"`
	PromptBytes       int                 `json:"prompt_bytes"`
	PromptSHA256      string              `json:"prompt_sha256"`
	InstructionsBytes int                 `json:"instructions_bytes"`
	Excluded          []string            `json:"excluded,omitempty"`
	Input             InputPreview        `json:"input"`
	Capabilities      review.Capabilities `json:"capabilities"`
	Limitations       []string            `json:"limitations,omitempty"`
}

// InputPreview describes collected material without its content or image bytes.
type InputPreview struct {
	Text           []TextPreview       `json:"text,omitempty"`
	Attachments    []AttachmentPreview `json:"attachments,omitempty"`
	Git            *review.GitScope    `json:"git,omitempty"`
	Limitations    []string            `json:"limitations,omitempty"`
	WorkspaceGiven bool                `json:"workspace_given"`
}

// TextPreview describes one labeled material block.
type TextPreview struct {
	Label string `json:"label"`
	Bytes int    `json:"bytes"`
}

// AttachmentPreview describes one attachment without its path or bytes.
type AttachmentPreview struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
}

func buildPreview(route RoutePlan, composed, instructions string, material review.ReviewContext, opts RunOptions) Preview {
	digest := sha256.Sum256([]byte(composed))
	preview := Preview{
		Provider:          route.Selection.Provider,
		Harness:           route.Selection.Harness,
		Model:             route.Selection.Model,
		Effort:            route.Selection.Effort,
		Source:            route.Selection.Source,
		Backend:           route.BackendID,
		TimeoutSeconds:    route.TimeoutSeconds,
		AutoFix:           opts.AutoFix,
		DryRun:            true,
		PromptFile:        route.Resolved.Harness.PromptFile,
		PromptBytes:       len(composed),
		PromptSHA256:      hex.EncodeToString(digest[:]),
		InstructionsBytes: len(instructions),
		Excluded:          normalizeExcludes(opts.Excludes),
		Capabilities:      route.Capabilities,
		Limitations:       append([]string(nil), material.Limitations...),
		Input: InputPreview{
			Git:            cloneGitScope(material.Git),
			Limitations:    append([]string(nil), material.Limitations...),
			WorkspaceGiven: strings.TrimSpace(material.Workspace) != "",
		},
	}
	for _, block := range material.Text {
		preview.Input.Text = append(preview.Input.Text, TextPreview{
			Label: safeLabel(block.Label),
			Bytes: len(block.Text),
		})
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

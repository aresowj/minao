package local

import (
	"context"

	"github.com/aresowj/minao/internal/input/material"
	"github.com/aresowj/minao/internal/review"
)

// workspaceSource attaches an isolated snapshot path to collected material.
type workspaceSource struct {
	base      review.InputSource
	workspace string
}

func (s workspaceSource) Collect(ctx context.Context, request review.ReviewRequest) (review.ReviewContext, error) {
	collected, err := s.base.Collect(ctx, request)
	if err != nil {
		return review.ReviewContext{}, err
	}
	collected.Workspace = s.workspace
	return collected, nil
}

// attachmentSource appends validated image attachments to another source.
type attachmentSource struct {
	base      review.InputSource
	collector *material.Collector
}

func wrapAttachments(base review.InputSource, attachments []string, limits material.Limits, exclusions ...string) review.InputSource {
	if len(attachments) == 0 {
		return base
	}
	if limits == (material.Limits{}) {
		limits = material.DefaultLimits()
	}
	return attachmentSource{
		base: base,
		collector: material.New(material.Options{
			Attachments: append([]string(nil), attachments...),
			Limits:      limits,
			Exclusions:  append([]string(nil), exclusions...),
		}),
	}
}

func (s attachmentSource) Collect(ctx context.Context, request review.ReviewRequest) (review.ReviewContext, error) {
	collected, err := s.base.Collect(ctx, request)
	if err != nil {
		return review.ReviewContext{}, err
	}
	extra, err := s.collector.CollectAllowEmpty(ctx, request)
	if err != nil {
		return review.ReviewContext{}, err
	}
	collected.Attachments = append(collected.Attachments, extra.Attachments...)
	collected.Units = append(collected.Units, extra.Units...)
	collected.Limitations = append(collected.Limitations, extra.Limitations...)
	if extra.Coverage != nil {
		if collected.Coverage == nil {
			copy := *extra.Coverage
			collected.Coverage = &copy
		} else {
			collected.Coverage.Selected += extra.Coverage.Selected
			collected.Coverage.Reviewed += extra.Coverage.Reviewed
			collected.Coverage.Excluded += extra.Coverage.Excluded
			collected.Coverage.Failed += extra.Coverage.Failed
			collected.Coverage.Truncated += extra.Coverage.Truncated
		}
	}
	if err := collected.Validate(); err != nil {
		return review.ReviewContext{}, review.WrapError(review.ClassInvalidRequest, "local.attach", err)
	}
	return collected, nil
}

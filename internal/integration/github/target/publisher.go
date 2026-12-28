package target

import (
	"context"
	"fmt"
	"strings"

	"github.com/aresowj/minao/internal/integration/github/publish"
	"github.com/aresowj/minao/internal/review"
)

// publisher adapts the GitHub publisher to the review.Publisher port and
// records the last publication outcome for diagnostics.
type publisher struct {
	pub         *publish.Publisher
	expectedSHA string
	outcome     publish.PublishOutcome
	published   bool
}

var _ review.Publisher = (*publisher)(nil)

func newPublisher(opts publish.PublisherOptions) (*publisher, error) {
	pub, err := publish.NewPublisher(opts)
	if err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "github.publish", err)
	}
	return &publisher{pub: pub, expectedSHA: opts.ExpectedHeadSHA}, nil
}

func (p *publisher) Publish(ctx context.Context, request review.ReviewRequest, result review.ReviewResult) error {
	p.pub.SetMetadata(metadataForResult(result))
	outcome, err := p.pub.PublishWithOutcome(ctx, request, result)
	p.outcome = outcome
	p.published = outcome.ReviewSubmitted || outcome.StatusUpdated
	return err
}

// UpdateAutoFixStatus refreshes the completed status comment with the final
// guarded auto-fix outcome after delivery finishes.
func (p *publisher) UpdateAutoFixStatus(ctx context.Context, result review.ReviewResult) error {
	if p == nil || p.pub == nil {
		return review.WrapError(review.ClassPublish, "github.publish", fmt.Errorf("publisher is not initialized"))
	}
	if result.AutoFix == nil {
		return nil
	}
	return p.pub.Finalize(ctx, publish.StatusReport{
		Kind:            publish.StatusCompleted,
		Verdict:         string(p.outcome.RequestedEvent),
		SubmittedEvent:  string(p.outcome.SubmittedEvent),
		Dismissed:       p.outcome.Dismissed,
		DismissalFailed: p.outcome.DismissalFailed,
		Notes:           publish.AutoFixNotes(result.AutoFix),
	}, p.expectedSHA)
}

// FinalizeAutoFixFailure terminalizes the durable status comment as failed
// after a review was already published but guarded auto-fix delivery failed.
func (p *publisher) FinalizeAutoFixFailure(ctx context.Context, result review.ReviewResult, exitCode int, reason string) error {
	if p == nil || p.pub == nil {
		return review.WrapError(review.ClassPublish, "github.publish", fmt.Errorf("publisher is not initialized"))
	}
	return p.pub.Finalize(ctx, publish.StatusReport{
		Kind:     publish.StatusFailed,
		Verdict:  string(result.Verdict),
		ExitCode: exitCode,
		Reason:   strings.TrimSpace(reason),
		Notes:    publish.AutoFixNotes(result.AutoFix),
	}, "")
}

func metadataForResult(result review.ReviewResult) publish.RunMetadata {
	var meta publish.RunMetadata
	for i := len(result.Attempts) - 1; i >= 0; i-- {
		attempt := result.Attempts[i]
		if attempt.Backend == "" && attempt.Model.ID == "" && attempt.Model.Provider == "" && attempt.Model.Effort == "" {
			continue
		}
		meta = publish.RunMetadata{
			Provider: attempt.Model.Provider,
			Harness:  attempt.Backend,
			Model:    attempt.Model.ID,
			Effort:   attempt.Model.Effort,
		}
		break
	}
	return meta
}

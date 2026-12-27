package target

import (
	"context"

	"github.com/aresowj/minao/internal/integration/github/publish"
	"github.com/aresowj/minao/internal/review"
)

// publisher adapts the GitHub publisher to the review.Publisher port and
// records the last publication outcome for diagnostics.
type publisher struct {
	pub       *publish.Publisher
	outcome   publish.PublishOutcome
	published bool
}

var _ review.Publisher = (*publisher)(nil)

func newPublisher(opts publish.PublisherOptions) (*publisher, error) {
	pub, err := publish.NewPublisher(opts)
	if err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "github.publish", err)
	}
	return &publisher{pub: pub}, nil
}

func (p *publisher) Publish(ctx context.Context, request review.ReviewRequest, result review.ReviewResult) error {
	p.pub.SetMetadata(metadataForResult(result))
	outcome, err := p.pub.PublishWithOutcome(ctx, request, result)
	p.outcome = outcome
	p.published = outcome.ReviewSubmitted || outcome.StatusUpdated
	return err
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

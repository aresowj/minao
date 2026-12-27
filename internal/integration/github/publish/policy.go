package publish

import (
	"strings"

	"github.com/aresowj/minao/internal/review"
)

// ApprovalPolicy controls whether an approved review may submit a GitHub
// APPROVE event. The zero value is advisory: pass verdicts are published as
// non-blocking COMMENT reviews and never retire earlier blockers.
type ApprovalPolicy string

const (
	// ApprovalPolicyAdvisory publishes pass verdicts as COMMENT. It is the
	// default and never approves or retires existing reviews.
	ApprovalPolicyAdvisory ApprovalPolicy = "advisory"
	// ApprovalPolicyApprove permits a fully normalized Approved pass result to
	// submit APPROVE and, after a successful pinned submission, retire only
	// explicitly Minao-owned blocker reviews that the approved result resolves.
	ApprovalPolicyApprove ApprovalPolicy = "approve"
)

// NormalizeApprovalPolicy canonicalizes an approval policy value.
func NormalizeApprovalPolicy(value string) (ApprovalPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", string(ApprovalPolicyAdvisory):
		return ApprovalPolicyAdvisory, nil
	case string(ApprovalPolicyApprove):
		return ApprovalPolicyApprove, nil
	default:
		return "", invalidError("NormalizeApprovalPolicy", "approval policy must be advisory or approve")
	}
}

func normalizeApprovalPolicy(policy ApprovalPolicy) (ApprovalPolicy, error) {
	return NormalizeApprovalPolicy(string(policy))
}

// EventForVerdictWithPolicy maps a normalized review verdict to the GitHub
// review event allowed by the trusted approval policy. Only an explicit
// ApprovalPolicyApprove permits APPROVE; changes_requested remains blocking.
func EventForVerdictWithPolicy(verdict review.Verdict, policy ApprovalPolicy) ReviewEvent {
	normalized, err := normalizeApprovalPolicy(policy)
	if err != nil {
		normalized = ApprovalPolicyAdvisory
	}
	switch verdict {
	case review.VerdictPass:
		if normalized == ApprovalPolicyApprove {
			return EventApprove
		}
		return EventComment
	case review.VerdictChangesRequested:
		return EventRequestChanges
	default:
		return EventComment
	}
}

// ReviewOwnershipMarker identifies reviews created by Minao. The shared
// github-actions[bot] identity may also create reviews from other workflows;
// only reviews carrying this marker as their first line are Minao-owned and
// eligible for retirement after an explicitly verified resolution.
const ReviewOwnershipMarker = "<!-- minao-review-owned:v1 -->"

// IsMinaoOwnedReviewBody reports whether body carries the Minao ownership
// marker as its first non-empty line.
func IsMinaoOwnedReviewBody(body string) bool {
	body = strings.TrimPrefix(body, "\ufeff")
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if trimmed == "" {
			continue
		}
		return trimmed == ReviewOwnershipMarker
	}
	return false
}

// withOwnershipMarker guarantees the marker appears exactly once as the first
// line, stripping any marker text from untrusted review content first.
func withOwnershipMarker(body string) string {
	cleaned := strings.ReplaceAll(body, ReviewOwnershipMarker, "")
	cleaned = strings.TrimLeft(cleaned, "\r\n")
	if cleaned == "" {
		return ReviewOwnershipMarker
	}
	return ReviewOwnershipMarker + "\n" + cleaned
}

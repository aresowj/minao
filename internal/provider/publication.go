package provider

import (
	"fmt"
	"strings"
)

const (
	// Publication approval policy modes accepted in trusted configuration.
	PublicationApprovalAdvisory = "advisory"
	PublicationApprovalApprove  = "approve"
)

// PublicationPolicy is the trusted operator policy for result publication. The
// zero value is advisory: pass verdicts publish as non-blocking comments and
// never retire earlier blockers. Explicit "approve" policy is required before
// Minao may submit APPROVE.
type PublicationPolicy struct {
	Approval string `json:"approval,omitempty"`
}

// NormalizePublicationPolicy trims and validates a trusted publication policy.
func NormalizePublicationPolicy(p PublicationPolicy) (PublicationPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(p.Approval)) {
	case "", PublicationApprovalAdvisory:
		return PublicationPolicy{Approval: PublicationApprovalAdvisory}, nil
	case PublicationApprovalApprove:
		return PublicationPolicy{Approval: PublicationApprovalApprove}, nil
	default:
		return PublicationPolicy{}, fmt.Errorf("publication.approval must be advisory or approve")
	}
}

func publicationSpecified(p PublicationPolicy) bool {
	return strings.TrimSpace(p.Approval) != ""
}

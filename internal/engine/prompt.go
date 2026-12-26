package engine

import (
	"strings"

	"github.com/aresowj/freshayes/internal/prompt"
	"github.com/aresowj/freshayes/internal/review"
)

func (e *Engine) composePrompt(request review.ReviewRequest, material review.ReviewContext) (string, error) {
	input := prompt.Input{
		Request:             request,
		Context:             material,
		ProjectInstructions: e.opts.Prompt.ProjectInstructions,
		Focus:               e.opts.Prompt.Focus,
		InstructionsFile:    e.opts.Prompt.InstructionsFile,
		BackendGuidance:     e.opts.Prompt.BackendGuidance,
	}
	composed, err := e.compose(input)
	if err != nil {
		if review.ErrorClassOf(err) == review.ClassInternal {
			return "", review.WrapError(review.ClassInvalidRequest, "engine.prompt", err)
		}
		return "", err
	}
	return composed, nil
}

// TrustedInstructions extracts the trusted portion of a prompt composed by
// prompt.Compose, excluding the delimited untrusted material block while
// retaining the fixed output contract.
func TrustedInstructions(composed string) string {
	const untrustedHeading = "\n## Untrusted Review Material\n"
	const contractHeading = "\n## Output Contract\n"
	const markerPrefix = "FRESHAYES_UNTRUSTED_MATERIAL"
	untrusted := strings.Index(composed, untrustedHeading)
	if untrusted < 0 {
		return composed
	}
	trusted := composed[:untrusted]
	rest := composed[untrusted:]
	// prompt.Compose delimits the untrusted block with a marker chosen so it
	// cannot occur inside untrusted material. Locate the matching closing
	// delimiter before looking for the output contract; otherwise untrusted
	// text containing a "## Output Contract" heading could be promoted into
	// the trusted instructions.
	openRel := strings.Index(rest, "\n<<<")
	if openRel < 0 {
		return trusted
	}
	markerStart := openRel + len("\n<<<")
	markerEndRel := strings.Index(rest[markerStart:], ">>>\n")
	if markerEndRel < 0 {
		return trusted
	}
	marker := rest[markerStart : markerStart+markerEndRel]
	if !strings.HasPrefix(marker, markerPrefix) {
		return trusted
	}
	closing := "\n<<<END_" + marker + ">>>\n"
	afterOpen := markerStart + markerEndRel + len(">>>\n")
	closeRel := strings.Index(rest[afterOpen:], closing)
	if closeRel < 0 {
		return trusted
	}
	tail := rest[afterOpen+closeRel+len(closing):]
	if contract := strings.Index(tail, contractHeading); contract >= 0 {
		trusted += tail[contract:]
	}
	return trusted
}

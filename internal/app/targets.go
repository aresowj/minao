package app

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"

	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/workspace"
)

// LocalIntegrationID is the integration ID reserved for local material and
// local Git targets. It is never supplied by target content.
const LocalIntegrationID = "local"

// TargetKind identifies which member of a TargetSpec union is set.
type TargetKind string

const (
	TargetKindMaterial TargetKind = "material"
	TargetKindGit      TargetKind = "git"
	TargetKindChange   TargetKind = "change"
)

// Valid reports whether k is a known target kind.
func (k TargetKind) Valid() bool {
	switch k {
	case TargetKindMaterial, TargetKindGit, TargetKindChange:
		return true
	default:
		return false
	}
}

// MaterialTarget selects explicit local material and optional image
// attachments. It requires neither a repository nor Git state.
type MaterialTarget struct {
	Inputs      []string  `json:"inputs,omitempty"`
	Attachments []string  `json:"attachments,omitempty"`
	Stdin       io.Reader `json:"-"`
	StdinLabel  string    `json:"stdin_label,omitempty"`
}

// Validate checks the material selection before collection.
func (m MaterialTarget) Validate() error {
	return validateMaterialSelection(m.Inputs, m.Attachments, "material")
}

// GitMode selects which local Git state a GitTarget describes.
type GitMode string

const (
	GitModeChanges GitMode = "changes"
	GitModeStaged  GitMode = "staged"
	GitModeBase    GitMode = "base"
)

// Valid reports whether m is a known Git target mode.
func (m GitMode) Valid() bool {
	switch m {
	case GitModeChanges, GitModeStaged, GitModeBase:
		return true
	default:
		return false
	}
}

// GitTarget selects local working tree, staged, or pinned-base changes. The
// repository location is a trusted preparer dependency, not target data.
type GitTarget struct {
	Mode        GitMode  `json:"mode"`
	Base        string   `json:"base,omitempty"`
	Attachments []string `json:"attachments,omitempty"`
}

// Validate checks the Git target mode, base requirement, and attachments.
func (g GitTarget) Validate() error {
	const op = "GitTarget.Validate"
	if !g.Mode.Valid() {
		return review.WrapError(review.ClassInvalidRequest, op,
			errors.New("mode must be changes, staged, or base"))
	}
	base := strings.TrimSpace(g.Base)
	if g.Mode == GitModeBase {
		if base == "" {
			return review.WrapError(review.ClassInvalidRequest, op, errors.New("base is required for base mode"))
		}
		if strings.HasPrefix(base, "-") || strings.ContainsAny(base, "\x00\r\n") {
			return review.WrapError(review.ClassInvalidRequest, op, errors.New("base must be a revision name, not an option or control text"))
		}
	} else if base != "" {
		return review.WrapError(review.ClassInvalidRequest, op,
			errors.New("base is only valid for base mode"))
	}
	for i, attachment := range g.Attachments {
		if strings.TrimSpace(attachment) == "" || strings.ContainsRune(attachment, '\x00') {
			return review.WrapError(review.ClassInvalidRequest, op,
				errors.New("attachments["+strconv.Itoa(i)+"] must be a non-empty path without NUL"))
		}
	}
	return nil
}

// ChangeTarget identifies an opaque change on an integration. Project and
// change IDs are data owned by the selected adapter; they are never parsed
// here as GitHub owner/name, PR numbers, or credentials.
type ChangeTarget struct {
	IntegrationID string `json:"integration_id"`
	Host          string `json:"host"`
	Project       string `json:"project"`
	ChangeID      string `json:"change_id"`
}

// Validate checks the opaque change locator without imposing forge-specific
// path or identifier syntax.
func (c ChangeTarget) Validate() error {
	const op = "ChangeTarget.Validate"
	if !validIntegrationID(c.IntegrationID) {
		return review.WrapError(review.ClassInvalidRequest, op,
			errors.New("integration_id is required and must not contain whitespace or control characters"))
	}
	if c.IntegrationID == LocalIntegrationID {
		return review.WrapError(review.ClassInvalidRequest, op,
			errors.New("integration_id \"local\" is reserved for local targets"))
	}
	if !validHost(c.Host) {
		return review.WrapError(review.ClassInvalidRequest, op,
			errors.New("host must be a non-empty host name with optional port"))
	}
	if !validOpaqueLocator(c.Project) {
		return review.WrapError(review.ClassInvalidRequest, op,
			errors.New("project is required and must be an opaque path or ID"))
	}
	if !validOpaqueLocator(c.ChangeID) {
		return review.WrapError(review.ClassInvalidRequest, op,
			errors.New("change_id is required and must be an opaque ID"))
	}
	return nil
}

// TargetSpec is the validated tagged union of MaterialTarget, GitTarget, and
// ChangeTarget. Exactly one member matching Kind must be set.
type TargetSpec struct {
	Kind     TargetKind      `json:"kind"`
	Material *MaterialTarget `json:"material,omitempty"`
	Git      *GitTarget      `json:"git,omitempty"`
	Change   *ChangeTarget   `json:"change,omitempty"`
}

// Validate checks that the tag is known, exactly one member is set, the tag
// matches that member, and the member itself is valid.
func (s TargetSpec) Validate() error {
	const op = "TargetSpec.Validate"
	if !s.Kind.Valid() {
		return review.WrapError(review.ClassInvalidRequest, op,
			errors.New("kind must be material, git, or change"))
	}
	set := 0
	if s.Material != nil {
		set++
	}
	if s.Git != nil {
		set++
	}
	if s.Change != nil {
		set++
	}
	if set != 1 {
		return review.WrapError(review.ClassInvalidRequest, op,
			errors.New("exactly one target member must be set"))
	}
	switch s.Kind {
	case TargetKindMaterial:
		if s.Material == nil {
			return review.WrapError(review.ClassInvalidRequest, op, errors.New("material target is required for material kind"))
		}
		return s.Material.Validate()
	case TargetKindGit:
		if s.Git == nil {
			return review.WrapError(review.ClassInvalidRequest, op, errors.New("git target is required for git kind"))
		}
		return s.Git.Validate()
	case TargetKindChange:
		if s.Change == nil {
			return review.WrapError(review.ClassInvalidRequest, op, errors.New("change target is required for change kind"))
		}
		return s.Change.Validate()
	default:
		return review.WrapError(review.ClassInvalidRequest, op,
			errors.New("kind must be material, git, or change"))
	}
}

// IntegrationID returns the integration that owns target. Material and Git
// targets always belong to LocalIntegrationID. For an invalid spec it returns
// an empty string.
func (s TargetSpec) IntegrationID() string {
	switch s.Kind {
	case TargetKindMaterial, TargetKindGit:
		return LocalIntegrationID
	case TargetKindChange:
		if s.Change != nil {
			return strings.TrimSpace(s.Change.IntegrationID)
		}
	}
	return ""
}

// PrepareOptions carries trusted caller intent for one preparation. None of
// these fields are derived from target or event content.
type PrepareOptions struct {
	// RequestID is a caller-generated stable identifier for the review request.
	RequestID string `json:"request_id"`
	// Instructions is trusted operator review intent. Empty selects the
	// target's built-in default instructions.
	Instructions string `json:"instructions,omitempty"`
	// RepositoryContext explicitly opts in to sharing bounded related
	// repository context (nearby tests and configs/schemas) beyond
	// the review diff. It defaults to false for privacy.
	RepositoryContext bool `json:"repository_context,omitempty"`
	// Publish is explicit publication intent; it never grants authority by
	// itself and is rejected by targets without a publisher.
	Publish bool `json:"publish,omitempty"`
	// Fix is explicit auto-fix intent; it never grants authority by itself and
	// is rejected by targets without a guarded fix workspace.
	Fix bool `json:"fix,omitempty"`
	// Reviewers optionally requests human reviewers on a publisher-backed
	// change target.
	Reviewers []string `json:"reviewers,omitempty"`
	// ApprovalPolicy is trusted caller policy for an optional publisher. Empty
	// selects the publisher's advisory default; "approve" explicitly permits an
	// approved review to submit APPROVE.
	ApprovalPolicy string `json:"approval_policy,omitempty"`
}

// Validate checks the trusted preparation metadata.
func (o PrepareOptions) Validate() error {
	const op = "PrepareOptions.Validate"
	id := strings.TrimSpace(o.RequestID)
	if id == "" {
		return review.WrapError(review.ClassInvalidRequest, op, errors.New("request_id is required"))
	}
	if strings.ContainsAny(id, "\x00\r\n") {
		return review.WrapError(review.ClassInvalidRequest, op, errors.New("request_id contains control characters"))
	}
	if strings.ContainsRune(o.Instructions, '\x00') {
		return review.WrapError(review.ClassInvalidRequest, op, errors.New("instructions contains a NUL byte"))
	}
	for i, reviewer := range o.Reviewers {
		if strings.TrimSpace(reviewer) == "" || strings.ContainsAny(reviewer, "\x00\r\n") {
			return review.WrapError(review.ClassInvalidRequest, op,
				errors.New("reviewers["+strconv.Itoa(i)+"] must be non-empty without control characters"))
		}
	}
	if strings.ContainsAny(o.ApprovalPolicy, "\x00\r\n") {
		return review.WrapError(review.ClassInvalidRequest, op, errors.New("approval_policy contains control characters"))
	}
	return nil
}

// BuildReviewRequest constructs and validates a ReviewRequest from trusted
// preparation options. Empty Instructions selects defaultInstructions.
func BuildReviewRequest(opts PrepareOptions, repository, title, subject string, metadata map[string]string, defaultInstructions string) (review.ReviewRequest, error) {
	const op = "BuildReviewRequest"
	if err := opts.Validate(); err != nil {
		return review.ReviewRequest{}, err
	}
	instructions := strings.TrimSpace(opts.Instructions)
	if instructions == "" {
		instructions = strings.TrimSpace(defaultInstructions)
	}
	var copiedMetadata map[string]string
	if metadata != nil {
		copiedMetadata = make(map[string]string, len(metadata))
		for key, value := range metadata {
			copiedMetadata[key] = value
		}
	}
	request := review.ReviewRequest{
		ID:           strings.TrimSpace(opts.RequestID),
		Repository:   repository,
		Subject:      subject,
		Title:        title,
		Instructions: instructions,
		Metadata:     copiedMetadata,
	}
	if err := request.Validate(); err != nil {
		return review.ReviewRequest{}, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	return request, nil
}

// TargetPreparer resolves one validated target into review input and optional
// publication or guarded-fix resources. Prepare performs no review execution
// and must release owned resources when it returns an error.
type TargetPreparer interface {
	Prepare(ctx context.Context, target TargetSpec, opts PrepareOptions) (*PreparedTarget, error)
}

// PreparedTarget is the owned result of target preparation. Close is
// idempotent and releases optional owned workspace resources.
type PreparedTarget struct {
	Request   review.ReviewRequest
	Source    review.InputSource
	Publisher review.Publisher
	// Skip is set when preparation determined there is nothing reviewable.
	Skip *review.ReviewResult
	// Snapshot is an optional workspace owned by this result. It remains nil
	// for material and other non-workspace targets.
	Snapshot *workspace.Snapshot
	// FixGrant is an optional validated guarded-fix authorization. The zero
	// value means no fix authorization is present.
	FixGrant policy.FixGrant

	closeOnce sync.Once
	closeErr  error
}

// FixEnabled reports whether this target owns an active guarded-fix workspace.
func (p *PreparedTarget) FixEnabled() bool {
	if p == nil || p.Snapshot == nil || !p.FixGrant.AllowFix {
		return false
	}
	return p.Snapshot.FixEnabled()
}

// Close releases owned resources. It is safe to call repeatedly and on a nil
// receiver; the first cleanup error is returned consistently.
func (p *PreparedTarget) Close() error {
	if p == nil {
		return nil
	}
	p.closeOnce.Do(func() {
		if p.Snapshot == nil {
			return
		}
		p.closeErr = p.Snapshot.Close()
	})
	return p.closeErr
}

func validateMaterialSelection(inputs, attachments []string, label string) error {
	const op = "MaterialTarget.Validate"
	if len(inputs) == 0 && len(attachments) == 0 {
		return review.WrapError(review.ClassInvalidRequest, op,
			errors.New(label+" target requires at least one input or attachment"))
	}
	for i, input := range inputs {
		if input == "" || strings.ContainsRune(input, '\x00') {
			return review.WrapError(review.ClassInvalidRequest, op,
				errors.New("inputs["+strconv.Itoa(i)+"] must be non-empty without NUL"))
		}
	}
	for i, attachment := range attachments {
		if strings.TrimSpace(attachment) == "" || strings.ContainsRune(attachment, '\x00') {
			return review.WrapError(review.ClassInvalidRequest, op,
				errors.New("attachments["+strconv.Itoa(i)+"] must be a non-empty path without NUL"))
		}
	}
	return nil
}

func validIntegrationID(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || trimmed != value {
		return false
	}
	for _, r := range trimmed {
		if r <= 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return false
		}
	}
	return true
}

func validHost(value string) bool {
	if value == "" || value != strings.TrimSpace(value) {
		return false
	}
	for _, r := range value {
		if r <= 0x20 || r == 0x7f {
			return false
		}
	}
	if strings.ContainsAny(value, "/\\@?#") {
		return false
	}
	var host, port string
	if strings.HasPrefix(value, "[") {
		end := strings.IndexByte(value, ']')
		if end <= 1 {
			return false
		}
		addr := value[1:end]
		if net.ParseIP(addr) == nil || !strings.Contains(addr, ":") {
			return false
		}
		rest := value[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return false
			}
			port = rest[1:]
			if port == "" {
				return false
			}
		}
		host = "[" + addr + "]"
	} else {
		if strings.ContainsAny(value, "[]") {
			return false
		}
		host = value
		if idx := strings.IndexByte(value, ':'); idx >= 0 {
			host = value[:idx]
			port = value[idx+1:]
			if strings.Contains(port, ":") || port == "" {
				return false
			}
		}
		if !validHostname(host) {
			return false
		}
	}
	if port != "" && !validPort(port) {
		return false
	}
	return host != ""
}

func validHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		if !isASCIIAlnum(label[0]) || !isASCIIAlnum(label[len(label)-1]) {
			return false
		}
		for i := 0; i < len(label); i++ {
			if !isASCIIAlnum(label[i]) && label[i] != '-' {
				return false
			}
		}
	}
	return true
}

func validPort(port string) bool {
	if port == "" {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	n, err := strconv.ParseUint(port, 10, 16)
	return err == nil && n >= 1
}

func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func validOpaqueLocator(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || trimmed != value {
		return false
	}
	if strings.HasPrefix(trimmed, "-") || strings.ContainsAny(trimmed, "\x00\r\n") {
		return false
	}
	return true
}

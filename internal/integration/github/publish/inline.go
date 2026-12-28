package publish

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/review"
)

// MaxInlineComments bounds how many structured findings are attached as
// inline review comments. Findings beyond the limit remain in the summary body.
const MaxInlineComments = 50

// MaxInlineCommentBytes leaves room under GitHub's per-comment size limit for
// truncation. Inline comment bodies are bounded after redaction.
const MaxInlineCommentBytes = 60000

// TruncatedInlineCommentNotice is appended after a truncated inline comment.
const TruncatedInlineCommentNotice = "\n\n_(Inline comment truncated to fit GitHub comment size limit.)_"

// InlineComment is one GitHub pull-request review comment anchored to the
// reviewed commit's changed right-hand lines.
type InlineComment struct {
	Path      string `json:"path"`
	Body      string `json:"body"`
	Line      int    `json:"line"`
	Side      string `json:"side,omitempty"`
	StartLine int    `json:"start_line,omitempty"`
	StartSide string `json:"start_side,omitempty"`
}

var hunkHeaderRE = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

// changedLinesFromPatch returns the new-file line numbers that are actual
// added/changed lines in a unified diff patch. Context and removed lines are
// not returned.
func changedLinesFromPatch(patch string) map[int]bool {
	lines := make(map[int]bool)
	newLine := 0
	inHunk := false
	for _, raw := range strings.Split(patch, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if strings.HasPrefix(line, "@@ ") {
			match := hunkHeaderRE.FindStringSubmatch(line)
			if match == nil {
				inHunk = false
				continue
			}
			start, err := strconv.Atoi(match[1])
			if err != nil || start <= 0 {
				inHunk = false
				continue
			}
			newLine = start
			inHunk = true
			continue
		}
		if !inHunk {
			continue
		}
		if strings.HasPrefix(line, `\`) {
			continue
		}
		switch {
		case strings.HasPrefix(line, "+"):
			lines[newLine] = true
			newLine++
		case strings.HasPrefix(line, "-"):
			// Removed lines do not advance the new-file line counter.
		case strings.HasPrefix(line, " ") || line == "":
			newLine++
		default:
			// Tolerate malformed trailing lines without inventing changed lines.
		}
	}
	return lines
}

func normalizeFindingPath(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\x00\r\n\\") || strings.HasPrefix(trimmed, "/") {
		return "", false
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false
	}
	return cleaned, true
}

func findingInlineBody(finding review.Finding) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**[%s]**", strings.ToUpper(string(finding.Severity)))
	if loc := sanitizeCanonicalSingleLine(finding.Location.String()); loc != "" {
		fmt.Fprintf(&b, " `%s`", loc)
	}
	fmt.Fprintf(&b, " — %s", sanitizeCanonicalField(finding.Description))
	if rec := sanitizeCanonicalField(finding.Recommendation); rec != "" {
		fmt.Fprintf(&b, "\n\nRecommendation: %s", rec)
	}
	return b.String()
}

// PlanInlineComments validates structured findings against the pull request's
// actual changed lines at the reviewed head commit. Findings that do not map to
// a changed right-hand line are omitted (the caller retains their summary in
// the review body). Head mismatches fail closed with ErrHeadMoved.
func PlanInlineComments(ctx context.Context, client *intake.Client, repository string, prNumber int, headSHA string, findings []review.Finding) ([]InlineComment, error) {
	if len(findings) == 0 {
		return nil, nil
	}
	if client == nil {
		return nil, invalidError("PlanInlineComments", "client is required")
	}
	if prNumber <= 0 {
		return nil, invalidError("PlanInlineComments", "PR number must be positive")
	}
	if !intake.ValidCommitSHA(headSHA) {
		return nil, invalidError("PlanInlineComments", "head SHA must be a 40- or 64-character lowercase commit id")
	}
	repository = strings.TrimSpace(repository)
	prefix, err := intake.RepositoryPath(repository)
	if err != nil {
		return nil, invalidError("PlanInlineComments", "repository: %v", err)
	}
	pr, err := intake.FetchPullRequest(ctx, client, repository, prNumber)
	if err != nil {
		return nil, publishError("verify PR head", err)
	}
	if pr.HeadSHA != headSHA {
		return nil, publishError("verify PR head", fmt.Errorf("%w: expected %s, PR now has %s", ErrHeadMoved, headSHA, pr.HeadSHA))
	}
	changed := make(map[string]map[int]bool)
	err = client.GetPages(ctx, fmt.Sprintf("%s/pulls/%d/files", prefix, prNumber), func(resp intake.Response) error {
		var files []struct {
			Filename string `json:"filename"`
			Status   string `json:"status"`
			Patch    string `json:"patch"`
		}
		if err := json.Unmarshal(resp.Body, &files); err != nil {
			return fmt.Errorf("decode PR files: %w", err)
		}
		for _, file := range files {
			if strings.EqualFold(file.Status, "removed") {
				continue
			}
			name, ok := normalizeFindingPath(file.Filename)
			if !ok {
				continue
			}
			lines := changedLinesFromPatch(file.Patch)
			if len(lines) == 0 {
				continue
			}
			if existing := changed[name]; existing != nil {
				for line := range lines {
					existing[line] = true
				}
				continue
			}
			changed[name] = lines
		}
		return nil
	})
	if err != nil {
		return nil, publishError("list PR files", err)
	}

	var comments []InlineComment
	for _, finding := range findings {
		if len(comments) >= MaxInlineComments {
			break
		}
		if err := finding.Validate(); err != nil {
			continue
		}
		if finding.Location.StartLine <= 0 {
			continue
		}
		filePath, ok := normalizeFindingPath(finding.Location.Path)
		if !ok {
			continue
		}
		lines := changed[filePath]
		if len(lines) == 0 {
			continue
		}
		start := finding.Location.StartLine
		end := finding.Location.EndLine
		if end < start {
			end = start
		}
		// Iterate over the bounded changed-line set rather than the
		// model-provided numeric range, which may be arbitrarily large.
		anchor := 0
		for line := range lines {
			if line < start || line > end {
				continue
			}
			if anchor == 0 || line < anchor {
				anchor = line
			}
		}
		if anchor <= 0 {
			continue
		}
		comments = append(comments, InlineComment{
			Path: filePath,
			Body: findingInlineBody(finding),
			Line: anchor,
			Side: "RIGHT",
		})
	}
	return comments, nil
}

func validateInlineComments(comments []InlineComment) error {
	for i, comment := range comments {
		filePath, ok := normalizeFindingPath(comment.Path)
		if !ok || filePath != comment.Path {
			return invalidError("SubmitReview", "comments[%d].path must be a clean relative repository path", i)
		}
		if strings.TrimSpace(comment.Body) == "" {
			return invalidError("SubmitReview", "comments[%d].body is required", i)
		}
		if comment.Line <= 0 {
			return invalidError("SubmitReview", "comments[%d].line must be positive", i)
		}
		if comment.StartLine < 0 || (comment.StartLine > 0 && comment.StartLine > comment.Line) {
			return invalidError("SubmitReview", "comments[%d].start_line is invalid", i)
		}
		side := strings.ToUpper(strings.TrimSpace(comment.Side))
		if side != "" && side != "RIGHT" && side != "LEFT" {
			return invalidError("SubmitReview", "comments[%d].side must be RIGHT or LEFT", i)
		}
		startSide := strings.ToUpper(strings.TrimSpace(comment.StartSide))
		if startSide != "" && startSide != "RIGHT" && startSide != "LEFT" {
			return invalidError("SubmitReview", "comments[%d].start_side must be RIGHT or LEFT", i)
		}
	}
	return nil
}

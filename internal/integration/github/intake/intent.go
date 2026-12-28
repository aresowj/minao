package intake

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/aresowj/minao/internal/input/repoctx"
)

var linkedReferenceRE = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\s*:?\s*(?:([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+))?#([1-9][0-9]*)\b`)
var linkedIssueURLRE = regexp.MustCompile(`(?i)https?://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/issues/([1-9][0-9]*)\b`)

type linkedRef struct {
	Repository string
	Number     int
}

// FetchPRIntent captures a bounded, pinned PR description and linked
// requirement snapshots for review context. Network failures for optional
// linked issues become coverage notes; only context cancellation returns an
// error. Linked issues outside the reviewed repository are never fetched.
func FetchPRIntent(ctx context.Context, client *Client, repository string, pr PullRequest) (repoctx.PRIntent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	intent := repoctx.PRIntent{}
	if err := ctx.Err(); err != nil {
		return intent, err
	}
	normalizeInput := func(value string) string {
		return strings.ReplaceAll(value, "\x00", "")
	}
	title := normalizeInput(strings.TrimSpace(pr.Title))
	body := normalizeInput(strings.ReplaceAll(pr.Body, "\r\n", "\n"))
	if trimmedTitle, truncated := truncateUTF8Bytes(title, repoctx.MaxPRTitleBytes); truncated {
		title = trimmedTitle
		intent.Limitations = append(intent.Limitations, fmt.Sprintf("PR title was truncated at the %d-byte context limit", repoctx.MaxPRTitleBytes))
	} else {
		title = trimmedTitle
	}
	if trimmedBody, truncated := truncateUTF8Bytes(body, repoctx.MaxPRBodyBytes); truncated {
		body = trimmedBody
		intent.BodyTruncated = true
	} else {
		body = trimmedBody
	}
	intent.Title = title
	intent.Body = body

	refs := extractLinkedRefs(pr.Body, repository)
	if len(refs) > repoctx.MaxLinkedRequirements {
		intent.Notes = append(intent.Notes, fmt.Sprintf("Only the first %d of %d linked requirement references were fetched.", repoctx.MaxLinkedRequirements, len(refs)))
		refs = refs[:repoctx.MaxLinkedRequirements]
	}
	if len(refs) == 0 {
		return intent, nil
	}
	if client == nil {
		intent.Notes = append(intent.Notes, "Linked requirement references were not fetched because the GitHub client is unavailable.")
		return intent, nil
	}
	prefix, err := RepositoryPath(repository)
	if err != nil {
		return intent, err
	}
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return repoctx.PRIntent{}, err
		}
		if ref.Repository != "" && !strings.EqualFold(ref.Repository, repository) {
			intent.Notes = append(intent.Notes, fmt.Sprintf("Linked reference %s#%d is outside the reviewed repository and was not fetched.", ref.Repository, ref.Number))
			continue
		}
		resp, err := client.Get(ctx, fmt.Sprintf("%s/issues/%d", prefix, ref.Number))
		if err != nil {
			if ctx.Err() != nil {
				return repoctx.PRIntent{}, ctx.Err()
			}
			intent.Notes = append(intent.Notes, fmt.Sprintf("Linked requirement #%d was not available from GitHub.", ref.Number))
			continue
		}
		var raw struct {
			Number  int    `json:"number"`
			Title   string `json:"title"`
			Body    string `json:"body"`
			HTMLURL string `json:"html_url"`
		}
		if err := json.Unmarshal(resp.Body, &raw); err != nil {
			intent.Notes = append(intent.Notes, fmt.Sprintf("Linked requirement #%d metadata could not be decoded.", ref.Number))
			continue
		}
		issueTitle := normalizeInput(strings.TrimSpace(raw.Title))
		if trimmed, truncated := truncateUTF8Bytes(issueTitle, repoctx.MaxLinkedTitleBytes); truncated {
			issueTitle = trimmed
			intent.Limitations = append(intent.Limitations, fmt.Sprintf("Linked requirement #%d title was truncated at the %d-byte context limit", ref.Number, repoctx.MaxLinkedTitleBytes))
		} else {
			issueTitle = trimmed
		}
		issueBody := normalizeInput(strings.ReplaceAll(raw.Body, "\r\n", "\n"))
		if trimmed, truncated := truncateUTF8Bytes(issueBody, repoctx.MaxLinkedBodyBytes); truncated {
			issueBody = trimmed
			intent.Limitations = append(intent.Limitations, fmt.Sprintf("Linked requirement #%d description was truncated at the %d-byte context limit", ref.Number, repoctx.MaxLinkedBodyBytes))
		} else {
			issueBody = trimmed
		}
		urlValue := normalizeInput(strings.TrimSpace(raw.HTMLURL))
		if trimmed, truncated := truncateUTF8Bytes(urlValue, repoctx.MaxLinkedURLBytes); truncated {
			urlValue = trimmed
		}
		intent.Linked = append(intent.Linked, repoctx.LinkedRequirement{
			Number:     ref.Number,
			Repository: repository,
			URL:        urlValue,
			Title:      issueTitle,
			Body:       issueBody,
		})
	}
	return intent, nil
}

func extractLinkedRefs(body, repository string) []linkedRef {
	if strings.TrimSpace(body) == "" {
		return nil
	}
	// Bound scanning work on hostile or very large PR descriptions.
	if len(body) > 256*1024 {
		body = body[:256*1024]
	}
	type match struct {
		ref linkedRef
		pos int
	}
	var matches []match
	for _, loc := range linkedReferenceRE.FindAllStringSubmatchIndex(body, -1) {
		ref := linkedRef{}
		if loc[2] >= 0 {
			ref.Repository = body[loc[2]:loc[3]]
		}
		ref.Number = atoiPositive(body[loc[4]:loc[5]])
		if ref.Number > 0 {
			matches = append(matches, match{ref: ref, pos: loc[0]})
		}
	}
	for _, loc := range linkedIssueURLRE.FindAllStringSubmatchIndex(body, -1) {
		ref := linkedRef{
			Repository: body[loc[2]:loc[3]],
			Number:     atoiPositive(body[loc[4]:loc[5]]),
		}
		if ref.Number > 0 {
			matches = append(matches, match{ref: ref, pos: loc[0]})
		}
	}
	if len(matches) == 0 {
		return nil
	}
	// Preserve body order deterministically while deduplicating.
	sort.SliceStable(matches, func(i, j int) bool { return matches[i].pos < matches[j].pos })
	seen := make(map[string]bool)
	var out []linkedRef
	for _, m := range matches {
		repo := m.ref.Repository
		if repo == "" {
			// Implicit references target the reviewed repository, so dedupe
			// them together with explicit references to the same repository.
			repo = repository
		}
		if repo != "" {
			repo = strings.ToLower(repo)
		}
		key := fmt.Sprintf("%s#%d", repo, m.ref.Number)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, m.ref)
	}
	return out
}

func atoiPositive(value string) int {
	if len(value) == 0 || len(value) > 9 {
		return 0
	}
	n := 0
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
		if n > 1_000_000_000 {
			return 0
		}
	}
	return n
}

func truncateUTF8Bytes(value string, max int) (string, bool) {
	if max <= 0 {
		return "", len(value) > 0
	}
	if len(value) <= max {
		return value, false
	}
	cut := max
	for cut > 0 && cut < len(value) && value[cut]&0xC0 == 0x80 {
		cut--
	}
	return value[:cut], true
}

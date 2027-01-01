# Gate GitHub approval publication behind trusted policy

Index: Accepted | Advisory GitHub review publication with explicit approval and Minao-owned blocker retirement | internal/integration/github/publish, internal/cli, internal/provider, publication, verdict, approval, ownership, dismissal

## Context

GitHub review publication previously mapped a pass verdict directly to
`APPROVE` and dismissed every `CHANGES_REQUESTED` review from the shared
`github-actions[bot]` identity. That could approve without explicit operator
policy, retire reviews created by other workflows, and leave displayed verdicts
or limitations out of sync with the normalized result. Reviews also needed
commit pinning and final-body redaction across rejection fallbacks.

## Decision

Keep publication advisory by default and require an explicit trusted approval
policy (`publication.approval`, `--approval-policy`, operator
`workflow_dispatch`, or checksummed CI state). Only a complete normalized
`Approved()` result may submit `APPROVE`. Pin every review POST, including the
`COMMENT` rejection fallback, to the reviewed commit, redact the final body
before posting, and never replay ambiguous writes.

Render review bodies from the normalized verdict, summary, findings, previous
findings, and limitations through the shared canonical Markdown generator, with
publication-specific limitations and the effective event verdict. Truncation
preserves the ownership marker, limitations, and final verdict.

Mark Minao-authored reviews explicitly and retire only earlier bot-authored
`CHANGES_REQUESTED` reviews carrying that marker and trustworthy commit context
after a successful pinned `APPROVE`. Fail closed on a moved head, missing or
uncertain review order, or mismatched identity or commit. Request human
reviewers separately so failures do not discard the AI review result.

Keep structured inline review comment planning out of this change; findings
remain in the canonical review summary. Inline anchoring can be revisited as a
separate capability with its own patch parsing and failure handling.

## Alternatives

Mapping a pass verdict directly to `APPROVE` removed operator control and placed
approval authority in model output. Dismissing all bot blockers could clear
another workflow's valid review because the bot identity is shared. Reusing raw
model Markdown would allow inconsistent verdicts and unsanitized limitations.
Adding inline comment planning expanded the publication surface with GitHub
diff hunk parsing and payload fallback paths beyond the verdict lifecycle fix.

## Consequences

Operators keep an explicit, testable approval boundary, and blocker retirement
is narrowly scoped and fail-closed. More publication outcomes require the
review to be consistent with the effective event and limitations. Inline
comments defer until a focused change can add their parsing and retry safety.
See [the canonical review result contract](2026-12-28-review-structured-verdicts.md).

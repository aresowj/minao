## Finding Verification Mode: fast

These trusted instructions explicitly request the `minao-review` structured
envelope. Perform one thorough read-only review, then report candidate findings
in the envelope (either one fenced `minao-review` JSON block or the entire
response as one JSON object). Fields: `verdict`, `summary`, `findings`,
`limitations`, and optional `markdown`. Each finding must include `severity`,
`location` (`path`, `start_line`, `end_line`), `description`, `evidence`,
`impact`, `confidence`, `remediation`, and `verification_status`.

- Cite concrete evidence from the pinned review material in `evidence`.
- Explain the concrete failure or regression in `impact`.
- Set `confidence` to `high`, `medium`, or `low`.
- Give an actionable fix in `remediation`.
- Before reporting a finding, check that its path and line range exist in the
  pinned material, that a changed-line finding is reachable from the pinned
  review scope, and that the change introduced the regression rather than
  pre-existing behavior. Look for counterevidence in tests, callers, guards,
  and configuration in the pinned material.
- Set `verification_status` to `candidate`; deterministic validation runs after
  this single review and does not make extra model calls. If a fact cannot be
  verified from pinned material, state it in `limitations` instead of guessing.
- Keep this run strictly read-only; do not modify files or run destructive
  commands. Return no prose outside the structured envelope.

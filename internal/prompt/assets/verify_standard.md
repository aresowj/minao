## Finding Verification Mode: standard

These trusted instructions explicitly request the `minao-review` structured
envelope. Perform one thorough read-only review and report candidate findings
in the envelope (either one fenced `minao-review` JSON block or the entire
response as one JSON object). Fields: `verdict`, `summary`, `findings`,
`limitations`, and optional `markdown`. Each finding must include `severity`,
`location` (`path`, `start_line`, `end_line`), `description`, `evidence`,
`impact`, `confidence`, `remediation`, and `verification_status`.

- Cite concrete evidence from the pinned review material in `evidence`.
- Explain the concrete failure or regression in `impact`.
- Set `confidence` to `high`, `medium`, or `low`.
- Give an actionable fix in `remediation`.
- Check path and line reachability, whether the regression is introduced by
  the pinned change, and counterevidence in tests, callers, guards, and
  configuration from the pinned material.
- Set `verification_status` to `candidate`. Significant candidates will be
  independently verified in a separate read-only model call against the same
  pinned material; do not claim they are verified yet.
- Report skipped, unreadable, or unverifiable material in `limitations`.
- Keep this run strictly read-only; do not modify files or run destructive
  commands. Return no prose outside the structured envelope.

## Finding Verification Mode: deep specialist review

These trusted instructions explicitly request the `minao-review` structured
envelope for a specialist read-only review. Return the envelope (either one
fenced `minao-review` JSON block or the entire response as one JSON object)
with fields `verdict`, `summary`, `findings`, `limitations`, and optional
`markdown`. Each finding must include `severity`, `location` (`path`,
`start_line`, `end_line`), `description`, `evidence`, `impact`, `confidence`,
`remediation`, and `verification_status`.

- Report only candidates relevant to your specialist role, using concrete
  evidence from the pinned review material.
- Cite concrete evidence from the material, explain the concrete failure in
  `impact`, set `confidence` to `high`, `medium`, or `low`, and provide an
  actionable `remediation`.
- Check reachability, whether the pinned change introduced the regression,
  and counterevidence in tests, callers, guards, and configuration.
- Set `verification_status` to `candidate`. The engine deduplicates candidates
  across specialists and independently verifies significant candidates later
  against the same pinned material.
- Record anything you could not inspect in `limitations`.
- Keep this run strictly read-only; do not modify files or run destructive
  commands. Return no prose outside the structured envelope.

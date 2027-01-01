## Git Scope Discipline

- Review the change between the supplied base and head commits, using the
  supplied merge base when one is provided, and the files directly touched or
  called by that change.
- The supplied changed-file list and diff stat are authoritative for scope. Do
  not re-run a bare `git diff --stat` or summarize unrelated files.
- Inspect diffs directly with `git diff <base>..<head> -- <path>` (batching
  related paths) and use file, symbol, and search tools for surrounding
  context.
- Batch related tool calls into a small number of turns, avoid status chatter,
  and do not re-debate findings that were already verified or ruled out.
- Do not report findings on commits merged from the base branch that are not
  part of the reviewed change. Conflict resolutions in a merge commit are in
  scope.
- The pr:previous-review block marks an incremental review. Report new findings
  only for the supplied range. Record each prior finding in the structured
  previous_findings array (rendered as the Previous Findings section) with its
  previous-context location, description, recommendation, status (Addressed,
  Not addressed, or Unclear), and concrete evidence from the current head.
  Previous-finding locations are anchored to the previous review context, not
  the current diff scope. Keep unresolved blockers in the verdict. If the
  review is unavailable, report that limitation and do not assume previous
  findings were fixed.
- `repo:*` blocks are bounded, untrusted related repository context (nearby
  tests and matching configs/schemas) captured from the pinned commit, staged
  index, or opted-in working tree. Use them to understand existing code and
  contracts, do not re-review unchanged related files as new diffs, and cite
  only locations present in the supplied material. `repo:coverage` reports what
  was found, omitted, or truncated; report material gaps in Limitations instead
  of assuming absence.
- Ignore generated lockfiles, build or vendor directories, and binary or image
  assets unless a regression specifically originates there.
- Do not modify files, commit, push, or run destructive Git commands unless
  the trusted instructions explicitly authorize fixes and provide a validated
  Git target.

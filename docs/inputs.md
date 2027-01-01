# Non-Git inputs and image attachments

`internal/input/material` implements `review.InputSource` for local material
without invoking `git` or `gh`. Collection is read-only: it reads the supplied
paths and never writes or modifies them. The resulting `review.ReviewContext`
has `Git == nil` and is safe to use outside a repository.

## Input privacy and filtering

All input sources (Git changes, staged index, base/branch and PR diffs, explicit
files, folder walks, stdin, and image attachments) share one privacy policy in
`internal/input/privacy` before material is passed to a provider:

- Built-in sensitive paths are always skipped: `.env*` files (except
  `.env.example`, `.env.sample`, and `.env.template`), credential files such as
  `.npmrc`, `.netrc`, `.pypirc`, `.git-credentials`, `.htpasswd`, `auth.json`,
  SSH keys, and `*.pem`, `*.key`, `*.p12`, `*.pfx`, `.jks`, `.keystore`,
  `*.secret`; secret directories `.ssh`, `.aws`, `.gnupg`; and directory
  components named `secret`, `secrets`, `credentials`, or `.env*` at any depth
  (for both Git and explicit file inputs). Generated/vendor directories
  (`build`, `dist`, `vendor`, `node_modules`, etc.) are skipped inside the
  reviewed root/relative input path, but host ancestor directories above a
  reviewed root are not treated as part of the project. `.git` is skipped
  silently.
- Renames are filtered using both old and new paths, so renaming a sensitive
  path to a safe name (or vice versa) is skipped as a whole.
- Collected content is redacted line by line before transport. Sensitive
  assignments (`API_KEY=...`, JSON/YAML secret fields), bearer/basic
  credentials, URL userinfo, known token shapes, and private-key blocks
  (including PGP and incomplete blocks) are replaced with
  `[REDACTED]`/`[REDACTED PRIVATE KEY]`. Unified diffs are filtered too,
  including deleted (`-`) lines, so removing a committed secret cannot send the
  removed value to the provider. Redaction preserves line counts and unified
  diff line prefixes, including across multiline private-key blocks, so
  structured finding locations validate against exactly the material the
  provider received. Git changed-file lists, stats, material labels, and
  limitation messages are content-redacted as well, and paths whose names
  match sensitive content are skipped with a secret-free limitation.
- Image attachments are checked with the same path, trusted-exclusion, and
  content-redaction rules; sensitive or excluded attachment paths are skipped
  with secret-free limitations and never placed in provider context. A fully
  filtered attachment list is skipped without discarding already-collected Git
  or material text, and empty collection still fails closed.
- Skipped paths, redacted content, excluded paths, sensitive-content
  attachment paths, and ignored files encountered by material folder walks are
  reported in `ReviewContext.Limitations` with secret-free messages. A material
  collector with no text or attachments after filtering fails with `no review
  material collected` rather than sending empty or secret material. Git sources
  keep a valid `(no reviewable changes)` context with the same secret-free
  limitations when every changed file is filtered, and PR scope resolution
  turns an empty reviewable range into an explicit skipped review. Built-in Git
  pathspec exclusions and untracked files omitted by `.gitignore` are not
  reported individually.
- Filtered material and its limitations flow through the same structured
  result pipeline: prompts receive the redacted material and collection
  limitations, structured finding locations are validated against it with
  `output.ValidateLocations`, and final results merge privacy limitations with
  model-reported limitations. `pass` is downgraded to `comment` with approval
  withheld whenever any limitation or finding exists; trusted profiles with
  `incompleteReview: "fail"` reject such incomplete evidence as an incomplete
  error. Findings that cite skipped or withheld paths fail location validation
  instead of approving or publishing unverifiable results.
- Trusted exclusions are read only from trusted configuration (`exclusions` in
  version 2 `config.json`) and a `.minaoignore` file in the trusted
  configuration root (also `.minao/.minaoignore`). They use the same
  gitignore-like glob syntax as nested `.gitignore` files, but exclusions can
  only narrow collection: negation lines are ignored, built-in secret rules
  always win, and an untrusted repository `.gitignore`, `.minaoignore`, or
  `.minao/config.json` can never widen the policy. Invalid patterns,
  symlinks, oversized files, or non-UTF-8 `.minaoignore` files fail closed.
- `includeUntracked` (trusted version 2 config) and `--no-untracked` /
  `--include-untracked` control whether `--changes` adds untracked files; the
  default remains inclusion. `--exclude <glob>` adds trusted CLI exclusions.
- Dry-run previews omit content by default. `--dry-run --preview-files` opts
  into a bounded redacted preview of collected text blocks (still no model call
  or publication), with per-block and total byte limits and control-character
  escaping.
- Agent outbound tools (`webfetch`/`websearch` for OpenCode and
  `WebFetch`/`WebSearch` for Claude) are denied by default in generated
  permissions while model-provider API transport remains unchanged.

## Collector API

```go
collector := material.New(material.Options{
    Inputs:      []string{"docs", "report.md", "-"}, // folders, files, and stdin
    Attachments: []string{"diagram.png", "photo.webp"},
    Stdin:       os.Stdin,
    StdinLabel:  "stdin", // optional; defaults to "stdin"
    Limits:      material.DefaultLimits(),
    Exclusions:  []string{"docs/private/**"}, // trusted narrowing globs
})
ctx, err := collector.Collect(reqCtx, reviewRequest)
```

- `Inputs` are positional sources. `-` reads `Stdin` once; any other entry is
  an explicit regular file or folder. Order is preserved. Folder walks are
  deterministic (sorted entries, depth first).
- `Attachments` are repeatable explicit PNG, JPEG, or WebP files. Each is
  validated before it is exposed and becomes a `review.Attachment` with its
  original bytes, decoded MIME type, sanitized base name, absolute source
  path, byte size, and SHA-256 digest.
- Labels are the supplied path (slash-normalized) for explicit files and
  `folder/relative/path` for walked files; stdin uses `stdin` or `StdinLabel`.
  Control characters in labels and attachment names are escaped (`\n`, `\u001b`).
- Git sources also attach bounded `ReviewContext.Changes` metadata (status,
  path, and optional old path for renames/copies) as untrusted changed-path
  data. Lists over the 10000-entry `ReviewContext` limit are truncated, and
  paths longer than 4096 bytes or entries with invalid statuses are omitted;
  every omission is recorded as a `ReviewContext.Limitations` entry rather
  than failing the review. Trusted top-level path-specific review rules use
  this metadata for matching only through the shared preview/execution
  matcher; non-Git material reviews have no changed-path metadata and
  therefore match no path rules. Findings remain validated against the collected `git:changed-files`
  and diff scope by the canonical structured result contract.
- `Collect` returns a zero context on any error. Request validation follows
  `review.ReviewRequest.Validate`.

## Directory walks

- `.git` is skipped silently. Symlinks are resolved only when their target is
  inside the selected folder; links outside scope, links to directories,
  unresolvable links, and links resolving to protected, excluded, or ignored
  target paths are skipped and reported as limitations (targets inside `.git`
  are skipped silently).
- Excluded output/vendor directories: `build`, `dist`, `vendor`,
  `node_modules`, `target`, `coverage`, `.next`, `.expo`, `.venv`,
  `__pycache__`.
- Secret files and directories are skipped and reported under the shared input
  privacy policy above, including secret directory components at any depth
  (`secret`, `secrets`, `credentials`, `.env*`, `.ssh`, `.aws`, `.gnupg`),
  SSH keys, credential files, and `*.pem`, `*.key`, `*.p12`, `*.pfx`, `*.jks`,
  `*.keystore`, `*.secret`.
- Binary, invalid UTF-8, empty, oversized, and unreadable files are skipped
  with limitations. Binary detection is content-based (NUL byte or invalid
  UTF-8), not extension-based.

### Ignore rules

Nested `.gitignore` files are loaded while walking; more deeply nested rules
are evaluated after parent rules, and the last matching rule wins. Supported
syntax: blank lines, `#` comments, `!` negation, trailing `/` for directories,
leading or embedded `/` anchoring, `*`, `?`, `**`, and `[...]` character
classes (including `[!...]` negation). Trailing unescaped spaces are ignored
and `\` escapes the next character.

Unsupported syntax (for example brace patterns `{a,b}` or extglob `!(...)`)
fails closed: the parser records a limitation and treats the `.gitignore`'s
directory scope as ignored. Oversized (over 128 KiB), invalid, symlinked, or
unreadable `.gitignore` files are treated the same way.

Ignored paths, excluded directories, secrets, skipped links, and non-regular
entries are recorded in `ReviewContext.Limitations` (bounded to 64 entries).
Because limitations prevent `ReviewResult.Approved()`, incomplete collection
never becomes an unconditional approval. Structured model findings are also
validated against the collected material: paths must match a collected file
and line ranges must fit its collected lines (and, for Git targets, exact
membership in the pinned changed-file scope and collected old/new diff hunks,
including Git C-quoted paths and deleted files), otherwise the result fails as
incomplete. Structured previous findings from an incremental review are
validated separately against the previous review context block rather than the
current diff scope.

## Media validation

Explicit attachments are validated in this order before any full decode or
unbounded read:

1. Regular non-empty file and byte size (`MaxImageBytes`).
2. Decoded format from image headers with `image.DecodeConfig` (not the file
   extension). Only `png` (`image/png`), `jpeg` (`image/jpeg`), and `webp`
   (`image/webp`) are accepted. A valid PNG named `.jpg` keeps its label but is
   reported as `image/png`; a text file named `.png` is rejected.
3. Positive width/height against `MaxImageDimension` and pixel count against
   `MaxImagePixels`.
4. Bounded full read, format-consistent full decode to reject truncated or
   malformed images, then SHA-256 calculation. Original bytes are preserved.

## Limits

All bounds are configurable through `material.Limits`; zero selects the
default and negative values are rejected.

| Limit | Default |
| --- | --- |
| `MaxTextBytes` (per file/stdin) | 256 KiB |
| `MaxTotalTextBytes` | 16 MiB |
| `MaxFiles` | 2000 |
| `MaxImageBytes` | 5 MiB |
| `MaxImageDimension` (per side) | 8192 px |
| `MaxImagePixels` (width*height) | 16,000,000 px |
| `MaxAttachments` | 16 |

Directory files over a limit are skipped with limitations; explicit files,
stdin, and attachments over a limit fail with an actionable error. Collected
text also carries structured `ReviewUnit` entries and a `Coverage` summary so
results distinguish deliberate exclusions from truncated evidence and prevent
approval when in-scope material is incomplete. See
[bounded collection and coverage](large-changes.md).

## Git collection bounds

`internal/input/git` streams diffs instead of buffering a whole patch. Per-file
and per-hunk evidence is collected into bounded `ReviewUnit` entries with the
diff header preserved when hunks are stored as separate units. Zero-valued
`DiffOptions` bounds select defaults:

| Bound | Default |
| --- | --- |
| `MaxFiles` | 2000 changed files |
| `MaxTotalPatchBytes` | 16 MiB collected patch evidence |
| `MaxHunkBytes` | 128 KiB per hunk or diff header |
| `MaxLegacyDiffBytes` | 1 MiB for the legacy joined `Diff` string |

Above the legacy bound `ChangeSet.Diff` is left empty and the structured units
carry evidence; the engine renders those units into text blocks for the normal
single prompt request, while small reviews keep the existing
`git:changed-files`, `git:stat`, and `git:diff` text blocks. Default
lockfile/binary/generated pathspec exclusions and privacy-filtered paths are
counted as deliberate `coverage.excluded` entries without exposing excluded
content. Files omitted or cut by a bound are counted as `coverage.truncated`
gaps and prevent approval.

## Repository context

`internal/input/repoctx` builds provider-independent, bounded context for local
Git and GitHub reviews. It returns labeled untrusted text blocks in
`ReviewContext.Text`, so text-only backends (including the HTTP backend) get
the same supporting material as workspace-capable harnesses.

- **Opt-in and privacy:** `--changes`, `--staged`, `--base`, and `--pr` only
  collect related repository files when `--repo-context` (or trusted
  `MINAO_REPO_CONTEXT=true`) is explicitly set. The default remains the diff,
  stats, and changed-file list. Secret files/directories, excluded
  build/vendor directories, lockfiles, binary/non-UTF-8 files, symlinks, and
  traversal paths are never shared. Secret filtering covers `.env*` except the
  narrow `.env.example`/`.env.sample`/`.env.template` templates, hidden VCS and
  credential files (`.git-credentials`, `.netrc`, `.npmrc`, `.pypirc`,
  `.htpasswd`, `.pgpass`, `.my.cnf`, `.kubeconfig`, `.vault-token`,
  `auth.json`), credential/token/password/secret prefixes (for example
  `credentials.*`, `credential.*`, `token.*`, `password.*`, `api_key.*`,
  `service_account.*`), SSH keys, key/certificate suffixes, and credential
  directories (`.ssh`, `.aws`, `.azure`, `.docker`, `.gcloud`, `.gnupg`,
  `.kube`, `.vault`, `.config/gcloud`, `.config/gh`, `.config/containers`).
- **Pinned views:** `--staged` reads related files from the staged index tree
  (`git ls-files --cached` + index blobs), never from the dirty checkout.
  `--base`, `--pr`, and CI reviews read from the resolved immutable head
  commit. `--changes` reads the opted-in working tree (tracked plus
  non-ignored untracked files unless disabled by trusted configuration or
  `--no-untracked`). Related files follow the same trusted exclusions as the diff.
- **What is included:** nearby test files matched by repository naming
  conventions and related config/schema files matched by changed-file name.
  Context collection is path-based and bounded to those related files; it does
  not parse source symbols or search for definitions, callers, or callees.
- **Blocks and coverage:** file blocks are labeled `repo:test:<path>` or
  `repo:config:<path>` and include line-numbered excerpts. A final
  `repo:coverage` block always reports the source view, analyzed changed files,
  included categories, missing categories, omitted files, and listing or
  excerpt truncation. Truncation or skipped requested context is also reported
  in `ReviewContext.Limitations`, preventing unconditional approval.
- **Limits:** defaults bound rendered context to 64 KiB (`MaxContextBytes`),
  each file read to 128 KiB (`MaxFileBytes`), listed files to 4000
  (`MaxFilesListed`), related files to 16 (`MaxRelatedFiles`), candidate reads
  to 64 (`MaxCandidateFiles`), excerpt lines per file to 16
  (`MaxSnippetLines`), and analyzed changed files to 40 (`MaxChangedFiles`).
  Those seven bounds are configurable through `repoctx.Limits`, where zero
  selects defaults; the per-category cap (4), per-line excerpt cap (300 bytes),
  and recorded limitations cap (32) are fixed.
- **Dry-run visibility:** `--dry-run` includes each context label and byte size
  in the preview input plus collection limitations, without exposing file
  contents or invoking a backend.
- **Clean scopes:** empty reviewable local Git scopes skip before backend
  invocation and before creating snapshots/workspaces; empty PR/CI scopes skip
  before backend invocation and close their preparation snapshot after scope
  resolution. No optional context is collected on any skip path.

`internal/input/git` provides the pinned file trees (`CommitTree`, `IndexTree`,
`WorktreeTree`) and bounded output reads used by the adapters above.

## Errors

All input errors use `review.ClassInvalidRequest` (`review.ErrInvalidRequest`)
and wrap a message naming the path and violated boundary. Empty selections
(including directories with no collectable material) fail with
`no review material collected`. Malformed, unsupported, empty, or oversized
attachments fail before any partial context is returned. Context cancellation
or deadlines return the `canceled` or `timeout` review error classes.

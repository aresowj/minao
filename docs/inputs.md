# Non-Git inputs and image attachments

`internal/input/material` implements `review.InputSource` for local material
without invoking `git` or `gh`. Collection is read-only: it reads the supplied
paths and never writes or modifies them. The resulting `review.ReviewContext`
has `Git == nil` and is safe to use outside a repository.

## Collector API

```go
collector := material.New(material.Options{
    Inputs:      []string{"docs", "report.md", "-"}, // folders, files, and stdin
    Attachments: []string{"diagram.png", "photo.webp"},
    Stdin:       os.Stdin,
    StdinLabel:  "stdin", // optional; defaults to "stdin"
    Limits:      material.DefaultLimits(),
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
- Secret files and directories are skipped and reported: `.env*` (except
  `.env.example`, `.env.sample`, `.env.template`), `.npmrc`, `.netrc`,
  `.pypirc`, `.git-credentials`, `.htpasswd`, `auth.json`, credential/secret
  files, SSH keys, and `*.pem`, `*.key`, `*.p12`, `*.pfx`, `*.jks`,
  `*.keystore`, `*.secret`. Secret directories include `.ssh`, `.aws`, and
  `.gnupg`.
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
the engine can batch large directories deterministically and distinguish
deliberate exclusions from truncated evidence. See
[large-change reviews](large-changes.md).

## Git collection bounds

`internal/input/git` streams diffs instead of buffering a whole patch. Per-file
and per-hunk evidence is collected into bounded `ReviewUnit` entries with the
diff header preserved for continuation across batches. Zero-valued
`DiffOptions` bounds select defaults:

| Bound | Default |
| --- | --- |
| `MaxFiles` | 2000 changed files |
| `MaxTotalPatchBytes` | 16 MiB collected patch evidence |
| `MaxHunkBytes` | 128 KiB per hunk or diff header |
| `MaxLegacyDiffBytes` | 1 MiB for the legacy joined `Diff` string |

Above the legacy bound `ChangeSet.Diff` is left empty and the structured units
carry evidence; small reviews keep the existing `git:changed-files`,
`git:stat`, and `git:diff` text blocks. Default lockfile/binary/generated
pathspec exclusions are counted as deliberate `coverage.excluded` entries
without exposing excluded content. Files omitted or cut by a bound are counted
as `coverage.truncated` gaps and prevent approval.

## Errors

All input errors use `review.ClassInvalidRequest` (`review.ErrInvalidRequest`)
and wrap a message naming the path and violated boundary. Empty selections
(including directories with no collectable material) fail with
`no review material collected`. Malformed, unsupported, empty, or oversized
attachments fail before any partial context is returned. Context cancellation
or deadlines return the `canceled` or `timeout` review error classes.

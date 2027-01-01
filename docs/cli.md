# Minao CLI

`cmd/minao` is the standalone command-line entry point. It composes
the input sources, backends, location/publisher adapters, and review engine
behind one review pipeline. Defaults are read-only, non-publishing, and one
selected backend. Trusted CLI/config permissions may widen review shell access
from the read-only default, but untrusted repository configuration can never
widen permissions. No daemon, database, dynamic plugin loader, or MCP server
is included.

## Commands

```text
minao review <file|dir|-> [flags]
minao review --changes [flags]
minao review --staged [flags]
minao review --base <rev> [flags]
minao review --pr <number> [flags]
minao doctor [--discovery-only] [flags]
minao providers [--json] [flags]
minao config show [--json] [flags]
minao --version
minao --help
minao help <command>
```

Maintainer-only review quality evaluation is not part of the public `minao`
CLI; run `go run ./cmd/minao-eval` from a checkout as described in
[quality evaluation](evaluation.md).

Flags may appear before or after positional inputs; `--` ends flag parsing and
`-` reads stdin as review material.

### review

Input modes are mutually exclusive:

| Mode | Behavior |
| --- | --- |
| positional `<file\|dir\|->` | Collect explicit UTF-8 files, folders, or stdin. Outside Git works with no repository. |
| `--changes` | Read staged, unstaged, and untracked local Git changes. |
| `--staged` | Read only the staged index. |
| `--base <rev>` | Read changes from the merge-base of `<rev>` and `HEAD` to `HEAD`. |
| `--pr <number>` | Read a trusted same-repository GitHub PR head and its PR scope. |

Review flags:

- `--attach <path>` (repeatable): attach validated PNG, JPEG, or WebP images.
- `--exclude <glob>` (repeatable): trusted additional narrowing path exclusion
  pattern. Untrusted repository files never add exclusions.
- `--no-untracked` / `--include-untracked`: override trusted
  `includeUntracked` configuration for `--changes` (default includes untracked
  files, matching `git status --untracked-files=all`).
- `--instructions <text>`: trusted subject-specific review intent.
- `--focus <text>`: trusted review emphasis layered separately from material.
- `--profile <name>`: select a trusted named review profile from configuration.
  Explicit `--provider`, `--model`, and `--effort` settings retain precedence.
- `--use-profile-auth`: opt in to saved provider credentials in the isolated
  environment. By default only API keys supplied through environment variables
  are used. Environment keys take precedence over saved OpenCode credentials.
- `--provider <name>`: explicit provider (no fallback on failure).
- `--backend <id>`: require a specific backend adapter (`claude`, `opencode`,
  `codex`, or `http`).
- `--model <id>`: explicit model (no fallback).
- `--effort <value>`: model effort override.
- `--shell-mode <read-only|allowlist|full>`: trusted review shell policy
  (default `read-only`, which keeps the bounded read-only shell rules).
- `--allow-shell <pattern>` (repeatable): allow one shell command pattern in
  `allowlist` mode; passing it without `--shell-mode` selects `allowlist`.
  Entries follow the same validation as `permissions.allowedCommands`
  (including no `(`, `)`, `:`, or wildcard-only patterns; use `--shell-mode
  full` for unrestricted shell).
- `--format json|markdown`: output format (default `markdown`).
- `--dry-run`: render a content-free preview (including review coverage) and
  stop before any model call, authentication requirement, target setup, or
  publication. Cannot be combined with `--publish` or `--fix`. Preview input
  lists every labeled block (including `repo:*` and `repo:coverage`) and
  collection limitations without exposing block contents. The preview also
  identifies applicable trusted path-specific review rules by id only
  (`path_rules` in JSON, an Applicable Path Rules section in Markdown) without
  exposing rule instructions or matched changed paths.
- `--preview-files`: with `--dry-run`, opt into bounded, escaped, redacted
  previews of collected text blocks. Without it previews remain content-free.
- `--repo-context`: explicitly opt in to bounded related repository context for
  `--changes`, `--staged`, `--base`, and `--pr` (also enabled by the trusted
  environment variable `MINAO_REPO_CONTEXT=true`). The context includes
  nearby test files and matching config/schema excerpts as untrusted labeled
  text so text-only backends receive the same context. `--staged` context is
  read from the Git index only and never from the dirty checkout; `--base` and
  `--pr` context is pinned to resolved commit IDs. Default is off to avoid
  expanding local file sharing.
- `--repo <owner/name>`: repository override for `--pr` (otherwise
  `GITHUB_REPOSITORY` or a GitHub `origin` remote is used).
- `--publish`: explicitly publish a PR review and separate status comment.
  Requires `--pr`. Publication is advisory by default: a pass verdict is posted
  as `COMMENT`, never `APPROVE`, and existing review blockers are not cleared.
- `--approval-policy <advisory|approve>`: trusted publication approval policy.
  `advisory` (the default) never submits `APPROVE`; `approve` permits a fully
  normalized approved pass (no findings or limitations) to submit `APPROVE`
  pinned to the reviewed commit and retire only already Minao-owned blocker
  reviews. Requires `--publish` with `--pr`. Trusted configuration may set the
  same policy with `publication.approval`.
- `--reviewer <@user|@org/team>` (repeatable): request explicit human reviewers.
  Requires `--publish` with `--pr`.
- `--fix`: request guarded auto-fix on a validated PR target. Requires `--pr`.

Reviews use a canonical structured result contract: prompts require one
versioned fenced `minao-review` JSON envelope with validated summary, findings,
and limitations; the parser validates locations against the collected material
or pinned Git scope, generates deterministic Markdown with a single matching
verdict line, and rejects or downgrades malformed, incomplete, or legacy prose
so it cannot approve. Applicable trusted path-specific review rules are added
to the prompt before that fixed output contract and cannot override location
validation or result policy gates. Selected trusted profiles may set
`blockingSeverity` (default `high`) to escalate blocking findings to
`changes_requested` and `incompleteReview` (`comment` default or `fail`) to
gate incomplete results.

Published reviews render that normalized verdict, summary, findings, previous
findings, and limitations with the shared canonical Markdown generator, then
pin every POST (including the `COMMENT` rejection fallback) to the exact
reviewed commit and redact the final body. Prior blockers are
never cleared on `COMMENT`, fallback, incomplete evidence, or missing earlier
review context. `--publish`, `--approval-policy`, `--reviewer`, `--fix`, and
all input-mode combinations are validated before collection or transport I/O.
Fork or untrusted PR heads and
fork/cross-repository fix targets are rejected. `--fix` resolves a
`policy.FixGrant` against trusted PR metadata, uses an isolated snapshot, and
downgrades to a read-only review with a limitation when metadata, protected
paths, refs, or the target are not authorized. It never modifies the source
checkout directly. Backends that are not fix-capable fail with an
unavailable-capability exit.

For local CLI and CI fixes, the runner checks the branch, ancestry, Git
configuration, hooks, origin and changed paths. It rejects unrelated,
protected and excluded files. It commits pending edits in the isolated
snapshot, runs `git diff --check` and checks changed Go files with `gofmt -l`.
It requests a read-only re-review of the committed patch before pushing.
These checks do not run repository scripts. A failed pre-push check stops
delivery. The runner also verifies the remote SHA after pushing. If that
verification fails, the push may already have succeeded. Protected paths include `.github/workflows/**`, `.claude`, `.husky`,
`.opencode`, `opencode.json`, `opencode.jsonc`, reviewer prompt/config files,
`scripts/pr-review*`, and `patches/**`. CI Action auto-fix edits remain in the
workspace: the Claude action cannot commit or push, and any PR head advance
outside the runner-owned push is rejected before review.

Git reviews (`--changes`, `--staged`, `--base`, `--pr`) never load executable
settings or extensions authored by the target. PR and `<rev>` reviews use
private snapshots with hook isolation, scrubbed OpenCode project config, and
cleanup on success, failure, timeout, or cancellation. Clean local Git scopes
(`--changes`, `--staged`, `--base`) return an explicit skipped result without
invoking a backend or creating a snapshot. Clean PR scopes with no reviewable
files also skip without invoking a backend; PR and CI preparation create an
isolated snapshot to resolve scope and close it on the skip path. All input
modes apply the same sensitive path/content filtering before material reaches a
provider; trusted `exclusions` and `.minaoignore` policy are read only from
trusted configuration roots. Filtered material keeps line structure for
structured location validation, and privacy limitations enter the same final
verdict gates, so withheld or redacted evidence cannot yield an approval. See
[inputs and repository context](inputs.md#repository-context) for collection
bounds, privacy, and coverage reporting.

Git and material collection is bounded; structured `ReviewUnit` entries and
`coverage` (`selected`, `reviewed`, `excluded`, `failed`, `truncated`) appear
in previews and results. Deliberate policy exclusions are reported separately
from failed or truncated in-scope evidence, and incomplete coverage blocks
approval. Large diffs over the legacy joined-diff bound are still reviewed in
the original single prompt request by rendering bounded unit evidence into text
blocks; multi-request batching is not yet enabled. See
[bounded collection and coverage](large-changes.md).

### doctor

`minao doctor` checks every configured provider by default or one provider
with `--provider`. Local checks validate binaries, model/effort settings,
capabilities, and credentials without logging secret values. `--discovery-only`
skips live connectivity probes. Saved credentials are ignored unless
`--use-profile-auth` is passed; the flag also enables their use in isolated probes.
`--json` / `--format json` emits the stable
`engine.DoctorReport` structure; markdown is the default. Options include
`--model`, `--effort`, `--timeout`, and `--project-root`.

For `review` and `doctor`, use `--use-profile-auth` to import saved credentials;
`MINAO_ALLOW_PROFILE_AUTH` remains a legacy CI setting and does not enable
profile authentication for these commands. Fresh OpenCode runs continue to
exclude saved OpenCode credentials.

### providers

`minao providers` lists the effective provider registry: names, harnesses,
models, efforts, defaults, manual-only/open-weight flags, capabilities, fallback
order, and aliases. `--json` emits machine-readable output; markdown is a table.
Untrusted project configuration is not loaded.

### config show

`minao config show` prints the merged effective configuration with
credential-shaped and secret-named values redacted. JSON is the default;
`--format markdown` prints a short summary. Sources and registry metadata are
shown without credential values. Configured path rule ids, patterns, and
instruction byte counts are shown without rule instruction text.

### version and help

`--version` (or `version`) prints `minao <version>` for release builds
(for example, `minao 0.1.0`) and `minao dev` for default source builds.
`--help`, `-h`, `help`, and `help <command>` print usage and exit successfully.

## Exit codes

| Code | Meaning |
| --- | --- |
| `0` | Completed clean/non-blocking review (`pass` or `comment`), explicit skip, or successful dry-run/help/diagnostic command. |
| `1` | Completed blocking review (`changes_requested`). |
| `2` | Invalid flags, request combinations, configuration, or input validation error. |
| `3` | Execution, publication, integration, timeout, or cancellation failure. |
| `4` | Unavailable capability: provider/backend/binary/auth/capability, failed doctor report, or unsupported target. |

Stdout contains only parseable command output (review result, dry-run preview,
JSON report, help, or version). Progress and diagnostics go to stderr and are
redacted and bounded.

## Environment and configuration inputs

Trusted configuration precedence follows `internal/provider`: explicit CLI
settings, environment overrides, trusted project `.minao/config.json` (only
when trust is enabled), personal `os.UserConfigDir()/minao/{config,providers}.json`,
then embedded defaults. `MINAO_CONFIG_DIR` overrides the personal config
directory. Project config is ignored by default; trust it explicitly with
`MINAO_TRUST_PROJECT_CONFIG=true` or `MINAO_TRUSTED_ROOT=<dir>`.
`MINAO_CI=true` requires a separate trusted root. Top-level trusted version 2
`pathRules` define declarative path-specific review standards (for modules,
languages, sensitive directories, tests, migrations, and similar scopes);
named profiles cannot declare path rules. They are matched against changed
paths for local Git and PR reviews, including rename source and destination
paths and deletions, and are included only from trusted project/policy
configuration. See
[configuration.md](configuration.md#path-specific-review-rules-version-2)
for matching semantics, ordering, bounds, and trust rules.

Environment inputs (all trusted operator environment, never review-target
content):

- Selection: `MINAO_PROVIDER`, `MINAO_MODEL`, `MINAO_EFFORT`,
  `MINAO_MODEL_OPTIONS`. Legacy bridge fallbacks `PR_REVIEW_PROVIDER`,
  `PR_REVIEW_MODEL`, and `PR_REVIEW_MODEL_OPTIONS` are accepted when the
  Minao names are unset. Provider/model form a pair layer; an explicit CLI
  provider or model is not mixed with a lower-precedence model or provider.
- Backends: `MINAO_FRESH_OPENCODE` (legacy `PR_REVIEW_FRESH_OPENCODE`),
  `MINAO_INSTALL_SKILLS`, and binary
  overrides `MINAO_CLAUDE_BINARY`, `MINAO_OPENCODE_BINARY`,
  `MINAO_CODEX_BINARY`. Fresh OpenCode installs use the pinned versions in
  the trusted registry and isolated per-run prefixes.
- Repository context: `MINAO_REPO_CONTEXT=true` is the trusted opt-in used by
  CLI review and `ci prepare` (equivalent to `--repo-context`); it shares
  bounded nearby tests and related config/schema context beyond the diff. The
  reference workflow passes `vars.MINAO_REPO_CONTEXT` only as this explicit
  opt-in.
- Credentials: only environment variable **names** declared by the selected
  trusted provider entry (for example `OPENCODE_API_KEY`,
  `COMMANDCODE_API_KEY`, `DEEPSEEK_API_KEY`, `OPENROUTER_API_KEY`,
  `AI_GATEWAY_API_KEY`, `VERCEL_OIDC_TOKEN`, `VERCEL_TOKEN_PASS_API_KEY`,
  `CLAUDE_CODE_OAUTH_TOKEN`, `ANTHROPIC_API_KEY`) are consulted. Values are
  forwarded only to that backend's isolated environment and registered for
  redaction; they are never logged or written into configuration output.
- GitHub PR transport and publication: `MINAO_GITHUB_API_URL` or
  `GITHUB_API_URL` (loopback plain HTTP allowed for tests; remote must be
  HTTPS), `MINAO_GITHUB_TOKEN`, `GH_TOKEN`, or `GITHUB_TOKEN`,
  `GITHUB_REPOSITORY`, and `GITHUB_ACTOR`. Tokens are never logged.
  `MINAO_GITHUB_TOKEN` takes precedence over `GH_TOKEN`, then `GITHUB_TOKEN`.
  Any GitHub bearer token is accepted for API transport, so a consumer-owned
  GitHub App installation token or a fine-grained personal access token can
  replace the default identity. Only `github-actions[bot]` is recognized as
  the trusted review bot, so a different identity disables incremental
  review on synchronize and stale-review dismissal. The GitHub Actions job
  `GITHUB_TOKEN` remains the recommended default because it needs no setup,
  expires with the job, and stays scoped to one repository.

Opt-in `codex` and `http` harnesses are usable through trusted provider
overlays in personal or trusted project configuration. New backends are never
auto-installed from a review target.

## Go command registration (CI bridge)

`internal/cli` exposes an explicit composition registry so the CLI and CI
bridges register commands through code rather than init side effects:

```go
registry := cli.NewRegistry()
if err := cli.RegisterCommands(registry); err != nil {
    return err
}
// CI bridges may add bounded commands to the same registry:
// if err := registry.Register(cli.Command{Name: "my-cmd", Run: handler}); err != nil { ... }

app, err := cli.NewApp(cli.Options{
    Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
}, registry)
os.Exit(app.Run(ctx, os.Args[1:]))
```

Public helpers: `cli.NewRegistry()`, `cli.RegisterCommands(*Registry)`,
`cli.DefaultRegistry()`, `cli.NewApp(Options, *Registry)`, `(*App).Run`,
`cli.Run(ctx, args, stdin, stdout, stderr)`,
`cli.Execute(ctx, args, Options, *Registry)`, `cli.Options` (streams,
`Environ`, `WorkDir`, discovery/backends/HTTP/TempParent injection), and the
`cli.Exit*` constants.

## Verification

The CLI tests are offline after dependency setup. They cover file/dir/stdin
and attachment review outside Git with fake backends, invalid-combination
rejection before I/O, exit-code mapping, local temporary Git repository modes
(`--changes`, `--staged`, `--base`), PR metadata/scope/publication over a local
HTTP test transport, skip handling, guarded fix snapshot cleanup, doctor,
providers, redacted config, and explicit command registration. The maintainer
eval tool is tested separately under `cmd/minao-eval` and `internal/eval`.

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
minao watch [flags]
minao findings list|feedback|transfer|apply [flags]
minao hook pre-commit [flags]
minao doctor [--discovery-only] [flags]
minao providers [--json] [flags]
minao config show [--json] [flags]
minao --version
minao --help
minao help <command>
```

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
- `--instructions <text>`: trusted subject-specific review intent.
- `--focus <text>`: trusted review emphasis layered separately from material.
- `--profile <name>`: select a trusted named review profile from configuration.
  Explicit `--provider`, `--model`, and `--effort` settings retain precedence.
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
- `--dry-run`: render a content-free preview and stop before any model call,
  authentication requirement, target setup, or publication. Cannot be combined
  with `--publish` or `--fix`.
- `--repo <owner/name>`: repository override for `--pr` (otherwise
  `GITHUB_REPOSITORY` or a GitHub `origin` remote is used).
- `--incremental`: opt in to durable incremental findings review for local Git
  scopes (and PR findings context). Local `--changes`/`--staged` runs carry
  prior findings and skip unchanged targets; `--base <rev>` narrows to commits
  since the previous reviewed `HEAD` when it is an ancestor; `--pr` includes
  prior durable PR findings.
- `--transfer-local`: with `--pr`, explicitly copy local finding state for this
  repository into the PR finding scope before review.
- `--watch`: for local Git scopes only, run incrementally and repeat when the
  selected diff changes (foreground watcher, no daemon).
- `--watch-interval <dur>`: watch polling interval (default `2s`, minimum
  `10ms`); requires `--watch`.
- `--watch-max-runs <n>`: stop the watcher after `n` review runs; requires
  `--watch`.
- `--publish`: explicitly publish a PR review and separate status comment.
  Requires `--pr`.
- `--reviewer <@user|@org/team>` (repeatable): request explicit human reviewers.
  Requires `--publish` with `--pr`.
- `--fix`: request guarded auto-fix on a validated PR target. Requires `--pr`.

Reviews use a canonical structured result contract: prompts require one
versioned fenced `minao-review` JSON envelope with validated summary, findings,
and limitations; the parser validates locations against the collected material
or pinned Git scope, generates deterministic Markdown with a single matching
verdict line, and rejects or downgrades malformed, incomplete, or legacy prose
so it cannot approve. Selected trusted profiles may set `blockingSeverity`
(default `high`) to escalate blocking findings to `changes_requested` and
`incompleteReview` (`comment` default or `fail`) to gate incomplete results.

`--publish`, `--reviewer`, `--fix`, and all input-mode combinations are
validated before collection or transport I/O. Fork or untrusted PR heads and
fork/cross-repository fix targets are rejected. `--fix` resolves a
`policy.FixGrant` against trusted PR metadata, uses an isolated snapshot, and
downgrades to a read-only review with a limitation when metadata, protected
paths, refs, or the target are not authorized. It never modifies the source
checkout directly; when a successful guarded run leaves changes, the isolated
branch is pushed only through the validated snapshot push path. Backends that
are not fix-capable fail with an unavailable-capability exit.

Git reviews (`--changes`, `--staged`, `--base`, `--pr`) never load executable
settings or extensions authored by the target. PR and `<rev>` reviews use
private snapshots with hook isolation, scrubbed OpenCode project config, and
cleanup on success, failure, timeout, or cancellation.


### findings

`minao findings` inspects and manages private durable finding state for local
Git scopes (`changes`, `staged`, `base:<rev>`) and PR scopes (`--pr` with
`--repo` or `GITHUB_REPOSITORY`). State is isolated by repository, scope,
checksummed, private, and bounded; see [findings](findings.md) for the
lifecycle, state paths, structured envelope `finding_updates` extension,
checkpoint markers, and limits.

- `findings list [--scope <scope>] [--pr <n> --repo <r>] [--format json|markdown]`
  lists tracked findings and lifecycle counts.
- `findings feedback <id> --accepted-risk|--false-positive [--note <text>]`
  records explicit human disposition; `--clear` removes it. If `--scope` is
  omitted, every matching finding in the current repository's local scopes is
  updated.
- `findings transfer --pr <n> --repo <r> [--from <scope>|all] [--include-verified]`
  safely copies bounded local findings into a PR scope without overwriting
  destination state or feedback.
- `findings apply --scope <scope> --input <result.json|-> [--format json|markdown]`
  reconciles an existing structured envelope or review result offline.

### watch and hook

`minao watch` is a foreground local watcher defaulting to
`--changes --incremental`; pass `--staged` or `--base <rev>` to select another
local scope, and `--watch-interval`/`--watch-max-runs` to bound behavior.

`minao hook pre-commit` runs `review --staged --incremental` with the supplied
review flags. It exits 0 when there are no active blockers (including findings
with explicit accepted-risk/false-positive feedback) and 1 for a blocking
verdict. An unchanged staged diff still emits preserved active findings and
returns the blocking exit code when an unsuppressed medium-or-higher blocker
exists, so repeated commits cannot bypass the gate. An example script is at
`examples/hooks/pre-commit`.

### doctor

`minao doctor` checks every configured provider by default or one provider
with `--provider`. Local checks validate binaries, model/effort settings,
capabilities, and credentials without logging secret values. `--discovery-only`
skips live connectivity probes. `--json` / `--format json` emits the stable
`engine.DoctorReport` structure; markdown is the default. Options include
`--model`, `--effort`, `--timeout`, and `--project-root`.

### providers

`minao providers` lists the effective provider registry: names, harnesses,
models, efforts, defaults, manual-only/open-weight flags, capabilities, fallback
order, and aliases. `--json` emits machine-readable output; markdown is a table.
Untrusted project configuration is not loaded.

### config show

`minao config show` prints the merged effective configuration with
credential-shaped and secret-named values redacted. JSON is the default;
`--format markdown` prints a short summary. Sources and registry metadata are
shown without credential values.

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
`MINAO_CI=true` requires a separate trusted root.

Environment inputs (all trusted operator environment, never review-target
content):

- Finding state: `MINAO_FINDINGS_DIR` (private state root), otherwise
  `XDG_STATE_HOME/minao/findings/v1`, otherwise
  `$HOME/.local/state/minao/findings/v1`.

- Selection: `MINAO_PROVIDER`, `MINAO_MODEL`, `MINAO_EFFORT`,
  `MINAO_MODEL_OPTIONS`. Legacy bridge fallbacks `PR_REVIEW_PROVIDER`,
  `PR_REVIEW_MODEL`, and `PR_REVIEW_MODEL_OPTIONS` are accepted when the
  Minao names are unset. Provider/model form a pair layer; an explicit CLI
  provider or model is not mixed with a lower-precedence model or provider.
- Backends: `MINAO_FRESH_OPENCODE` (legacy `PR_REVIEW_FRESH_OPENCODE`),
  `MINAO_ALLOW_PROFILE_AUTH`, `MINAO_INSTALL_SKILLS`, and binary
  overrides `MINAO_CLAUDE_BINARY`, `MINAO_OPENCODE_BINARY`,
  `MINAO_CODEX_BINARY`. Fresh OpenCode installs use the pinned versions in
  the trusted registry and isolated per-run prefixes.
- Credentials: only environment variable **names** declared by the selected
  trusted provider entry (for example `OPENCODE_API_KEY`,
  `COMMANDCODE_API_KEY`, `DEEPSEEK_API_KEY`, `OPENROUTER_API_KEY`,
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
providers, redacted config, and explicit command registration.

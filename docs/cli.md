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
paths, refs, or the target are not authorized. Backends that are not
fix-capable fail with an unavailable-capability exit.

Normal read-only reviews and authorized guarded-fix runs share the same
canonical structured result contract: one versioned `minao-review` envelope
validated by `output.ParseResponse`, `output.NormalizeExecutionResult`,
`output.ValidateLocations`, and the engine's `parseResponse`/`completeResult`,
with canonical Markdown and the single verdict line generated from validated
fields. Only an explicitly authorized fix run receives the guarded auto-fix
instructions, which authorize focused workspace edits for verified issues
while still forbidding commits, pushes, branch changes, comments, and edits to
protected paths; its output contract changes only the edit-permission bullet.
The Claude Action transport appends the same canonical contract (and its fix
variant for auto-fix). The runner parses re-review responses through the same
parser, location validation, normalization, and verdict path; legacy prose or
missing/invalid structured evidence fails closed for re-review delivery. The
model never publishes the fix: the runner owns the complete guarded lifecycle:

1. Revalidate the active fix branch, pinned ancestry, hook isolation, and
   origin remote target.
2. Reject any candidate patch that edits protected paths, touches no files, or
   changes files unrelated to the verified findings reported by the original
   review, including unresolved previous findings from incremental reviews
   (adjacent matching test files are allowed).
3. Commit uncommitted candidate edits (or accept a candidate commit already
   created on the validated branch) as a runner-owned commit.
4. Run relevant runner-selected **static** checks in the isolated snapshot
   environment without credentials: `git diff --check` for patch whitespace
   and `gofmt -l` on changed existing Go source files. These checks fail closed
   on tool errors and never execute repository-controlled test suites, npm
   scripts, lifecycle hooks, or build scripts. Check output is bounded and the
   checks must leave the worktree clean.
5. Re-review the committed patch with a separate read-only review before
   delivery. The original verified findings and unresolved previous findings
   are supplied as a delimited untrusted evidence block
   (`review:original-findings`), and the re-review must verify the patch
   against those issues, reject unrelated changes, and complete without
   requesting changes, reporting medium-or-higher findings, or reporting
   limitations. Oversized original-findings evidence is safely truncated with
   an added limitation so re-review fails closed.
6. Push only the validated fix branch with hook isolation and transient auth,
   then verify the remote branch SHA matches the delivered commit.

Any validation, check, re-review, stale-branch, or pre-push failure stops
delivery before mutating the remote and exits with an execution failure. A
push acknowledged by the remote is followed by bounded re-query retries of
the remote branch SHA; if post-push verification still fails, delivery is
reported as `failed_verification` while retaining the acknowledged pushed
commit SHA (`commit_sha` and `remote_sha`), and the observed mismatch is in
the reason. Completed status refreshes after auto-fix keep the refused-head
`ai-review-sha` stamp so incremental review scope is preserved, and status
notes sanitize model-influenced changed file paths. The source checkout is
never modified directly and the isolated snapshot is always cleaned up.

CI Action-mode auto-fix never grants push, commit, add, or repository-code
execution permissions to the external action; user edits are staged into an
isolated snapshot and delivered through the same runner-owned lifecycle.
Finalize restores preserved pre-existing `.git/hooks` entries in action mode
from size-bounded backups via a verified staging swap while removing
model-planted entries; if restoration fails, the state directory and hook
backup are retained for recovery. Missing or unreadable state only neutralizes
hooks when an authenticated action-isolation marker proves action mode was
activated for that workspace; user hooks are untouched for local, skipped, or
unexposed workspaces. Any
PR head advance made outside the runner-owned push — including an action-pushed
commit — is rejected as a security failure before review, validation,
re-review, or publication and is never reported as delivered. Request and
re-review responses use the canonical structured contract with location
validation, normalization, and verdict generation; deterministic protected
paths include `.github/workflows/**`, `.husky`, `.claude`, `.opencode`, and
OpenCode config files. Every Git call against the action workspace uses an
isolated environment with private HOME and disabled global/system config and
replace objects, even when credentials or state are absent.

Machine output distinguishes guarded fix outcomes through an additive
`auto_fix` object in JSON review results (and an Auto-Fix section in Markdown):

- `disabled`: `--fix` was requested but downgraded by the guarded gates; the
  reason is included.
- `no_fixes`: the review completed and the model left no candidate changes.
- `failed_verification`: a candidate patch was rejected by branch, protected
  path, changes, check, re-review, stale-branch, pre-push failure, or
  post-push remote verification; `reason_code`, `reason`, `checks`, and any
  local candidate commit are shown. `remote_sha` is absent for pre-push
  failures and retained (equal to the acknowledged pushed commit) when
  post-push remote verification fails.
- `delivered`: the runner committed, verified, re-reviewed, pushed, and
  remotely SHA-verified the fix; `commit_sha` and matching `remote_sha` are
  included.

`minao ci execute` and `minao ci resume` expose the same `auto_fix` object in
`--json` output and as `auto_fix_status`, `auto_fix_reason_code`,
`auto_fix_reason`, `auto_fix_commit_sha`, and `auto_fix_remote_sha` outputs.
CI local execution uses the same lifecycle and checks as CLI `--pr --fix`.
Claude action (OAuth/WIF) CI phases require a runner-supplied
`MINAO_STATE_KEY` of at least 32 characters; the reference workflow generates
a masked per-run key and exposes it only to prepare, resume/execute, and
finalize. Action-mode CI state is HMAC-authenticated and requires a
disposable, isolated runner boundary with no surviving cross-step processes;
see [architecture](architecture.md#guarded-auto-fix-state-and-runner-isolation).
On CLI `--fix` verification failures the JSON/Markdown result still reports
the completed review alongside `failed_verification`, while the process exits
with the execution failure code. If the review was already published, the
durable status comment is explicitly terminalized as failed with the
`auto_fix` outcome notes instead of remaining completed. Changes inspection
errors are surfaced as verification failures instead of being ignored.

Git reviews (`--changes`, `--staged`, `--base`, `--pr`) never load executable
settings or extensions authored by the target. PR and `<rev>` reviews use
private snapshots with hook isolation, scrubbed OpenCode project config, and
cleanup on success, failure, timeout, or cancellation.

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
HTTP test transport, skip handling, guarded fix delivery/no-op/failure
lifecycle (dirty, committed, protected-path, check, re-review, stale-branch,
and cleanup cases), doctor, providers, redacted config, and explicit command
registration.

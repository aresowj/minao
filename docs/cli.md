# FreshAyes CLI

`cmd/freshayes` is the standalone v0.1.0 command-line entry point. It composes
the input sources, backends, location/publisher adapters, and review engine
behind one review pipeline. Defaults are read-only, non-publishing, and one
selected backend. No daemon, database, dynamic plugin loader, MCP server, or
public release surface is included.

## Commands

```text
freshayes review <file|dir|-> [flags]
freshayes review --changes [flags]
freshayes review --staged [flags]
freshayes review --base <rev> [flags]
freshayes review --pr <number> [flags]
freshayes doctor [--discovery-only] [flags]
freshayes providers [--json] [flags]
freshayes config show [--json] [flags]
freshayes --version
freshayes --help
freshayes help <command>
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
- `--provider <name>`: explicit provider (no fallback on failure).
- `--backend <id>`: require a specific backend adapter (`claude`, `opencode`,
  `codex`, or `http`).
- `--model <id>`: explicit model (no fallback).
- `--effort <value>`: model effort override.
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

### doctor

`freshayes doctor` checks every configured provider by default or one provider
with `--provider`. Local checks validate binaries, model/effort settings,
capabilities, and credentials without logging secret values. `--discovery-only`
skips live connectivity probes. `--json` / `--format json` emits the stable
`engine.DoctorReport` structure; markdown is the default. Options include
`--model`, `--effort`, `--timeout`, and `--project-root`.

### providers

`freshayes providers` lists the effective provider registry: names, harnesses,
models, efforts, defaults, manual-only/open-weight flags, capabilities, fallback
order, and aliases. `--json` emits machine-readable output; markdown is a table.
Untrusted project configuration is not loaded.

### config show

`freshayes config show` prints the merged effective configuration with
credential-shaped and secret-named values redacted. JSON is the default;
`--format markdown` prints a short summary. Sources and registry metadata are
shown without credential values.

### version and help

`--version` (or `version`) prints `freshayes 0.1.0`. `--help`, `-h`, `help`, and
`help <command>` print usage and exit successfully.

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
settings, environment overrides, trusted project `.freshayes/config.json` (only
when trust is enabled), personal `os.UserConfigDir()/freshayes/{config,providers}.json`,
then embedded defaults. `FRESHAYES_CONFIG_DIR` overrides the personal config
directory. Project config is ignored by default; trust it explicitly with
`FRESHAYES_TRUST_PROJECT_CONFIG=true` or `FRESHAYES_TRUSTED_ROOT=<dir>`.
`FRESHAYES_CI=true` requires a separate trusted root.

Environment inputs (all trusted operator environment, never review-target
content):

- Selection: `FRESHAYES_PROVIDER`, `FRESHAYES_MODEL`, `FRESHAYES_EFFORT`,
  `FRESHAYES_MODEL_OPTIONS`. Legacy bridge fallbacks `PR_REVIEW_PROVIDER`,
  `PR_REVIEW_MODEL`, and `PR_REVIEW_MODEL_OPTIONS` are accepted when the
  FreshAyes names are unset. Provider/model form a pair layer; an explicit CLI
  provider or model is not mixed with a lower-precedence model or provider.
- Backends: `FRESHAYES_FRESH_OPENCODE` (legacy `PR_REVIEW_FRESH_OPENCODE`),
  `FRESHAYES_ALLOW_PROFILE_AUTH`, `FRESHAYES_INSTALL_SKILLS`, and binary
  overrides `FRESHAYES_CLAUDE_BINARY`, `FRESHAYES_OPENCODE_BINARY`,
  `FRESHAYES_CODEX_BINARY`. Fresh OpenCode installs use the pinned versions in
  the trusted registry and isolated per-run prefixes.
- Credentials: only environment variable **names** declared by the selected
  trusted provider entry (for example `OPENCODE_API_KEY`,
  `COMMANDCODE_API_KEY`, `DEEPSEEK_API_KEY`, `OPENROUTER_API_KEY`,
  `CLAUDE_CODE_OAUTH_TOKEN`, `ANTHROPIC_API_KEY`) are consulted. Values are
  forwarded only to that backend's isolated environment and registered for
  redaction; they are never logged or written into configuration output.
- GitHub PR transport and publication: `FRESHAYES_GITHUB_API_URL` or
  `GITHUB_API_URL` (loopback plain HTTP allowed for tests; remote must be
  HTTPS), `FRESHAYES_GITHUB_TOKEN`, `GH_TOKEN`, or `GITHUB_TOKEN`,
  `GITHUB_REPOSITORY`, and `GITHUB_ACTOR`. Tokens are never logged.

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

# Minao configuration and provider registry

Minao ships its provider, harness, and generic pinned skill defaults as
embedded JSON assets in `internal/provider/assets/`. Configuration only selects
from or extends that data; target repositories cannot supply executable
settings, binaries, endpoints, or policy changes.

## Precedence and trust

Configuration is loaded in descending precedence:

1. **Explicit CLI settings** (`provider`, `model`, `effort`, `modelOptions`, `permissions`)
2. **Trusted project config**: `<root>/.minao/config.json`
3. **Personal config**: `os.UserConfigDir()/minao/config.json` and
   `os.UserConfigDir()/minao/providers.json`
4. **Embedded defaults** (`assets/providers.json` and `assets/skills.json`)

Fields merge individually: non-empty `provider`, `model`, `effort`, and
`profile` override lower layers. Because `provider` and `model` are a pair, an
overlay that sets only one clears the lower layer's other field: a
`provider`-only override falls back to that provider's default model, and a
`model`-only override infers the provider from the model. `modelOptions` merge
per selector and per provider key, so a higher layer replaces only the entries
it names. Top-level `pathRules` concatenate across trusted layers in ascending
precedence order; duplicate ids are rejected instead of overriding a lower
layer. Higher-precedence trusted layers replace `permissions` as a whole when
specified.

Version 2 config documents also accept named `profiles`, a selected `profile`,
trusted review shell `permissions`, trusted input exclusions, and trusted
publication policy. Profile definitions merge by name as **whole records**: a
higher-precedence profile with the same name replaces the lower record without
field inheritance. When a layer selects a profile, the profile supplies its
selection fields for that layer before that layer's own explicit fields; the
CLI/explicit settings layer is applied last. Profile `focus`, `criteria`, and
limits are read only from the selected resolved profile.

Project trust is explicit:

- Locally, `LoadOptions.TrustProjectConfig` must be true before
  `<ProjectRoot>/.minao/config.json` is read. Without trust that file is
  ignored (even if malformed or hostile).
- `LoadOptions.TrustedRoot` is an explicitly trusted config root.
- In CI (`LoadOptions.CI`), `TrustedRoot` is **required** and must resolve to a
  directory outside `ProjectRoot`. Config is read only from
  `<TrustedRoot>/.minao/config.json`; the PR checkout's config is ignored
  even when `TrustProjectConfig` is set.

The same trust rules apply to optional `.minao/instructions.md`. For local
reviews, set `MINAO_TRUST_PROJECT_CONFIG=true` only in a checkout you
trust, or use `MINAO_TRUSTED_ROOT` to point at a separate policy directory.
In GitHub CI, put the file under `--policy-root` on the trusted checkout.
The standard review engine and Claude Action include it as trusted guidance
alongside the review intent. PR titles remain untrusted review material.

Use UTF-8 text without NUL bytes, up to 64 KiB. Neither `.minao` nor
`instructions.md` may be a symlink. Keep secrets out of this file because
its contents go to the selected reviewer.

Registry overlays may only:

- Add **new** providers on an opt-in harness profile (`http` or `codex`).
  Built-in providers cannot be modified.
- Add aliases for existing providers (case-insensitive lookup; aliases cannot
  collide with a provider or harness name and cannot form chains).

The following are always denied:

- Changing `fallbackList`, `defaultProvider`, `allowCommentModelOverride`,
  `allowedCommentAssociations`, `reviewLabels`, or harnesses/binaries.
- Adding providers on the non-opt-in `claude` or `opencode` harnesses.
- Setting `baseURL` on non-HTTP profiles, using plain HTTP for a non-loopback
  host, or embedding credentials in URLs.
- Storing credential values. Credentials are environment variable **names**
  (`authEnvVars`) validated as `^[A-Z][A-Z0-9_]*$`. Literal secret fields,
  unknown fields, sensitive model-option headers, and invalid env names fail
  validation without echoing values.
- Making `read_only` false or widening a provider's capabilities past its
  harness bounds.

## Registry schema

`assets/providers.json` (schema version 2):

```json
{
  "version": 2,
  "defaultProvider": "opencode",
  "allowCommentModelOverride": false,
  "fallbackList": [
    { "provider": "opencode", "model": "opencode/deepseek-v4.1-flash" }
  ],
  "allowedCommentAssociations": ["OWNER", "MEMBER", "COLLABORATOR"],
  "reviewLabels": { "ai-review:anthropic": "anthropic" },
  "aliases": {},
  "providers": {
    "provider-id": {
      "displayName": "Name",
      "harness": "opencode",
      "openWeight": true,
      "manualOnly": false,
      "model": "provider/model",
      "modelNote": "description",
      "effort": "default",
      "authEnvVars": ["PROVIDER_API_KEY"],
      "candidateEnvVars": ["PROVIDER_API_KEY"],
      "probeEnvVar": "PROVIDER_API_KEY",
      "profilePaths": ["~/.config/opencode"],
      "profileAuthKey": "provider-id",
      "profileAuthPath": "~/.local/share/opencode/auth.json",
      "profileAuthFirst": false,
      "profilePresenceFallback": false,
      "authProbe": {
        "kind": "http_status",
        "envVar": "PROVIDER_API_KEY",
        "baseURLEnvVar": "PROVIDER_API_BASE_URL",
        "defaultBaseURL": "https://api.example.com",
        "path": "/v1/models",
        "header": "Authorization",
        "prefix": "Bearer ",
        "extraHeaders": {}
      },
      "baseURL": "https://only-for-http-harness.example/v1",
      "capabilities": {
        "read_only": true,
        "network_access": true,
        "max_input_bytes": 1048576,
        "max_timeout_seconds": 600,
        "supported_media_types": ["image/png"]
      }
    }
  },
  "harnesses": {
    "harness-id": {
      "displayName": "Name",
      "kind": "cli",
      "binary": "tool",
      "fallbackBinaries": [],
      "installNpmPackage": "@scope/tool",
      "installNpmVersion": "1.2.3",
      "promptFile": ".github/prompts/review-tool.md",
      "invokeMode": "mode",
      "allowedTools": [],
      "doctorArgs": [],
      "reviewArgs": [],
      "timeoutSeconds": 1200,
      "maxSteps": 20,
      "optIn": false,
      "capabilities": { "read_only": true, "network_access": true }
    }
  }
}
```

Invariants validated by `Registry.Validate()` and `ValidateProvider`:

- Every provider names an existing harness. `openWeight: true` requires the
  `opencode` harness.
- Every fallback entry names an existing **non-manual-only** provider and an
  explicit model. Opt-in harnesses never appear in `fallbackList`.
- A manual-only provider cannot be `defaultProvider`.
- `allowCommentModelOverride` remains `false`; only known comment associations
  are accepted.
- Harness npm installs carry exact `x.y.z` versions.
- Every harness and provider capability declares `read_only: true` and
  positive input/timeout bounds. Provider capabilities may only narrow the
  harness declaration.

### Built-in providers

Automatic selection tries the available providers in fallback order.

| Provider | Harness | Model | Notes |
|---|---|---|---|
| `opencode` *(default)* | `opencode` | `opencode/deepseek-v4.1-flash` | fallback 1 |
| `commandcode` | `opencode` | `commandcode/deepseek/deepseek-v4.1-flash` | fallback 2 |
| `opencode-go` | `opencode` | `opencode-go/deepseek-v4.1-flash` | fallback 3 |
| `openrouter` | `opencode` | `openrouter/deepseek/deepseek-v4.1-flash` | fallback 4 |
| `deepseek` | `opencode` | `deepseek/deepseek-flash` | fallback 5, zero-token balance check |
| `vercel` | `opencode` | `vercel/deepseek/deepseek-v4.1-flash` | fallback 6, Vercel AI Gateway |
| `vercel-token-pass` | `opencode` | `vercel-token-pass/deepseek/deepseek-v4.1-flash` | fallback 7, Vercel Token Pass |
| `anthropic` | `claude` | `opus` | `manualOnly: true`; never automatic |

Vercel providers use OpenCode's first-party `vercel` provider and seed its
saved credential from `AI_GATEWAY_API_KEY`, `VERCEL_OIDC_TOKEN`,
`VERCEL_AI_GATEWAY_API_KEY`, or `VERCEL_TOKEN`. `vercel-token-pass` also accepts
`VERCEL_TOKEN_PASS_API_KEY` and `TOKEN_PASS_API_KEY`; when several credentials
are set, a Token Pass key takes precedence over an AI Gateway API key, which
takes precedence over OIDC. The aliases `vercel-ai-gateway` and `ai-gateway`
select `vercel`, and `token-pass` selects `vercel-token-pass`. OpenCode receives
the underlying `vercel/<model>` selector for both providers.

`ai-review:anthropic` and `/review provider=anthropic` manually pin Anthropic
Opus. Model overrides in PR comments remain ignored
(`allowCommentModelOverride: false`).

### GitHub trigger policy

GitHub runtime code (`internal/integration/github/intake`) interprets the
trusted, resolved registry as an immutable `TriggerPolicy` built from the
provider catalog, `defaultProvider`, aliases, `reviewLabels`, and
`allowedCommentAssociations`. `allowCommentModelOverride`,
`allowedCommentAssociations`, and `reviewLabels` are legacy GitHub trigger
compatibility fields: they are validated with the registry so configuration
cannot weaken policy, but provider resolution and the review engine do not
consume them.

- Authorized `/review` comments (fixed gate author associations `OWNER`,
  `MEMBER`, `COLLABORATOR`; non-bot, on a PR) and operator `workflow_dispatch`
  inputs may explicitly name any configured provider, including opt-in `http`
  or `codex` providers and aliases; names are canonicalized and unknown names
  fail before status comments or model calls. Building a trigger policy
  rejects any registry whose `allowedCommentAssociations` narrows or otherwise
  differs from the fixed gate association set.
- In CI, non-empty trusted `MINAO_PROVIDER` / `MINAO_MODEL` environment
  settings provide the provider/model defaults. Non-empty workflow dispatch
  inputs override them. Each layer uses pair semantics: provider-only selects
  that provider's default model; model-only infers its provider. The reference
  workflow maps matching GitHub repository variables into these environment
  names. Legacy `PR_REVIEW_PROVIDER` / `PR_REVIEW_MODEL` remain supported when
  the Minao variables are unset.
- Automatic PR triggers never pin a provider, manual-only providers never
  become the default or enter automatic routing, and comment model/effort
  overrides remain ignored.
- Label triggers keep the gate's default eligibility (`ai-review` generic and
  mapped `ai-review:<provider>` labels); arbitrary custom label triggers are
  not added. Trigger policy is loaded only from trusted configuration, never
  from the reviewed checkout.

### Built-in harnesses and opt-in profiles

- `claude` (Claude Code CLI, opens with `@anthropic-ai/claude-code@2.1.330`)
- `opencode` (OpenCode CLI, `@opencode/cli@2.4.2`, `maxSteps: 20`)
- `codex` (**opt-in**): Codex CLI profile, binary `codex`, media list declared
- `http` (**opt-in**): OpenAI-compatible HTTP profile, no binary, requires a
  provider `baseURL`

`CLAUDE_CODE_OAUTH_TOKEN` is reserved for Claude Code. Custom HTTP and
Codex providers cannot declare it in `authEnvVars`. The built-in Anthropic
provider uses only `ANTHROPIC_API_KEY` for its direct `/v1/models` probe.

Extra compatible HTTP provider (personal `providers.json` or trusted project
config):

```json
{
  "version": 1,
  "providers": {
    "local-llm": {
      "displayName": "Local compatible model",
      "harness": "http",
      "model": "local/review-model",
      "baseURL": "http://127.0.0.1:11434/v1",
      "authEnvVars": ["LOCAL_LLM_API_KEY"],
      "capabilities": {
        "read_only": true,
        "network_access": true,
        "max_input_bytes": 524288,
        "max_timeout_seconds": 300,
        "supported_media_types": ["image/png"]
      }
    }
  },
  "aliases": { "local": "local-llm" }
}
```

Remote endpoints must use HTTPS; plain HTTP is accepted only for `localhost`,
`127.0.0.1`, and `::1`.

## Configuration files

`config.json` documents (and the `providers`/`aliases` overlay shape accepted
by personal `providers.json`) are described by `schemas/config.schema.json`.
The embedded `internal/provider/assets/providers.json` file is a full registry
document described in the Registry schema section above; it is not validated
by the config schema. Config version 1 keeps its original fields and semantics.
Version 2 explicitly adds `profile`, `profiles`, `permissions`, `pathRules`,
`exclusions`, and `includeUntracked`; any of those fields in a version 1 (or
unversioned) document is rejected, even when empty.

`config.json` version 1 (personal or trusted project `.minao/config.json`):

```json
{
  "version": 1,
  "provider": "openrouter",
  "model": "openrouter/deepseek/deepseek-v4.1-flash",
  "effort": "default",
  "modelOptions": {
    "openrouter/deepseek/deepseek-v4.1-flash": {
      "openrouter": {
        "provider": { "order": ["DeepSeek"], "allow_fallbacks": false }
      }
    }
  },
  "providers": {},
  "aliases": {}
}
```

`config.json` version 2 adds trusted named review profiles:

```json
{
  "version": 2,
  "profile": "security",
  "profiles": {
    "security": {
      "provider": "openrouter",
      "model": "openrouter/deepseek/deepseek-v4.1-flash",
      "effort": "high",
      "fallbackList": [
        { "provider": "deepseek", "model": "deepseek/deepseek-flash" }
      ],
      "focus": "Prioritize authorization and input-validation paths.",
      "criteria": "Report concrete security regressions with exact locations.",
      "maxAttempts": 2,
      "attemptTimeoutSeconds": 600,
      "totalBudgetSeconds": 1800
    }
  },
  "provider": "deepseek",
  "model": "deepseek/deepseek-flash"
}
```

Profile fields:

- `provider`, `model`, `effort`: provider/model selection validated against the
  merged registry; aliases are canonicalized. Omitted `model` uses the
  provider default; a model-only profile infers its provider.
- `fallbackList`: ordered `{ "provider", "model" }` candidates. Every entry is
  validated and canonicalized. An **omitted** list uses the unchanged embedded
  fallback list; an **explicit empty list** (`"fallbackList": []`) means no
  automatic fallback. Explicit profile entries may name an already configured
  opt-in `http` or `codex` provider; `manualOnly` providers are never allowed.
  The embedded `Registry.FallbackList` is never mutated.
- `focus`, `criteria`: inline trusted operator text (bounded to 8192 and 16384
  characters). `criteria` may be a string or an array of up to 16 strings
  (each up to 1023 characters) joined by newlines. Never source either from
  untrusted review material.
- `maxAttempts`: bounded 1–10; `0` or omitted means the legacy default 4.
- `attemptTimeoutSeconds`: bounded 0–86400; `0` or omitted means the legacy
  harness/provider timeout. `totalBudgetSeconds`: bounded 0–86400; `0` or
  omitted means the legacy CLI/engine step budget.
- `blockingSeverity`: trusted minimum finding severity that deterministically
  escalates the final verdict to `changes_requested`. Accepts `none`, `low`,
  `medium`, `high` (default), or `critical`. Model verdicts cannot downgrade a
  finding at or above this threshold; the engine records a limitation when it
  escalates the verdict. `none` disables severity escalation.
- `incompleteReview`: trusted gate for results with limitations, warnings, or
  legacy non-structured responses. `comment` (default) downgrades a would-be
  approval to `comment`; `fail` rejects the review as an `incomplete` error so
  incomplete, legacy, or partly-inspected work cannot be reported as a
  successful review. Neither mode can approve incomplete evidence.
- Profiles cannot declare `pathRules`, executable hooks, command paths,
  endpoints, credentials, or permission/capability changes.

`ResolveProfile(registry, profile)` validates/canonicalizes a profile and
returns a defensive `ResolvedProfile`; `ResolveRouting(registry, profile)`
returns a defensive `RoutingPolicy` (`fallbackList`, limits) that engine
callers can supply to `ResolveProviderWithRouting` / `NextProviderWithRouting`.
Legacy `ResolveProvider` and `NextProvider` keep the embedded fallback list.
The CLI, CI review phases, `Config.Resolve`, and the engine apply the selected
profile's primary candidate, fallback list, focus, criteria, and limits.
Explicit CLI or repository provider/model overrides take precedence over the
profile and keep the legacy no-fallback behavior.
The same precedence and trust rules apply to profiles and path rules: an
untrusted project config (including profiles and path rules) is ignored
entirely, and CI reads profiles and path rules only from the separate policy
root.

### Review shell permissions (version 2)

Trusted version 2 configuration may set `permissions` to widen shell access for
review agents. The default is strictly read-only:

```json
{
  "version": 2,
  "permissions": {
    "shell": "allowlist",
    "allowedCommands": ["go test *", "npm run lint"]
  }
}
```

- `shell`: `""` or `"read-only"` (default), `"allowlist"`, or `"full"`. Any
  other value is rejected.
- `allowedCommands`: required and non-empty only when `shell` is `"allowlist"`,
  and must be empty/omitted for every other mode. There are at most 64 entries;
  each is trimmed, non-empty, at most 256 characters, contains no control
  characters, cannot contain `(`, `)`, or `:`, and cannot be wildcard-only
  (`*`, `**`, `* *`, or whitespace plus `*`; use `"shell": "full"` instead).
- `shell: "allowlist"` keeps the read-only shell deny and adds one allow rule
  per entry plus the bounded git read rules and dangerous git flag denies.
  Claude action allowlist mode allows `gh pr` inspection and only the exact
  bounded `git diff <base>..<head>` / `git log <last>..<head>` commands named
  by the trusted review prompt (plus safe `git status`/`git ls-files` reads),
  rather than broad `git diff`/`git log`/`git show` patterns; dangerous git
  flag denies are emitted as defense in depth. For OpenCode,
  `shell: "full"` allows shell broadly while keeping `.env` read denies,
  external-directory denial, and question/subagent denies; because unrestricted
  shell can still read files such as `.env`, those tool-level denies are
  defense in depth, not a sandbox boundary. For Claude native review and the
  Claude action path, `full` adds `Bash`, lifts the git read denies, and keeps
  `ScheduleWakeup`, `WebFetch`, and `WebSearch` denied in every mode. Standalone
  Claude material review stays locked down without shell/file tools.
  OpenCode read-only and auto-fix permissions deny `webfetch` and `websearch`
  by default; disabling arbitrary outbound agent tools does not change the
  intended provider/model API transport.

Permissions merge with normal trusted-configuration precedence (explicit CLI
flags, trusted project `.minao/config.json`, personal `config.json`, then the
read-only default), and a higher layer replaces the whole `permissions` record
when specified, including an explicit `permissions: {}` or `"shell": ""` that
resets the policy to the read-only default. Untrusted project
`.minao/config.json` is ignored entirely, so a reviewed repository can never
widen shell permissions; CI reads permissions only from its separate trusted
policy root and threads them into both local backends and the Claude action
plan. Review profiles cannot declare or change permissions. Equivalent CLI
overrides are `--shell-mode` and repeatable `--allow-shell`.

### Path-specific review rules (version 2)

Trusted version 2 configuration may declare declarative path-scoped review
standards in top-level `pathRules`. Rules can target modules, languages,
sensitive directories, tests, migrations, or any other repository layout
without adding executable code or arbitrary configuration. Named profiles
cannot declare `pathRules`; rule selection is independent of the selected
profile.

```json
{
  "version": 2,
  "pathRules": [
    {
      "id": "payments-module",
      "paths": ["services/payments/**"],
      "excludePaths": ["services/payments/fixtures/**"],
      "instructions": "Check idempotency keys, currency rounding, and ledger transaction boundaries."
    },
    {
      "id": "go-language",
      "paths": ["**/*.go"],
      "instructions": "Check error wrapping, context cancellation, and goroutine cleanup."
    },
    {
      "id": "sensitive-automation",
      "paths": [".github/workflows/**", "internal/auth/**"],
      "instructions": "Review privilege boundaries, secret handling, and trusted-input validation."
    }
  ]
}
```

Rule fields are exact; unknown fields are rejected:

- `id` (required): stable lowercase identifier matching
  `^[a-z][a-z0-9._-]*$`, at most 64 bytes.
- `paths` (required): 1–16 unique repository-relative glob patterns, each at
  most 256 bytes. Only `*` (within one segment), `?` (one non-slash
  character), and a complete `**` segment (zero or more segments) are
  supported. Patterns cannot be absolute, contain `.`/`..` or empty segments,
  start/end with `/`, contain backslashes, NUL, control characters (Unicode
  `Cc`), or Unicode format controls (`Cf`), or unsupported bracket/brace glob
  syntax.
- `excludePaths` (optional): up to 16 unique patterns with the same syntax.
  An entry does not match a path that matches any exclude pattern for the same
  rule.
- `instructions` (required): bounded trusted review guidance, 1–4096
  characters, valid UTF-8, no NUL, control characters (Unicode `Cc`), or
  Unicode format controls (`Cf`) except tab/newline.

One trusted rule list:

1. Each trusted config document may declare up to 32 rules with unique ids.
2. Trusted layers concatenate their top-level rules in ascending precedence
   (personal then trusted project/policy config), preserving declaration order.
   Duplicate ids across layers are rejected rather than overridden, and the
   combined effective list accepts at most 64 rules. Loading the same config
   path twice counts once.
3. Selected profiles never inherit, add, or override path rules; profile
   documents containing `pathRules` are rejected as unknown fields.
4. Version 1 and unversioned documents reject any `pathRules` field even when
   empty or written with different JSON key casing.

Matching uses one shared matcher over bounded structured changed-path metadata
collected from Git, never target-provided instructions or config. The matcher
precompiles trusted patterns and enforces a deterministic work budget; if the
budget is exhausted, evaluation stops, the rules matched so far are retained,
and an incomplete-evaluation limitation is surfaced in previews, CLI/CI
prepare outputs, and review execution results so approval is withheld. Git
collections over the 10000-entry metadata bound are truncated, paths longer
than 4096 bytes or with invalid statuses are omitted, and every omission is
recorded as a limitation rather than failing review. A rule applies when any
changed file matches one of its `paths` (and not `excludePaths`). For renames,
both the destination and old path are matched, so moving a file into or out of
a sensitive directory triggers that directory's rules. Any Git-reported copy
entry carrying an old path is matched the same way, but Git collection
currently requests rename detection only (`-M`), not copy detection (`-C` or
`--find-copies-harder`); a copied file without a Git-reported source path is
treated as an addition. Deletions match the deleted path. Path rules apply to
local Git changes (`--changes`, `--staged`, `--base`) and PR review in both
the CLI and GitHub Actions; non-Git material reviews have no structured
changed paths, so no path rules match.

Applicable rules are added to the trusted prompt as
`## Scope-Specific Review Rules` before the fixed canonical structured output
contract, containing only validated rule ids and operator instructions.
Untrusted target paths are used only for matching and are never interpolated
into trusted instructions. Rule text is review guidance only: it cannot change
the `minao-review` structured output schema, finding-location validation
against the collected changed files and diff scope, or trusted profile result
gates such as `blockingSeverity` and `incompleteReview`. The final verdict,
canonical Markdown, and machine result are always produced from the validated
structured result and trusted policy. CLI `--dry-run` identifies applicable
rule ids only in its safe preview (`path_rules` in JSON; an Applicable Path
Rules section in Markdown) without exposing rule instructions or per-hit
matched paths. `config show` similarly reports rule metadata and instruction
byte counts only. GitHub Actions resolves the same rules during
`prepare`/`execute`/`resume` from identical bounded changed-path metadata
through the shared matcher, reports metadata omission/truncation limitations
in prepare results and review context, and includes applicable rules in the
Claude composite action prompt; the PR checkout's `.minao/config.json` is never
read in CI, so only the separate `--policy-root` config can define repository
rules. Local runs require explicit `MINAO_TRUST_PROJECT_CONFIG=true` or a
separate `MINAO_TRUSTED_ROOT`, exactly like profiles and project instructions.

Rules are policy text only: they cannot declare shell commands, hooks,
permissions, providers, endpoints, binaries, credentials, or executable
extensions. Rule instructions are never sourced from PR titles, diffs,
filenames, or other untrusted target content.

### Publication approval policy (version 2)

Trusted version 2 configuration may explicitly allow approved review
publication. The default is advisory:

```json
{
  "version": 2,
  "publication": {
    "approval": "approve"
  }
}
```

- `approval`: `""` or `"advisory"` (default) publishes pass verdicts as
  non-blocking `COMMENT` reviews; `"approve"` is required before Minao may post
  `APPROVE`. Any other value and unknown fields are rejected.
- `publication` requires config version 2, merges by whole trusted layer with
  `{}` resetting to `advisory`, and is ignored in untrusted project config just
  like profiles and permissions. CI reads it only from its separate trusted
  policy root and snapshots the effective policy into checksummed phase state.
- Operator `workflow_dispatch` may explicitly select `approval_policy`
  (`advisory` or `approve`); PR comments and other event payloads cannot widen
  the trusted policy. The CLI equivalent is `--approval-policy`.
- Even with `approve`, only a completed normalized `Approved()` result with no
  findings, limitations, or missing attempts can submit `APPROVE`. A successful
  pinned `APPROVE` may retire only earlier `CHANGES_REQUESTED` reviews that are
  both authored by the automated bot and explicitly marked Minao-owned; other
  workflows sharing `github-actions[bot]`, human reviews, and unmarked reviews
  are never dismissed. `COMMENT`, fallback, stale heads, incomplete evidence,
  and listing/context failures never clear prior blockers.

### Input privacy and trusted exclusions (version 2)

Trusted version 2 configuration may narrow collected review material and choose
whether local working-tree collection includes untracked files:

```json
{
  "version": 2,
  "exclusions": ["docs/private/**", "*.generated.md"],
  "includeUntracked": false
}
```

- `exclusions` is a list of gitignore-like glob patterns (up to 256 entries,
  each up to 512 characters, no control characters or NUL). Patterns support
  comments only in `.minaoignore`; brace/extglob/negation widening is not
  supported, and leading `!` lines are ignored so exclusions can only narrow.
  Invalid patterns fail configuration loading.
- A trusted `.minaoignore` file may live at the trusted configuration root
  (`<TrustedRoot>/.minaoignore` in CI or `MINAO_TRUSTED_ROOT`, or the project
  root only when `MINAO_TRUST_PROJECT_CONFIG=true` locally), plus
  `<TrustedRoot>/.minao/.minaoignore`. It must be a regular UTF-8 file without
  NUL bytes or symlinks, at most 128 KiB. Untrusted repository `.minaoignore`
  files are never read as policy, and repository `.gitignore` negation cannot
  override built-in sensitive-path filtering or trusted exclusions.
- `includeUntracked` defaults to `true` and controls whether `--changes`
  collects untracked files. Higher-precedence trusted layers override lower
  ones; the explicit `--include-untracked`/`--no-untracked` flags override
  configuration.
- `--exclude <glob>` adds explicit trusted CLI exclusions on top of trusted
  config and `.minaoignore` patterns for every input mode.

The same built-in path and content filtering applies to every input source
(including renames and deleted diff lines); see
[inputs](inputs.md#input-privacy-and-filtering). Skipped paths and redacted
content are reported as secret-free limitations. Filtered material preserves
line and diff structure for structured location validation, and privacy
limitations participate in the final verdict gates: they withhold `pass`,
downgrading it to `comment`, or reject an incomplete review when
`incompleteReview` is `"fail"`.


### Profile opt-in and compatibility

Profiles are opt-in: defining `profiles` in a version 2 document is validated
whenever the document is loaded (an invalid unselected profile fails
configuration loading), but a profile has no effect on a run until a layer
selects one with top-level `profile` or the CLI uses `--profile <name>`.
Without a selected profile, the current embedded defaults, top-level
provider/model selection, and fallback behavior apply unchanged. Selecting an
unknown profile fails validation before backend execution. Profile `focus`,
`criteria`, and limits are applied only from the selected resolved profile;
unsafe or untrusted configuration cannot define profiles because untrusted
project config is ignored entirely and CI reads only its separate policy root.

Compatibility policy: version 1 documents retain their original fields and
semantics; version 2 adds profiles (including the trusted `blockingSeverity`
and `incompleteReview` result gates), review shell permissions, path-specific
review rules, input privacy and exclusions, and publication approval policy.
Both versions are parsed strictly, reject unknown fields and unsupported
versions, and are documented by
`schemas/config.schema.json`. Additive configuration fields may appear in a
compatible way, while breaking changes require explicit versioning and
documentation.

`providers.json` (personal only, schema version 1 or 2) accepts `providers`
and `aliases` only. Unknown fields and unsupported versions are errors.
Configuration files are bounded to 1 MiB and parsed strictly.

### Model options (OpenRouter-compatible)

`ModelOptions` maps a full model selector (or bare model ID) to per-provider
overrides. In `config.json` the field is `modelOptions`; the CLI can parse the
explicit `MINAO_MODEL_OPTIONS` JSON string with `ParseModelOptions`. This field
is the current backend-specific compatibility shape consumed by the OpenCode
harness/backend (including its built-in OpenRouter-compatible providers); other
backends such as `http`, `codex`, and `claude` do not consume it. It is not a
portable guarantee that every backend honors arbitrary provider options.

- A value with none of `settings`, `headers`, or `body` is shorthand request
  `body` (legacy behavior).
- A value with any of those keys is structured and may contain only those
  keys; each must be a JSON object. Header values must be strings.
- Sensitive headers (`Authorization`, `Cookie`, `x-api-key`, etc.) are rejected
  so credentials stay in environment variables.
- `LookupModelOptions(options, provider, model)` returns the OpenCode provider
  ID, base model ID (any `#variant` suffix stripped), and matching config. It
  checks the full selector, base selector, and bare model ID, then picks the
  exact provider key or the sole provider key when unambiguous.

## Selection and candidate usability

`ResolveProvider(ctx, registry, input, discovery)` ports the legacy resolver:

- `ExplicitProvider`/`ExplicitModel` produce source `explicit`.
- `RepoProvider`/`RepoModel` (repository/config variables) produce source
  `repo_var`.
- Explicit/config selections never fall back. A missing provider is inferred
  with `InferProviderForModel`: exact default-model match, then
  `provider/model` namespace (including aliases), then `defaultProvider`.
- With neither set, the fallback list is walked in order. Each attempt is
  validated and checked through injected `Discovery`; failures are recorded as
  secret-free attempts. Exhaustion returns `*NoUsableProviderError`.
- `NextProvider(ctx, registry, excludes, discovery, opts)` returns the first
  usable fallback entry whose `provider:model` key is not excluded, and never
  offers manual-only Anthropic.

`CheckCandidateUsability` is data-driven from the provider entry:

1. `candidateEnvVars`: a non-empty env variable name satisfies usability
   immediately.
2. `probeEnvVar` + `authProbe`: if present, injected discovery runs the
   declarative zero-token check (`balance` or `http_status`). A failed probe
   fails that candidate immediately.
3. `profileAuthKey` in `profileAuthPath`: OpenCode `auth.json` entry lookup,
   disabled when `CheckOptions.FreshOpenCode` or
   `CheckOptions.DisableProfileAuth` is set. `profileAuthFirst` moves this ahead
   of env/probe checks (used by `deepseek`).
4. `profilePresenceFallback` and `profilePaths`: legacy Anthropic profile path
   presence fallback, disabled by `DisableProfileAuth` only.

`OSDiscovery` implements environment lookup, home/path checks, secret-free
`auth.json` key checks, and bounded stdlib HTTP probes (`DEEPSEEK_API_BASE_URL`,
`ANTHROPIC_API_BASE_URL`, `DEEPSEEK_API_KEY`, `ANTHROPIC_API_KEY`). It never
logs or returns credential values. Tests inject fake discovery and never call
live endpoints. Zero `CheckOptions` matches legacy behavior (profiles allowed,
no forced fresh-OpenCode isolation).

## Generic pinned skills

`assets/skills.json` pins only generic review skills:
`pr-review-toolkit`, `code-review-and-quality`, `security-review`, and
`gha-security-review`. Each entry pins an `owner/repo`, a 40- or 64-character lowercase
commit SHA, a relative path, and an entrypoint. Validation rejects mutable
refs, absolute paths, parent traversal, and duplicate names. Expo/React Native
specific pins stay in the source repository and are not embedded here.

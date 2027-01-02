# Support Vercel Token Pass and AI Gateway through OpenCode

Index: Accepted | Add Vercel providers using OpenCode's first-party vercel provider | internal/provider, internal/backend/opencode, vercel, token-pass, ai-gateway, credentials

## Context

Vercel AI Gateway exposes an OpenAI-compatible HTTP endpoint and OpenCode ships
a first-party `vercel` provider that already understands its model catalog,
authentication, and coding-agent surface. Vercel Token Pass is a subscription
on AI Gateway for featured open-weight models; it uses the same provider and
endpoint, but can be scoped to a Token Pass-only API key.

Minao already dispatches built-in providers through the OpenCode harness and
seeds only declared environment credentials into OpenCode's isolated auth
store. Adding a separate HTTP adapter would duplicate gateway routing and still
need model-prefix translation for the OpenCode model convention.

## Decision

Add two built-in OpenCode-harness providers in `internal/provider/assets/providers.json`:
`vercel` for AI Gateway and `vercel-token-pass` for Token Pass, both defaulting
to DeepSeek V4.1 Flash through OpenCode's `vercel` namespace. Map their declared
credential names into OpenCode's `vercel` auth entry, preferring a Token Pass
key over an AI Gateway API key over OIDC or access-token credentials. Translate
`vercel-token-pass/...` model selectors to OpenCode's `vercel/...` selector at
the OpenCode CLI boundary so provider ownership checks stay consistent with
other built-in providers. Expose `vercel-ai-gateway`, `ai-gateway`, and
`token-pass` aliases and matching review labels.

## Alternatives

A dedicated Vercel HTTP backend could call `/v1/chat/completions` directly, but
it would add another protocol implementation, duplicate the existing OpenAI
backend, and bypass OpenCode's first-party gateway integration. One combined
provider would hide the separate Token Pass scoped-key and model-routing use
case, while separate provider IDs preserve explicit selection and fallback order.

## Consequences

Users need the existing OpenCode CLI and a Vercel AI Gateway or Token Pass
credential; no new backend binary or network dependency is added. Stored
OpenCode `vercel` credentials can authenticate either provider when explicitly
enabled, and credential values remain environment-only and redacted. Revisit
this choice if OpenCode removes its first-party `vercel` provider or Vercel
Token Pass gains a distinct API surface.

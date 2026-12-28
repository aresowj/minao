# OpenAI-compatible HTTP backend (`internal/backend/openai`)

This is an opt-in, read-only backend for a direct OpenAI-compatible
`POST <baseURL>/chat/completions` call. It uses only `net/http` and the
standard library. It never runs a shell, starts a tool, installs anything,
reads Git repositories, or performs fixes. A composition root must explicitly
construct it and pass trusted configuration.

## Configuration

`openai.New(openai.Config)` validates configuration synchronously and performs
no network I/O. The backend implements `review.Backend`.

| Field | Meaning |
| --- | --- |
| `BaseURL` | Trusted API base URL. `https` is required for remote hosts. Plain `http` is accepted only for loopback hosts (`localhost`, `127.0.0.0/8`, `::1`). Credentials, query strings, fragments, dot path segments, and non-HTTP(S) schemes are rejected. The endpoint is `<BaseURL trimmed of trailing slash>/chat/completions`. |
| `Model` | Explicit model name used in every request. It is never discovered from `/models` or inferred from a repository. The execution request model must match it exactly or be provider-qualified (`provider/model`). |
| `APIKeyEnv` | Optional environment variable **name**. When set, the value is read at execution time and sent as `Authorization: Bearer <value>`. Missing, blank, or control-character credentials fail before any network call. |
| `ID` | Optional stable backend ID for attempts and progress events; defaults to `"http"`. |
| `MaxInputBytes` | Maximum encoded JSON request body; default 8 MiB. |
| `MaxResponseBytes` | Maximum response body read; default 2 MiB. |
| `MaxTimeoutSeconds` | Maximum and default request timeout; default 120 seconds. A request timeout is clamped to this bound. |
| `MaxImageBytes` | Maximum bytes read from one attachment; default 5 MiB. |
| `MaxAttachments` | Maximum number of image attachments; default 16. |
| `HTTPClient` | Optional `*http.Client` (for custom transports/tests). It is cloned; `Timeout`, `Jar`, and `CheckRedirect` are replaced with safe values. |

Negative limits and invalid environment-variable names are rejected as
`review.ClassInvalidRequest`.

## Request payload

The backend sends one non-streaming (`stream: false`) chat completion:

- A `system` message contains a fixed trusted read-only review guardrail plus
  `ExecutionRequest.Instructions`. Target material is never placed there.
- A `user` message contains content parts:
  - One text part per `ReviewContext.Text` block, with a sanitized label and
    explicit begin/end delimiters around the untrusted text.
  - A text part with immutable Git context (`base_sha`, `head_sha`, and
    optional `merge_base`) when `ReviewContext.Git` is present.
  - A text part with collection limitations when present.
  - For each attachment, a short label text part followed by an `image_url`
    part whose URL is `data:<media-type>;base64,<bytes>`. Attachment bytes are
    read from the explicit path and preserved verbatim.
- The local `ReviewContext.Workspace` path is not sent.
- No `tools`, `tool_choice`, `functions`, or function-call fields are sent.

Supported image media types are `image/png`, `image/jpeg`, and `image/webp`.
Other types fail with `ErrUnsupportedMedia` (`review.ClassUnsupported`).
Oversized requests, attachments, or attachment counts fail with
`ErrInputTooLarge` (`review.ClassInvalidRequest`).

## Response handling and result

A successful response must be valid JSON, contain a choice with an assistant
message, and end with `finish_reason: "stop"`. Message content may be a string
or an array of `text`/`output_text` parts. Empty content, missing choices,
missing or unknown finish reasons, malformed JSON, oversized bodies, and tool
or function calls are rejected. A `length` finish reason returns
`ErrTruncated`; `content_filter` or a refusal returns `ErrContentFiltered`.

On success, `Execute` returns:

```go
review.ExecutionResult{
    Status:   review.StatusCompleted,
    Verdict:  review.VerdictComment, // conservative; never an automatic pass
    Markdown: assistantText,
}
```

The Markdown is raw assistant output kept distinct from machine status. The
trusted prompt requests the canonical fenced `minao-review` JSON envelope, and
the engine parses and validates it centrally into structured fields and
generated Markdown. The backend never returns `pass`; malformed, legacy, or
inconsistent output cannot approve.

## Redirects, limits, and cancellation

Redirects are allowed only within the exact same origin (scheme, hostname, and
effective port) and up to five hops. Cross-host, cross-port, scheme-downgrade,
and credential-bearing redirects are rejected with `ErrUnsafeRedirect`, so
`Authorization` is never forwarded to another host. Responses and error bodies
are bounded; per-request timeout uses `context.WithTimeout` and cancellation
propagates through the HTTP request.

## Authentication and error classification

Errors wrap `review.Error` (preserving `review.ErrorClassOf`) and an
`*openai.Error` with `Kind`, sanitized `Message`, `StatusCode`, `Code`,
`ErrorType`, and `RetryAfter`. Response messages and identifiers are bounded,
single-line, and have the active credential replaced with `[REDACTED]`.
Request prompts, image bytes, and credentials are never placed in errors or
progress events.

Use `errors.Is` with these sentinels:

| Sentinel | Kind | Review class | Typical cause |
| --- | --- | --- | --- |
| `ErrAuthentication` | `authentication` | `unavailable` | HTTP 401 |
| `ErrForbidden` | `forbidden` | `unavailable` | HTTP 403 |
| `ErrQuota` | `quota` | `unavailable` | HTTP 402, or 403/429 with quota/billing/credit code or type |
| `ErrRateLimit` | `rate_limit` | `unavailable` | HTTP 429 without quota signal; `Retry-After` is parsed when present |
| `ErrTimeout` | `timeout` | `timeout` | Context deadline, HTTP 408/504, or transport timeout |
| `ErrCanceled` | `canceled` | `canceled` | Caller cancellation |
| `ErrTransport` | `transport` | `unavailable` | Connection/transport failure |
| `ErrUnsafeRedirect` | `unsafe_redirect` | `unavailable` | Blocked redirect or redirect loop |
| `ErrHTTPStatus` | `http_status` | `unavailable` | Other non-2xx HTTP status |
| `ErrBadRequest` | `bad_request` | `invalid_request` | HTTP 400/422 or unreadable/invalid attachment |
| `ErrInputTooLarge` | `input_too_large` | `invalid_request` | HTTP 413 or local size/count limit |
| `ErrUnsupportedMedia` | `unsupported_media` | `unsupported` | HTTP 415 or non-PNG/JPEG/WebP media |
| `ErrResponse` | `response` | `incomplete` | Malformed/empty/unknown response |
| `ErrTruncated` | `truncated` | `incomplete` | `finish_reason: "length"` |
| `ErrResponseTooLarge` | `response_too_large` | `incomplete` | Response body exceeds `MaxResponseBytes` |
| `ErrContentFiltered` | `content_filtered` | `incomplete` | `content_filter` finish reason or refusal |
| `ErrUnsupportedResponse` | `unsupported_response` | `unsupported` | Tool/function call response |
| `ErrMissingCredential` | `missing_credential` | `unavailable` | `APIKeyEnv` is configured but missing/invalid |

`Doctor(ctx, model)` validates local configuration and credential presence
only; it never contacts the endpoint.

## Capabilities

`Capabilities()` reports read-only `true`, network access `true`, the
configured input/timeout bounds, and media types `image/png`,
`image/jpeg`, and `image/webp`. There is no shell, tool, repository, or fix
capability.

# Make saved credentials explicit in local commands

Index: Accepted | Require --use-profile-auth for local saved credentials | internal/cli, internal/backend/opencode, doctor, profile auth, credential discovery

## Context

Doctor could report a saved OpenCode credential as available even when the isolated review process did not receive it.

## Decision

Local review and doctor use saved credentials only with `--use-profile-auth`. When allowed, OpenCode imports only the selected provider entry into its isolated store and registers its string secrets for redaction. Environment keys take priority. Fresh OpenCode runs skip the import.

## Alternatives

Reusing the entire user profile would grant the child access to unrelated credentials. Disabling profile discovery entirely would prevent users from opting in.

## Consequences

Local callers that relied on `MINAO_ALLOW_PROFILE_AUTH` must pass the flag. CI retains its existing setting. See the [CLI reference](../../cli.md).

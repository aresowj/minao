# freshayes

Independent reviews from AI and humans.

FreshAyes is a private, standalone reviewer. The v0.1.0 foundation is in
development: this repository currently provides the Go module, replaceable
brand/path constants, and the shared review contracts.

## Development

Requires Go 1.27 or newer.

```bash
go build ./...
go vet ./...
go test ./...
```

Shared contracts live in `internal/review`; user-facing brand and default
location segments live in `internal/brand`. CI runs formatting, vet, compile,
and tests on Linux, macOS, and Windows, plus race-enabled tests on Linux.

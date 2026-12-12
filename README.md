# Boba

**Your LLM. Your Tools. Your Runtime.**

Boba is a Go-powered, provider-independent AI agent runtime and extensible
developer-agent platform. The current implementation is the Phase 0 CLI
foundation. Model calls, agent execution, tools, sessions, and integrations
will arrive in later phases.

Read the [product documentation](boba-docs/README.md),
[architecture](boba-docs/ARCHITECTURE.md),
[implementation plan](boba-docs/IMPLEMENTATION_PLAN.md), and
[contributor instructions](AGENTS.md).

## Build and run

Run these commands from this directory using Go 1.27.3 or newer. Git is
managed manually; no Git initialization or remote setup is required to build.
No API key, Node.js, Python, Docker, SQLite, or external server is needed.

```powershell
go mod download
go run ./cmd/boba --help
go run ./cmd/boba version
go build -o dist/boba.exe ./cmd/boba
.\dist\boba.exe --help
.\dist\boba.exe version
```

On Unix, build with `go build -o dist/boba ./cmd/boba` and run `./dist/boba`.
`version` prints `boba dev`: this foundation is an unreleased development build.
The root command with no arguments displays help. Unknown commands, invalid
flags, unexpected arguments, and invalid configuration return a nonzero exit
status with an error on stderr. No future feature commands are registered.

## Configuration and logging

Phase 0 supports only `logging.level`: `debug`, `info`, `warn`, or `error`
(case-insensitive), defaulting to `info`. YAML is the v1 configuration format.
Configuration is loaded only for executable application commands, currently
`version`. Help never requires a valid config file or environment.

Precedence, highest first:

1. A nonempty `--log-level` flag.
2. A nonempty `BOBA_LOG_LEVEL` environment variable.
3. An explicitly selected `--config` YAML file.
4. Safe built-in defaults.

```powershell
go run ./cmd/boba --config configs/boba.example.yaml version
$env:BOBA_LOG_LEVEL = "warn"
go run ./cmd/boba version --log-level debug
Remove-Item Env:BOBA_LOG_LEVEL
```

There is no implicit file discovery or environment expansion within YAML.
Empty files use defaults; unknown fields, malformed YAML, duplicate fields,
multiple documents, and unsupported log levels are rejected. Diagnostics omit
configuration values. Credentials are neither configured nor read in Phase 0.
Do not store secrets in YAML or source control.

Logs use `log/slog` JSON on stderr, with command output on stdout. The version
command emits a debug event when requested; default invocations stay quiet.
The application owns its logger without replacing the global default.

## Development checks

These commands work directly in PowerShell; Make is not required:

```powershell
gofmt -w .
go test ./...
go vet ./...
go build ./...
```

`go build ./...` verifies all packages; use the explicit `-o` build above for
a runnable binary. For coverage, use `go test -cover ./...`. Run
`go test -race ./...` where CGO and a compatible C compiler are configured;
the normal build and tests do not require CGO. Tests use temporary files and
injected environment lookups, with no API keys or live provider requests.

## Current structure and decisions

- `cmd/boba`: process lifecycle, Cobra parsing, and output.
- `internal/app`: explicit dependency construction and application behavior.
- `internal/config`: YAML loading, environment overrides, defaults, validation.
- `configs/boba.example.yaml`: the supported Phase 0 configuration.
- `boba-docs`: the complete product specification and phased roadmap.

Only implemented packages exist. The module path is temporarily `boba` because
no canonical hosting path has been supplied. Before publishing a Go module,
choose its canonical path and update `go.mod` and internal imports together.
The existing `boba-docs/` directory is preserved rather than moving its files.

Direct dependencies are pinned: Cobra `v1.10.2` (Apache-2.0) for CLI parsing
and the YAML organization's `go.yaml.in/yaml/v3 v3.0.6` (MIT and Apache-2.0
notices; see upstream LICENSE) for strict YAML decoding. Cobra brings pflag
`v1.0.9` and mousetrap `v1.1.0` indirectly. No other runtime libraries are
introduced. Versions were verified with `go list -m` before adoption.

## Next: Phase 1

Define provider-neutral message/request/response types and a small provider
interface. Implement one OpenAI-compatible HTTP adapter with configured endpoint,
model, and API-key environment-variable name. Add request deadlines,
cancellation, normalized errors, and tests using a fake provider and `httptest`.
Verify an actual configured provider response, actionable missing-credential
errors, and absence of secrets in logs before marking Phase 1 complete.
Do not add the agent/tool loop until Phase 2.

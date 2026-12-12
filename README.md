# Boba

**Your LLM. Your Tools. Your Runtime.Boba Harness :)**

## About Boba

Boba is an open-source, provider-independent AI agent harness built in Go.
It aims to connect language models to useful tools while keeping
execution, permissions, and context under the runtime's control.

Today, Boba lets you send one message to a configured OpenAI-compatible model
and read its response from the terminal.

## Core design

- **Provider independence:** application services use a small model interface;
  provider-specific HTTP and JSON types stay inside adapters.
- **Controlled execution:** the broader design puts tool validation and
  authorization in Boba, rather than letting models execute actions directly.
- **Modular architecture:** one Go executable with explicit dependencies.
- **Security:** credentials come from a named environment variable; requests have
  deadlines, responses have size limits, and diagnostics omit sensitive payloads.

## Capabilities

Available now: single-message model requests, help and version commands, strict
YAML configuration, structured logging, cancellation, and normalized errors.

The runtime can coordinate validated tool calls when tools are registered.
The CLI ships with an empty registry, so normal use sends your message and
prints the model's answer. Developer tools, sessions, MCP connections, plugins,
interactive mode, streaming, and automatic retries are outside current CLI usage.

## Getting started

Requires Go 1.27.3 or newer and access to an OpenAI-compatible chat-completions
endpoint. No Node.js, Python, Docker, database, or provider SDK is required.

From the repository root in PowerShell:

```powershell
go mod download
go build -o dist/boba.exe ./cmd/boba
.\dist\boba.exe --help
.\dist\boba.exe version
```

On Unix, build with `go build -o dist/boba ./cmd/boba` and run `./dist/boba`.
The development version prints `boba dev`.

## Configuration

Pass a YAML file explicitly with `--config`; Boba does not discover files
automatically. Start with [configs/boba.example.yaml](configs/boba.example.yaml):

```yaml
logging:
  level: info
llm:
  provider: openai-compatible
  base_url: https://api.groq.com/openai/v1
  model: your-model-name
  api_key_env: GROQ_API_KEY
  timeout: 60s
```

Select a model offered by your endpoint. `base_url` is the API base, usually
ending in `/v1`; Boba appends `/chat/completions` once. URLs must use HTTP or
HTTPS and cannot contain embedded credentials, query strings, or fragments.
Use HTTPS for hosted providers and HTTP only for trusted local development.

`api_key_env` is the name of the variable containing the key, never the key
itself. `timeout` is a positive Go duration and defaults to `60s` when omitted.
The provider, URL, model, and environment-variable name have no defaults.

The `llm` section is optional for help and version. `run` requires a valid
section and a nonempty API key. Version validates supplied configuration but
does not read the key; help skips configuration loading entirely.

Logging levels are `debug`, `info`, `warn`, and `error`, case-insensitive.
Precedence is a nonempty `--log-level` flag, then `BOBA_LOG_LEVEL`, then YAML,
then `info`. No other configuration environment overrides are supported.
YAML does not expand environment variables. Unknown fields, duplicate fields,
invalid value types, and multiple YAML documents are rejected.

## Usage

Set the key for your terminal session and run a message:

```powershell
$env:GROQ_API_KEY = "YOUR_API_KEY"
.\dist\boba.exe --config configs/boba.example.yaml run "Explain how Go interfaces work"
.\dist\boba.exe run --help
```

Replace the placeholder key locally; do not store it in a script or commit it.
The `run` command accepts exactly one nonempty message. Only the assistant's
text goes to stdout. Logs and errors go to stderr; failures exit nonzero.
Use `--log-level debug` to include request duration and success/failure logs.
The run deadline is two minutes, with each model request additionally subject
to the configured timeout. Provider response bodies larger than 4 MiB are rejected.

## Project documentation

- [Product overview](boba-docs/README.md) and [requirements](boba-docs/PRD.md)
- [Architecture](boba-docs/ARCHITECTURE.md) and [folder structure](boba-docs/FOLDER_STRUCTURE.md)
- [Technology stack](boba-docs/TECH_STACK.md) and [implementation details](boba-docs/IMPLEMENTATION_DETAILS.md)
- [Delivery roadmap](boba-docs/IMPLEMENTATION_PLAN.md) and [local setup](boba-docs/SETUP.md)
- [Tools catalog](boba-docs/TOOLS_CATALOG.md) and [plugin design](boba-docs/PLUGIN_SYSTEM.md)

## Development

```powershell
gofmt -w .
gofmt -l .
go test ./...
go vet ./...
go build ./...
go mod verify
```

Tests use fake providers and local HTTP servers, with no live credentials.
Run `go test -race ./...` where CGO and a compatible C compiler are configured;
normal builds and tests do not require CGO.

Packages: `cmd/boba` handles the CLI; `internal/app` constructs dependencies
and invokes the bounded loop in `internal/agent`; `internal/tools` registers
and validates tool calls; `internal/config` loads settings; `internal/llm`
defines shared contracts; its `adapters/openai_compatible` package handles HTTP.
The local module path is `boba`; choose a canonical module path before publishing
it for import by other Go projects.

## Security

Never put API keys in YAML, command flags, logs, or source control. Boba reads
only the configured credential variable when constructing a model client.
It does not log prompts, response text, authorization headers, or raw provider
error bodies. Returned HTTP/transport errors use safe categories and preserve
error identity. Redirects are refused to keep credentials at the configured
endpoint. Configure only endpoints you trust: running a message sends its text
and API key to that endpoint. Review model output before acting on it.

# Boba

**Your LLM. Your Tools. Your Runtime.Boba Harness :)**

## About Boba

Boba is an open-source, provider-independent AI agent harness built in Go.
It aims to connect language models to useful tools while keeping
execution, permissions, and context under the runtime's control.

Send a message to a configured OpenAI-compatible model from your terminal.
Boba can save completed turns into named local sessions and resume them later.
Boba can evaluate arithmetic and, when enabled, inspect a local workspace
and report read-only Git information.

## Core design

- **Provider independence:** application services use a small model interface;
  provider-specific HTTP and JSON types stay inside adapters.
- **Controlled execution:** the broader design puts tool validation and
  authorization in Boba, rather than letting models execute actions directly.
- **Modular architecture:** one Go executable with explicit dependencies.
- **Security:** model API keys come from named environment variables. GitHub
  credentials use Windows Credential Manager. Requests have deadlines,
  responses have size limits, and diagnostics omit sensitive payloads.

## Capabilities

Available now: single-message model requests, help and version commands, strict
YAML configuration, structured logging, cancellation, and normalized errors.

The calculator supports decimals, parentheses, and basic arithmetic. Optional
workspace tools list directories, read UTF-8 files, report metadata, and search
by filename or literal text. Optional Git tools show status, recent commits,
staged or unstaged diffs, and local branches. The model decides when to request
a tool. Boba validates and authorizes each call before execution.

## Getting started

Requires Go 1.27.3 or newer and access to an OpenAI-compatible chat-completions
endpoint. No Node.js, Python, Docker, separate database server, or provider
SDK is required.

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
  provider: groq
  base_url: https://api.groq.com/openai/v1
  model: your-model-name
  api_key_env: GROQ_API_KEY
  timeout: 60s
```

Existing Groq configurations can keep `provider: openai-compatible`. To use
OpenRouter, replace the `llm` block with this configuration.

```yaml
llm:
  provider: openrouter
  base_url: https://openrouter.ai/api/v1
  model: YOUR_MODEL_SLUG
  api_key_env: OPENROUTER_API_KEY
  timeout: 60s
```

Add `OPENROUTER_API_KEY=YOUR_API_KEY` to your local `.env` and replace the
placeholder there. The same OpenRouter key can authenticate requests to
different models. Choose a model that supports tool calling if you want Boba
to use workspace tools. Models that require provider-specific reasoning state
to continue after a tool call may be incompatible.

Select a model offered by your endpoint. `base_url` is the API base, usually
ending in `/v1`; Boba appends `/chat/completions` once. URLs must use HTTP or
HTTPS and cannot contain embedded credentials, query strings, or fragments.
Use HTTPS for hosted providers and HTTP only for trusted local development.

`api_key_env` is the name of the variable containing the key, never the key
itself. `timeout` is a positive Go duration and defaults to `60s` when omitted.
The provider, URL, model, and environment-variable name have no defaults.

### Agent and provider profiles

Existing `llm` configurations work unchanged. To share a provider connection
across agent profiles, add named entries under `provider_profiles` using the
same fields as `llm`. The top-level `llm` block is the reserved `default`
profile. An agent uses `default` unless it selects a named `provider_profile`.
A named orchestrator profile can be used without a top-level `llm` block.

Use `agents.orchestrator` to configure the main agent for both `run` and
`tui`. Its optional `model` overrides the profile's model. A
`system_prompt` adds to Boba's coding instructions when coding mode is active.
`max_provider_requests` accepts 1–12 requests per run. Omit it for the existing
defaults of 8 requests, or 12 in coding mode.

An optional child `description` tells MOM the child's specialty. Keep it
to one line of public capability information. The private system prompt
stays with the child. An omitted orchestrator `allowed_tools` list preserves the existing
permissions. An explicit `[]` disables its tools. A list of exact tool names
can only narrow access. Workspace settings, permission denials and approval
requirements still apply. Each entry in `agents.children` requires an explicit
`allowed_tools` list, which can be empty. The application can run a
configured child in isolation through its Go runtime API.

To let the main agent delegate, set `agents.dispatch: {}` and grant the
exact `spawn_subagent` tool in `permissions.tools` using `require_approval`
or `allow`. Include it in the orchestrator's `allowed_tools` if that list
is present. Child agents never receive the delegation tool.

A spawn call accepts `agent_id`, `task`, and optional `context`, or a
`tasks` array of assignments for parallel work. Results appear in input
order with a status for each assignment. Task and reference limits are
8 KiB and 16 KiB per assignment, subject to the existing tool argument cap.
When approval is required, Boba shows the destination model and the task
and reference it will send. A transfer that cannot be displayed safely and
in full is blocked. Shorten or split a long assignment to review it.

Dispatch defaults to three concurrent children per run service and five
admitted children per main turn. Set `agents.dispatch.max_concurrent_children`
and `agents.dispatch.max_children_per_run` to lower those limits. Each main
turn also shares a limit of 24 provider-interface requests and 32 tool
attempts across all its children. Each child retains its own limits, and
the first limit reached takes effect. A resumed main turn keeps its
remaining dispatch budget. HTTP retries inside an adapter count as part
of the original provider call.

The main turn's cancellation and deadline apply to all its children. A
child failure leaves its siblings running. Concurrent children share the
workspace, so edits to the same files can conflict.

The TUI displays MOM and child activity when dispatch or agent tracing is
enabled. Set both `radar.events_enabled: true` and
`radar.agent_traces_enabled: true` to save bounded traces in the existing
local Radar event database. A trace records IDs, lifecycle
states, durations, and request and tool counts. It excludes prompts, tool
arguments, tool output, and credentials.

```powershell
boba --config configs/boba.yaml radar trace latest
boba --config configs/boba.yaml radar trace EXECUTION_ID
```

Use an ID from the TUI or trace output to look up a whole turn or one child.
Pass the last event row ID as a second argument to read the next page.
Boba saves trace events when a run segment returns. Availability problems
with the trace store leave the agent result intact.

See the commented profiles in [the example YAML](configs/boba.example.yaml).

The `llm` section is optional for help and version. `run` requires a valid
section and a nonempty API key. Version validates supplied configuration but
does not read the key; help skips configuration loading entirely.

Logging levels are `debug`, `info`, `warn`, and `error`, case-insensitive.
Precedence is a nonempty `--log-level` flag, then a nonempty effective
`BOBA_LOG_LEVEL`, then YAML, then `info`.
YAML does not expand environment variables. Unknown fields, duplicate fields,
invalid value types, and multiple YAML documents are rejected.

The calculator is available without workspace configuration. To enable local
project inspection, add the following to the YAML. Use `.` for a YAML file
at the project root or `..` for one in the project's `configs/` directory.

```yaml
workspace:
  root: .
  filesystem:
    enabled: true
  git:
    enabled: true
```

Both categories default to off. Roots must resolve to existing project
directories below the filesystem or drive root. Git requires a Git executable
on PATH and an ordinary trusted checkout at the workspace root.

### Coding with Boba

With filesystem tools enabled and explicit tool permissions, Boba can create
and edit workspace files and run Go tests and builds through the existing CLI
or TUI. Project commands and replacements ask for per-call approval. See
[Enable the coding tools](docs/CODING_TOOLS.md) for configuration and limits.

### Session storage

Named sessions use an embedded SQLite database. The default is
`boba/state/sessions.db` under your OS user configuration directory.
You can override it with `storage.path` in YAML. Use a private local
`.db` file outside the configured workspace. Relative paths resolve
from the YAML file's directory.

### Context window

Open `/context` in the TUI to see the most recent model request's prompt
usage. The dashboard separates provider-reported totals from estimated
category counts and updates during a turn. Use Esc to close, R to refresh
the view, H for help, and the arrow keys to scroll. The wheel works when
terminal mouse reporting is enabled with `/mouse`.

To show utilization and remaining capacity, set
`llm.context_window_tokens` to the context limit for your selected
model and provider. Otherwise, the limit is shown as **Unknown**.
This value is for display and is separate from the request budget below.

Optionally set an estimated token budget for requests:

```yaml
context:
  token_budget: 8192
  response_token_reserve: 1024
```

Both values must be positive integers, with the reserve below the budget.
Boba subtracts the reserve from the budget, then estimates the cost of the
messages and advertised tools. Before each provider request, it keeps system
messages, the entire current turn, and as many recent complete turns as fit.
If mandatory content is too large, the run ends with an error. The full
session transcript remains available through `sessions show`.

The estimate uses UTF-8 byte lengths and fixed framing costs. Actual provider
token counts may differ. The reserve is headroom for planning and does not
set a provider output limit. Omit the block to send the full history as before.

### Tool permissions

Use exact tool names with `allow`, `deny`, or `require_approval`:

```yaml
permissions:
  default: deny
  tools:
    calculator: allow
    read_file: require_approval
    git_diff: deny
```

An explicit `permissions` section starts from deny, so every omitted tool
is denied. An empty section denies all tools. If you omit the entire section,
a fixed compatibility allowlist preserves the calculator and the eight
existing workspace and Git tools when their categories are enabled. New
tools require a rule. Workspace and Git restrictions still apply.

For `require_approval`, Boba shows the operation on stderr and waits up to
30 seconds, subject to the run deadline. Enter `y` or `yes` to approve that
call. Empty or invalid input, redirected input or stderr, EOF, and timeouts
do not grant approval. Every call needs its own approval. Permission decisions
and approval outcomes appear in structured logs without arguments or previews.

## Usage

For local development, create a UTF-8 file named `.env` in the directory
you run Boba from. Put your key under the name selected by `llm.api_key_env`.
For the example configuration, the file looks like this:

```dotenv
GROQ_API_KEY=YOUR_API_KEY
```

Replace the placeholder in the file, keep `.env` private, and run from the
project directory in a fresh PowerShell terminal:

```powershell
.\dist\boba.exe --config configs/boba.example.yaml run "Explain how Go interfaces work"
.\dist\boba.exe run --help
```

`boba run` and `boba tui` read the current directory's optional `.env`. Process
variables take precedence even when set to an empty value. The last duplicate
key in the file wins. Values are literal, with optional single or double
quotes. Missing files are ignored, and malformed entries report line
numbers without printing their contents. Help and version skip `.env`.
See [local setup](boba-docs/SETUP.md) for the supported syntax.

Running `boba` with no arguments prints command help. From a PowerShell
terminal, start the interactive interface with the `tui` subcommand.

```powershell
.\dist\boba.exe --config configs/boba.example.yaml tui
```

Replace the example path with your own YAML file as needed. Run the command
directly in the terminal with input and output attached. If startup reports
an environment or configuration error, check the current directory's
`.env` and the selected YAML file. If the interface opens with a chat
startup warning, check the `llm` section and the key named by
`llm.api_key_env`.

Press Enter to send and Shift+Enter to add a line. Ctrl+J or Alt+Enter also
insert a newline. Up and Down recall prompts and restore the unsent draft.
Alt+Up and Alt+Down move within multiline input. Ctrl+P and Ctrl+N also recall prompts.
Down restores the unsent draft when you reach the newest position.
Ctrl+R searches previous prompts. Enter loads a match into the editor,
and Esc returns to the draft. Page Up and Page Down scroll the conversation.
Ctrl+End jumps to the latest message.

Use `/permissions` to inspect the effective policy for registered tools.
Approval prompts appear automatically. Use Up/Down to select Allow once or Deny,
Enter to confirm, or Esc to deny. Deny is selected initially. Tool results are
formatted automatically and can be read in the conversation viewport.

Scroll the conversation with the mouse wheel or a two-finger trackpad gesture.
For native text selection, hold Shift while dragging in Windows Terminal, or
Alt while dragging in the VS Code integrated terminal on Windows. Then copy
with your terminal's usual shortcut.
Set `BOBA_TUI_ASCII=1` if your terminal font needs ASCII cup and spinner
glyphs.

Type `/` for command suggestions and use the arrow keys and Enter to select
one. Conversation and prompt history stay in memory until `/clear` or exit.

The `run` command accepts exactly one nonempty message. Only the assistant's
text goes to stdout. Logs and errors go to stderr; failures exit nonzero.
Use `--log-level debug` to include request duration and success/failure logs.
The run deadline is two minutes, with each model request additionally subject
to the configured timeout. Provider response bodies larger than 4 MiB are rejected.

Try `Calculate 245 * 89`, `Find Go files containing TODO`, or
`Show my last five commits`. The calculator uses exact rational arithmetic.
Terminating results print as exact decimals. Repeating results print an exact
fraction and a labeled 18-place approximation.

## Sessions

In the TUI, type `/export` to save the current conversation to
`<workspace>/.boba/exports/`. Completed turns include their prompts, replies,
tool calls, and results. A separate section contains retained TUI activity,
including failed, paused, or interrupted turns, even when no turn completed.
You can also export a snapshot while a turn is running. Exports redact the
configured provider key and recognize common credential formats. Review the
file before sharing it. Boba can only export content retained by the current TUI.

Ordinary `run` commands are ephemeral. Create and resume a named session
explicitly. From PowerShell:

```powershell
.\dist\boba.exe sessions new my-project
.\dist\boba.exe --config configs/boba.example.yaml run --session my-project "Explain how Go interfaces work"
.\dist\boba.exe --config configs/boba.example.yaml run --session my-project "Give me a short example"
.\dist\boba.exe sessions list
.\dist\boba.exe sessions show my-project
.\dist\boba.exe sessions delete my-project --yes
```

Pass the same `--config` to each command when using a custom storage path.
Session management works without a provider credential. Resuming sends
saved conversation history and tool results to the configured model.
The database is plaintext, so avoid saving conversations that contain
secrets. Deleting a session removes its records and does not guarantee
secure erasure. Oversized history produces an error. Start another session
to continue without modifying the saved history.

## GitHub

Open `boba tui` and type `/github connect`. Enter the displayed code on
GitHub, authorize the App, and install it on the repositories you want to
use. Boba includes the public Client ID. The default connection uses GitHub
Device Flow and needs only outbound HTTPS to GitHub.

Use `/github repos` to browse accessible repositories. The stock permission
policy asks for approval when the model calls a GitHub tool.
[GitHub integration guide](docs/GITHUB_INTEGRATION.md)

```powershell
boba --config configs/boba.yaml run "List my accessible GitHub repositories"
```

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
endpoint. Configure only endpoints you trust. Boba sends the prompt and any
requested tool results to that endpoint, so file contents and diffs can disclose
project data. Filesystem tools reject paths outside the workspace, skip links
during traversal, and exclude common sensitive names such as `.env` and `.git`.
Git queries use isolated configuration and bounded output. Enable them only
for a trusted checkout and keep sensitive data outside the workspace.

# Agent skills

Skills give Boba reusable instructions and supporting files for tasks such as
code review and API design. Enable `skills.enabled` in your YAML and place a
package in `<workspace>/.agents/skills/<name>/SKILL.md` or
`~/.agents/skills/<name>/SKILL.md`. MOM can select and load relevant skills
during a normal conversation.

Use `boba --config configs/boba.yaml skills list`, `skills show <name>`, or
`skills validate` to inspect the catalog. See the
[Agent Skills guide](docs/AGENT_SKILLS.md) for permissions, child scopes,
and example packages.

# MCP servers

Connect trusted STDIO or Streamable HTTP servers through Boba's YAML.
Use `boba mcp list` to inspect configuration and `boba mcp tools SERVER`
to discover exact tool names. Grant tools individually before using them
in a conversation. See the [MCP setup guide](docs/MCP.md).

# Custom tools

Boba supports local custom tools through its Go SDK and MCP host. Follow the
[beginner's custom tools guide](docs/CUSTOM_TOOLS.md) to create, build,
register, and use your first tool.

Boba can run explicitly registered local MCP tool servers. Start with
`boba tools create` or see the [Go Tool SDK](toolsdk/README.md) and
[file-inspector example](examples/file-inspector/README.md).

Custom executables run with your OS permissions. Review them before adding
them. Their calls use Boba's existing permission and approval system.

In the TUI, enter `/custom-tool` to create, build, register, test, inspect,
list or remove servers. Use arrow keys and Enter to select and Esc to go back.
Projects in the current directory and projects created during the session
appear in the picker. Choose the manual path option for other locations.
After creating a starter, edit its handler in `tools/example.go`. Press O
on the result screen to open it with the executable named by `VISUAL` or
`EDITOR`, if configured. Registration changes refresh the active tool registry
between agent turns. Explicit permission policies still require exact tool rules.

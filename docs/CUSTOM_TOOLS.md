# Create custom tools for Boba

A custom tool gives Boba a specific capability you write, such as formatting JSON or converting a temperature. A tool receives structured input and returns structured output. The model can request a tool when it needs that capability.

You can develop a tool in its own directory without access to Boba's source. You need the Go SDK module or a local SDK checkout to build the Go example. Boba currently documents the SDK publication path as intended; this guide does not assume the module is publicly available.

## How it works

The Tool SDK is a Go library that turns typed Go functions into tools served over MCP. MCP (Model Context Protocol) is the protocol Boba uses to discover and call tools. Your executable communicates over standard input and output. Boba starts registered executables and discovers their tool descriptions and input schemas. The agent requests a tool through Boba's registry and executor, which checks permissions and asks for approval when required.

```mermaid
flowchart TD
    S[Custom executable using Go Tool SDK] -->|MCP discovery| R[Tool registry]
    A[Boba agent] -->|Tool call| E[Executor]
    R --> E
    E --> P[Permission and approval checks]
    P -->|Authorized call| S
    S -->|MCP result| E
    E -->|Result| A
```

## Before you start

Install Boba, Go 1.27.3 or newer for the generated project, and a text editor. PowerShell examples below use `boba` for the installed executable. Check your installation with

```powershell
boba --help
go version
```

If you run Boba from a checkout instead, replace `boba` with `go run ./cmd/boba` and run it from the repository root. Supply `--config` if your setup needs a configuration file. Running the agent also requires your usual model provider configuration and credentials.

## Create greeting-tool

Start the TUI with `boba tui`. From the repository root you can instead run

```powershell
go run ./cmd/boba --config configs/boba.yaml tui
```

Type `/custom-tool`, select **Create a custom tool project**, and press Enter. Enter `greeting-tool` as the project name, then a new absolute directory path, such as `C:\Users\YourName\boba-tools\greeting-tool`. Create the parent `boba-tools` directory first. Select **Go SDK** and press Enter. The TUI generates the tool name `greeting_tool` and a starter description. Project names use lowercase letters, digits and hyphens, starting with a letter.

The generated project contains

```text
greeting-tool/
  boba-tool.json       # Build settings
  go.mod               # Go module and SDK dependency
  main.go              # Starts the MCP server and registers the tool
  README.md            # Starter instructions
  tools/
    example.go         # Your tool's input, output and handler
  tests/
    example_test.go    # Starter test
```

The CLI's `boba tools create` offers additional prompts for description, tool name and required capability. The starter handler deliberately returns an error until you implement it.

## Understand and implement the handler

Open `tools/example.go` in your editor. Replace it with this complete example.

```go
package tools

import (
    "context"
    "errors"
    "strings"
)

type Input struct {
    Name string `json:"name" jsonschema:"Name of the person to greet"`
}

type Output struct {
    Result string `json:"result"`
}

func Example(ctx context.Context, input Input) (Output, error) {
    if err := ctx.Err(); err != nil {
        return Output{}, err
    }
    name := strings.TrimSpace(input.Name)
    if name == "" {
        return Output{}, errors.New("name is required")
    }
    return Output{Result: "Hello, " + name + "!"}, nil
}
```

`package tools` matches the generated import in `main.go`. `Input` describes the data the tool accepts. The `json:"name"` tag names the JSON field and `jsonschema` describes it for the model. The SDK derives the input schema from the Go type. `Output` describes the result, with `Result` serialized as `result`.

`Example` is the handler registered in `main.go` through `toolsdk.AddTool`. It accepts a context and input and returns an output and an error. The context signals cancellation. Check it before work and pass it to any cancellable operations. `TrimSpace` removes surrounding whitespace. An empty name returns a safe error. The final line builds the greeting.

In the imports, `context` supplies cancellation, `errors` creates the validation error, and `strings` provides whitespace trimming. `Output{}` is an empty result returned when something fails. The second return value is `nil` on success. Go's backtick tags attach metadata to struct fields without changing how the handler accesses them.

For input `{"name":"Alex"}`, the handler returns `{"result":"Hello, Alex!"}`. Keep the handler name and types consistent with `main.go`. Never print to standard output in the server because it carries MCP messages. Use standard error for diagnostics without secrets.

## Set up the SDK

Open PowerShell in your generated directory. Replace the path below with your actual directory.

```powershell
Set-Location 'C:\Users\YourName\boba-tools\greeting-tool'
```

The generated `go.mod` requires `github.com/boba-ai/boba/toolsdk v0.1.0`. The repository's `toolsdk/` is a separate Go module. If that version is published and accessible, run `go mod tidy` to download dependencies. Do not assume it is published in your environment.

For local development with the checkout at `D:\Projects\boba`, use its SDK directly

```powershell
go mod edit '-replace=github.com/boba-ai/boba/toolsdk=D:/Projects/boba/toolsdk'
go mod tidy
```

The replacement must point to the directory containing the SDK's `go.mod`. For a project at `D:\Projects\boba\.boba\greeting-tool`, the equivalent relative replacement is `../../toolsdk`. A `replace` directive is local to your development setup. Remove it when using a published version so independent users can resolve the dependency.

## Test and build

Replace `tests/example_test.go` with a test of the implemented behavior

```go
package tests

import (
    "context"
    "testing"

    "example.com/greeting-tool/tools"
)

func TestGreeting(t *testing.T) {
    got, err := tools.Example(context.Background(), tools.Input{Name: "Alex"})
    if err != nil {
        t.Fatal(err)
    }
    if got.Result != "Hello, Alex!" {
        t.Fatalf("unexpected greeting: %s", got.Result)
    }
    if _, err := tools.Example(context.Background(), tools.Input{}); err == nil {
        t.Fatal("expected an error for an empty name")
    }
}
```

Run `go test ./...` in the project directory. Then build with Boba using **Build a project** in `/custom-tool`, or from a terminal with Boba available

```powershell
boba tools build 'C:\Users\YourName\boba-tools\greeting-tool'
```

Boba reads the output name from `boba-tool.json`. On Windows the example produces `greeting-tool.exe` in the project directory. Boba prints the executable path in the TUI. If compilation fails, check the first Go error, confirm the SDK path and Go version, and rerun `go mod tidy` and `go test ./...` in the project directory.

## Register and inspect

In `/custom-tool`, choose **Register an executable**, select the executable or enter its full path, and enter a unique server identifier such as `greeting_demo`. This name identifies the server in your local Boba registry. It must start with a lowercase letter and contain only lowercase letters, digits and underscores, up to 24 characters, with no double underscores.

The CLI equivalent is

```powershell
boba tools add greeting_demo --command 'C:\Users\YourName\boba-tools\greeting-tool\greeting-tool.exe'
boba tools test greeting_demo
boba tools inspect greeting_demo
```

`test` starts the server and lists discovered tools; it does not test the greeting logic. `inspect` displays tool descriptions and input schemas. Boba prefixes names with `custom_`, the server identifier, and `__`. With the TUI-generated tool name, expect `custom_greeting_demo__greeting_tool`. Use the actual name shown by `inspect` in the following steps. Registration is stored in the user's configuration directory under `boba/custom-tools.json`.

## Permissions and approvals

Custom tools require approval under the stock policy. An explicit `permissions` section defaults to deny for tools without an exact rule. Add the discovered name to the existing configuration, keeping other rules intact

```yaml
permissions:
  default: deny
  tools:
    custom_greeting_demo__greeting_tool: require_approval
```

`require_approval` asks before execution. `allow` permits execution without a prompt. `deny` blocks it. Use exact names and prefer approval for unfamiliar tools. Restart the TUI after editing configuration.

## Invoke the tool

In the TUI, ask “Use my greeting tool to greet Alex.” You can include the exact discovered name if needed. The agent receives available tool definitions, the model selects a tool, and Boba checks its policy. After approval, the MCP host calls the executable. The result goes back to the agent, which uses it to answer. The expected greeting is `Hello, Alex!`; the model's final wording may vary.

## Manage tools in the TUI

Open `/custom-tool` and choose an action.

| Action | Purpose |
| --- | --- |
| Create a custom tool project | Generate a Go starter |
| Build a project | Compile the project executable |
| Register an executable | Add a local server |
| Test a registered server | Check startup and discovery |
| Inspect a registered server | View tool metadata and schema |
| List registered servers | Show registrations |
| Remove a registered server | Remove the registration after confirmation |

Use Up/Down and Enter to select, and Esc to go back. On a project result screen, press O to open the handler in the executable configured by `VISUAL` or `EDITOR`. For example, set `$env:VISUAL = 'code'` if the VS Code command is installed. Removing a registration does not delete the executable. CLI alternatives include `boba tools list` and `boba tools remove greeting_demo`.

## Troubleshooting

| Problem | What to check |
| --- | --- |
| Dependencies cannot be downloaded | Check network access and your Go module proxy settings, then run `go mod tidy` again. |
| SDK module not found | Use a valid local SDK replacement until the required version is published. Check the SDK's `go.mod` path. |
| Build fails | Run `go test ./...` in the project and fix the first compiler error. Check that `main.go` imports your generated module. |
| Executable cannot launch | Check the absolute path and OS compatibility. On Windows register the built `.exe`. |
| Discovery fails | Run `boba tools test greeting_demo`. Confirm the server uses MCP stdio and does not write ordinary text to stdout. Rebuild after edits. |
| Tool is unavailable | Inspect the server, check the exact name and permission rule, then restart the TUI after configuration changes. |
| Permission denied | Add an exact `require_approval` or `allow` rule under `permissions.tools` if you intend to authorize it. |
| Approval required | Review the displayed operation and approve only if you trust it. |
| Path is incorrect | Locate the executable and use its full path. Remove and re-register an outdated entry. |

## More ideas

The same typed handler pattern works for a calculator (`a`, `b` to `sum`), JSON formatter (`text` to `formatted`), text analyzer (`text` to `word_count`), temperature converter (`celsius` to `fahrenheit`), or file inspector (`path` to `summary`). A file inspector should enforce its own allowed paths and size limits.

## Security

An executable runs as a separate process with your OS permissions. It is **not automatically sandboxed**. Review its code and dependencies before registration because registered servers can start during Boba initialization, before an individual tool call is approved. Approval controls tool calls and does not make an untrusted executable safe.

Boba passes explicitly referenced environment variables and limited Windows startup variables. If a server needs a variable, the CLI supports `--env DEST=SOURCE`, where `SOURCE` is the name of an existing process environment variable. Never put secret values in arguments, tool results, errors or descriptions. Tool results may be sent to your model provider. Limit filesystem access and network requests in your own handler.

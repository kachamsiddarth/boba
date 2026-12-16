# Boba Go Tool SDK

The SDK runs typed tools over MCP stdio using the official MCP Go SDK. Use Go
1.27.3 or newer. The API is experimental at v0.1.0.

```go
package main

import (
    "context"
    "log"

    "github.com/boba-ai/boba/toolsdk"
)

type Input struct { City string `json:"city" jsonschema:"City name"` }
type Output struct { Description string `json:"description"` }

func main() {
    server := toolsdk.NewServer("weather")
    err := toolsdk.AddTool(server, "describe_city", "Describe a city",
        func(ctx context.Context, in Input) (Output, error) {
            if err := ctx.Err(); err != nil { return Output{}, err }
            return Output{Description: in.City}, nil
        })
    if err != nil { log.Fatal(err) }
    if err := server.ServeUntilInterrupt(); err != nil { log.Print("server stopped") }
}
```

Use structs for inputs and outputs. The MCP SDK infers schemas and validates
arguments. Return a `toolsdk.ToolError` for a structured error. Errors and
outputs may be shown to the model, so keep them free of secrets. The server
logger writes to stderr. Reserve stdout exclusively for MCP messages.

## Getting started

Run `boba tools create` and answer the prompts. The generated project is a
starter with a deliberately unimplemented handler. Edit it, run `go mod tidy`
and `go test ./...`, then run `boba tools build <project-directory>`.
Register the resulting executable with
`boba tools add weather --command <absolute-executable-path>`.
Use `boba tools test weather` and `boba tools inspect weather` to check it.

The module path above is the intended publication path. Until v0.1.0 is
published, a developer with a local SDK checkout can create a separate Go
workspace using `go work init <project-directory> <sdk-directory>` and use it
while developing. No generated file points to a maintainer's checkout.
Publish a tagged SDK module release before distributing the starter to users.

## Security and distribution

Registered executables start when a Boba runtime starts, including before any
individual tool approval. The executable runs with the user's OS permissions. Review its code and
dependencies before registration. A process is not a sandbox. Boba passes only
explicit environment references and Windows system startup paths. For example,
`--env WEATHER_API_KEY=WEATHER_API_KEY` copies that process environment value
to the child. Never put secret values in command arguments or configuration.
Build and distribute signed executables for the target OS and architecture.
Other languages can implement the same MCP stdio protocol.

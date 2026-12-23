# MCP servers in Boba

Model Context Protocol lets Boba connect to tools, resources, and prompt
templates hosted by a separate program or service. Boba's native tools live
inside the runtime. Agent Skills provide reusable instructions. MCP servers
provide capabilities that Boba calls through the same executor and permissions
used for native tools.

## Configure a server

Merge one or both server definitions into your selected Boba YAML. Replace the
example executable and URL with a server you trust. Leave `enabled: false` on
an individual server to keep it disconnected.

```yaml
mcp:
  enabled: true
  startup_timeout: 10s
  request_timeout: 30s
  servers:
    local:
      transport: stdio
      command: 'D:/mcp/file-inspector.exe'
      working_directory: 'D:/Projects/boba'
    hosted:
      transport: streamable_http
      url: https://mcp.example.com/mcp
      bearer_token_env: BOBA_MCP_SERVICE_TOKEN
      enabled: false
```

Enabling a STDIO entry authorizes Boba to launch that executable as the current
OS user. It has the OS access of that user. Use a trusted installed executable
or an executable plus explicit script arguments, such as `node.exe` with an
absolute JavaScript entry point. On Windows, shell wrappers such as
`npx.cmd` are rejected. Boba passes the declared `args` as an argument array
and includes only referenced `env` values and required Windows startup
variables. For example, `env: {SERVICE_TOKEN: BOBA_MCP_SERVICE_TOKEN}` copies
the host value into the child under `SERVICE_TOKEN`. Store the actual token
in your process environment.

Streamable HTTP requires HTTPS, with an exception for unauthenticated numeric
loopback in local development. The optional bearer token comes from the named
environment variable. Boba connects only to the configured endpoint and rejects
redirects. Server-provided URLs are never fetched by Boba.

## Grant an exact permission

Use `boba mcp tools SERVER` to find the Boba names. Ordinary MCP tools use
`mcp_<server>__<tool>`. For example, merge this into your existing
`permissions.tools` mapping to authorize one operation.

Dotted names and names that exceed Boba's length limit receive a stable
`mcp_encoded_` name. The tool listing includes the original server-side name.

```yaml
    mcp_local__get_project_structure: require_approval
```

All unlisted MCP tools default to deny. `require_approval` shows the server,
tool, and the validated arguments in Boba's approval panel. A preview with
sensitive values or excessive length fails closed. MCP annotations and
descriptions cannot grant permission. Add an authorized tool's exact Boba
name to a child profile's `allowed_tools` to let that child use it.

When a server offers a nonempty resource or prompt catalog, Boba exposes
separate capabilities to list and retrieve the entries. For server `local`,
these names are `mcp_local_list_resources`, `mcp_local_read_resource`,
`mcp_local_list_prompts`, and `mcp_local_get_prompt`. Grant each separately as
needed. Boba sends listed resource URIs back to the same server, including
`file:` identifiers when provided. Boba does not open those paths. Text and
base64 binary contents travel in bounded tool results. Prompt messages remain
untrusted data inside a tool result. They cannot add a system message.

## Inspect and use MCP

```powershell
go run ./cmd/boba --config configs/boba.yaml mcp validate
go run ./cmd/boba --config configs/boba.yaml mcp list
go run ./cmd/boba --config configs/boba.yaml mcp test local
go run ./cmd/boba --config configs/boba.yaml mcp show local
go run ./cmd/boba --config configs/boba.yaml mcp tools local
go run ./cmd/boba --config configs/boba.yaml mcp resources local
go run ./cmd/boba --config configs/boba.yaml mcp prompts local
go run ./cmd/boba --config configs/boba.yaml tui
```

`validate` and `list` are offline. The other inspection commands start a
temporary connection and close it at exit. A failed connection leaves other
servers available. The TUI reports startup status and MCP invocation activity.
When Radar agent tracing is enabled, events contain server and tool names,
timing, status, and available execution correlation. Raw protocol output,
arguments, and credentials are outside those records. STDIO diagnostics report
whether stderr was received without displaying raw stderr.

Boba negotiates the protocol through the official MCP Go SDK v1.9.1.
Catalogs refresh between turns following supported change notifications or
after 30 seconds. Failed connections can reconnect on a later turn after
a cooldown. Boba does not replay a failed tool call. Each catalog is limited
to eight pages and 64 entries per capability type. The wire limit is 256 KiB
per response or STDIO frame. Tool results stay within Boba's 64 KiB limit.

This phase covers STDIO and Streamable HTTP. It leaves legacy HTTP+SSE,
interactive OAuth, resource templates and subscriptions, sampling,
elicitation, tasks, and MCP Apps outside the user-facing feature set.
For STDIO, Boba manages the process it starts. Prefer servers that shut down
their own descendants.

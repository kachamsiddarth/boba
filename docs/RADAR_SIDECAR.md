# Radar sidecar development

A sidecar is a separate process that Boba starts and supervises. Go owns the application, permissions, and process lifetime. The Radar sidecar runs compiled TypeScript in Node.js, where a later phase can add LangChain.js. Phase 1 provides a diagnostics protocol and process manager.

For the opt-in Phase 2 engine and its developer setup, see
[Radar local embeddings and storage](RADAR_EMBEDDINGS_STORAGE.md).

## Build and test

Developers need Node.js 24 and npm. From the Boba repository root on Windows:

```powershell
Push-Location radar-sidecar
npm ci
npm run typecheck
npm run build
npm test
Pop-Location

go test ./internal/radar/sidecar
$env:BOBA_TEST_RADAR_NODE = '1'
go test ./internal/radar/sidecar ./internal/app -run 'TestCompiledNode|TestChatSurvivesRadarStartupFailure' -count=1
Remove-Item Env:BOBA_TEST_RADAR_NODE
```

The regular Go tests use a child copy of the test executable and work without a Node installation. The opt-in tests exercise Node and include a chat test with an intentionally failing sidecar. Tests use neither live service credentials nor external endpoints.

To run the compiled peer directly:

```powershell
node ./radar-sidecar/dist/index.js
```

Paste these lines one at a time. Each response repeats your numeric-string ID.

```json
{"jsonrpc":"2.0","protocolVersion":1,"id":"1","method":"system.handshake","params":{}}
{"jsonrpc":"2.0","protocolVersion":1,"id":"2","method":"system.health","params":{}}
{"jsonrpc":"2.0","protocolVersion":1,"id":"3","method":"system.ping","params":{}}
{"jsonrpc":"2.0","protocolVersion":1,"id":"4","method":"system.shutdown","params":{}}
```

## Protocol and lifecycle

Go and Node communicate by sending one UTF-8 JSON-RPC 2.0 object per line over standard input and output. This gives the launcher a private pipe with no listener or network port. The Boba protocol adds `protocolVersion` and a response `success` field. Each frame has a 16 KiB payload cap. Go assigns increasing decimal-string IDs per child. Replies may arrive in a different order and are matched by ID. The first request checks protocol version and the supported method list before the manager marks the process ready.

The manager allows up to 31 regular pending calls and reserves a slot for shutdown. The optional `diagnostic.delay` exercises out-of-order responses and cancellation. It accepts only a bounded integer number of milliseconds. On timeout or cancellation, Go returns the caller's context error and sends an advisory `$/cancelRequest` notification when there is queue space. One late response for a recently canceled request is accepted and discarded. Unknown response IDs, duplicate replies, partial frames, and corrupted stdout stop the child.

Go drains stderr separately and logs a byte count at debug level. Raw stderr and remote error messages stay out of application logs and errors. Shutdown requests an acknowledgment, gives Node time to exit, and kills and reaps the direct child if the deadline expires. Restart is demand-driven. The next call can start a new child after a configured delay and within the retry limit. Stable uptime replenishes the budget. Interrupted calls are returned to their callers and never replayed.

## Application wiring and bundle layout

`internal/radar/sidecar.Development` resolves trusted local Node and the compiled entrypoint. `Bundled` resolves paths relative to the Boba executable. The proposed release layout is:

```text
<installation>/
  boba[.exe]
  radar/
    node[.exe]
    package.json       # Keep the ESM module declaration
    dist/index.js
    dist/protocol.js
```

Inject the manager through `app.WithRadarSidecar` for Phase 1 diagnostics. It starts on demand, and the workspace run service closes it on shutdown. Normal Boba starts without this dependency. The eventual release will bundle Node and any production dependencies. Phase 1 does not contain a release bundle or a clean-install verification.

The child receives only the small platform environment allowlist and typed diagnostic requests. No application credentials are supplied. The sidecar runs as the same OS user, so the process boundary does not provide an OS credential sandbox. Use a trusted Node executable and sidecar build. Production packaging still needs artifact integrity controls and a platform-specific security review.

## Troubleshooting

- **Node or entrypoint unavailable** — Check `node --version`, run `npm ci` and `npm run build`, and verify the compiled entrypoint path.
- **Invalid protocol stream** — Verify Go and the compiled sidecar come from the same revision. Send diagnostics to stderr.
- **Startup timed out** — Run the standalone handshake above to check the runtime and entrypoint. Inspect the bounded status from the manager.
- **Restart limit reached** — Fix the runtime or protocol failure and create a fresh manager. A new child does not replay failed calls.

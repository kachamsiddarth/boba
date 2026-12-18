# Radar local embeddings and storage

An embedding is a vector of numbers that represents a piece of text. Phase 2
turns supplied text into local embeddings and persists synthetic chunks in
SQLite. It provides an exact nearest-neighbor operation for testing. Repository
discovery, indexing, suggestions, and prompt integration stay outside Phase 2.

Go owns configuration and launches the existing stdio sidecar. Node selects one
provider, uses LangChain's embedding interface for document and query processing,
and owns SQLite. Embedding input stays in the local Node process or goes to the
configured loopback Ollama server. None of these requests go to Groq.

## Development setup

Use Node 24 and npm from the repository root.

```powershell
Push-Location radar-sidecar
npm ci --ignore-scripts
npm run typecheck
npm run build
npm test
Pop-Location
```

The sidecar uses `@langchain/core` 1.5.5 and `@huggingface/transformers` 3.8.1
with the lockfile's ONNX Runtime dependency. The Windows CPU path worked with
install scripts disabled. TypeScript checks the sidecar source in strict mode.
Library declaration checks are skipped because the pinned Transformers.js
package has an unrelated processor declaration mismatch.

An opt-in Go caller configures the resolved `sidecar.Command` with
`WithKnowledge(sidecar.KnowledgeConfig{...})`, sets a request timeout suitable
for local inference, and injects the manager with `app.WithRadarSidecar`.
`Application.RadarKnowledge` exposes the typed client. Normal Boba startup does
not supply this configuration. A later release should ship Node, compiled
JavaScript, production libraries, and verified media together. A clean packaged
install and non-Windows binaries remain to be tested.

## Ollama

Start a working Ollama installation and check `ollama list`.
The default endpoint is `http://127.0.0.1:11434`. The Phase 2 provider accepts
that literal IPv4 loopback address and an optional local port. It uses
`nomic-embed-text:latest`. If the model is missing, install it explicitly:

```powershell
ollama pull nomic-embed-text
```

Boba checks the installed GGUF model and its digest. Calls use the embedding API
with automatic truncation disabled. The provider rejects redirects and remote
model entries. If readiness fails with a runner error, check the local Ollama
installation. Pulling the model again does not repair a missing runner binary.
[Ollama embedding API](https://docs.ollama.com/api/embed).

## Local Transformers.js fallback

Select the `transformers` provider and point `ModelDir` at an absolute
directory containing these four files. The model is Nomic Embed Text v1.5
at revision `e9b6763023c676ca8431644204f50c2b100d9aab`. The CPU path uses the
int8 ONNX graph via `dtype: "q8"`. The model card lists Apache-2.0.
The runtime verifies these SHA-256 hashes before lazy initialization and
disables remote model loading. [Pinned files](https://huggingface.co/nomic-ai/nomic-embed-text-v1.5/tree/e9b6763023c676ca8431644204f50c2b100d9aab).

| File | SHA-256 |
| --- | --- |
| `config.json` | `9ab00bd92cee80a569f708140b7b6c1661a65891ff3765b1519e181ba2f2c92b` |
| `tokenizer.json` | `d241a60d5e8f04cc1b2b3e9ef7a4921b27bf526d9f6050ab90f9267a1f9e5c66` |
| `tokenizer_config.json` | `d7e0000bcc80134debd2222220427e6bf5fa20a669f40a0d0d1409cc18e0a9bc` |
| `onnx/model_quantized.onnx` | `b4342336debaea79de872370664b0aaeb67dea4605513d00ee236ea871a81f27` |

For explicit development provisioning from PowerShell:

```powershell
$modelPath = Join-Path (Get-Location) '.boba/radar-phase2-model'
$revision = 'e9b6763023c676ca8431644204f50c2b100d9aab'
New-Item -ItemType Directory -Force (Join-Path $modelPath 'onnx') | Out-Null
foreach ($asset in @('config.json', 'tokenizer.json', 'tokenizer_config.json', 'onnx/model_quantized.onnx')) {
    curl.exe --fail --location --output (Join-Path $modelPath $asset) "https://huggingface.co/nomic-ai/nomic-embed-text-v1.5/resolve/$revision/$asset"
    if ($LASTEXITCODE -ne 0) { throw "Could not download $asset" }
    Get-FileHash -Algorithm SHA256 (Join-Path $modelPath $asset)
}
$env:BOBA_RADAR_MODEL_DIR = $modelPath
go test ./internal/radar/sidecar -run TestWindowsKnowledgeProviders/transformers -count=1 -v
```

The artifacts belong in ignored developer storage or a future release bundle.
Radar never pulls them at runtime. Release redistribution still needs final
dependency notices and native-library verification. Each configured process
loads at most one model instance. Inference accepts up to two documents per call.
The built-in CPU path imposes a conservative 512-token input cap. Cancellation
stops publication and storage after inference returns. Native CPU inference
may keep running until that call finishes or Go stops the sidecar.

The four verified model files total 138,011,417 bytes. On the Windows
development machine, one fresh Node process reported about 40 MiB RSS before
loading the model and 524 MiB after embedding one short synthetic text.
This is one process measurement, without a peak-memory or minimum-RAM claim.

## Profiles and SQLite

Both backends generate 768-dimensional embeddings. Radar applies
`search_document:` or `search_query:` once and normalizes vectors to L2 unit
length. A profile fingerprints the provider, exact model identity, dimensions,
prefixes, normalization, and versions. Chunker version 0 denotes externally
supplied chunks. Collection creation validates an existing profile before use.
Insertion computes the vector locally with the active profile. The protocol
does not accept caller-labeled vectors. A changed profile requires a separate
collection or a deliberate reindex.

The default data directory is Boba's `radar` subdirectory under the OS user
configuration directory, typically `%APPDATA%\boba\radar` on Windows. Set
`KnowledgeConfig.DataDir` to override it with an absolute local directory.
Storage rejects ordinary Git checkout ancestors, symlinked paths, and unexpected
database formats. No RPC can select a database path. The database contains
plaintext chunk content and metadata. Treat it and its backups as sensitive.

Node's built-in SQLite supports transactional storage without an additional
vector extension or database server. Each collection is capped at 4,096 chunks,
with 8,192 total and 32 collections. Exact cosine search scans bounded candidates
and returns up to five matches. It supports document, repository, and label
filters. The database main file limit is 96 MiB. Future indexing should benchmark
larger collections before considering a native vector extension or a separate
store. A single active knowledge RPC keeps memory and concurrency bounded.

The Phase 1 handshake and diagnostic methods remain unchanged for an ordinary
launch. An opted-in launch advertises `knowledge.capabilities` along with
`embedding.profile`, `embedding.health`, `embedding.documents`, and
`embedding.query`. Storage methods include `storage.health`, `storage.ensure`, `storage.put`,
`storage.get`, `storage.search`, and `storage.deleteDocument`. Vectors travel
as base64 little-endian Float32 within the existing 16 KiB frames. Document and
query text is capped at 3,000 UTF-8 bytes per item. A phase-specific protocol
error code distinguishes incompatible profiles, missing models, invalid vectors,
and storage failure. Credentials and raw content stay out of logs.

## Tests and current limitations

Default Node tests use synthetic vectors, temporary SQLite files, and mock
loopback HTTP. Opt-in Go tests launch the compiled sidecar, store test chunks,
restart it, query the reopened database, and verify the nearest match and deletion.
To run the Ollama test with a working local runner:

```powershell
$env:BOBA_TEST_RADAR_OLLAMA = '1'
go test ./internal/radar/sidecar -run TestWindowsKnowledgeProviders/ollama -count=1 -v
Remove-Item Env:BOBA_TEST_RADAR_OLLAMA
```

The Windows development installation listed the expected Nomic model, but its
`/api/embed` endpoint could not start inference because its runner binary was
missing. The mock Ollama tests and real Windows Transformers.js round trip cover
the available paths. A successful live Ollama test still requires a working
runner. The sidecar runs under the same OS user as Boba.

# Radar repository discovery and indexing

Radar builds a local search index of explicitly selected Git checkouts. Go
discovers repositories and reads eligible files. The Node sidecar chunks and
embeds those files, then commits the results to the existing Radar SQLite
database. Repository content stays on the machine and is never sent to Groq.

## Opt in and run

Configure and inject the sidecar as described in [Radar local embeddings and
storage](RADAR_EMBEDDINGS_STORAGE.md). An application caller can then create a
service with `Application.NewRadarIndexer(ctx, roots)`. This checks an existing
GitHub connection before enabling the service. Roots are explicit absolute
local directories. A root can be a checkout or a directory containing checkouts.

1. Call `Discover(ctx)` and review the checkout paths it returns. Nested
   checkouts appear as separate candidates. Overlapping roots and filesystem
   aliases do not create duplicate registrations.
2. Call `Register(repositoryID)` for each reviewed checkout. Registration is
   local to the service. After restart, discover and select the repositories
   again. Their existing indexes are reused at the same canonical paths.
3. Call `Run(ctx, notify)` from a worker. The optional callback and `Status()`
   provide repository, discovered, indexed, unchanged, skipped, removed, and
   failure counts. A partial run returns an error and a structured status code.
   Cancel the context to stop. A second run on the same service is rejected
   while indexing is active.

There is no automatic discovery, background watcher, new CLI command, or TUI
action. Existing Boba runs continue to work with Radar disabled.

## File selection and limits

The scanner reads in-tree `.gitignore` rules relative to the directory where
they appear. It applies them to all candidate paths, including tracked files.
It does not invoke Git or read global ignore rules or `.git/info/exclude`.
It never follows worktree metadata pointers. Traversal skips hidden and common
dependency, cache, generated, output, and credential directories. Nested
checkouts are indexed only under their own identity.

The scanner allowlists source and text extensions, skips symbolic links and
multiply linked files, and rejects binary, generated, and known secret patterns
before sending content to the sidecar. Content checks are heuristic. Explicitly
exclude any remaining sensitive files before registering the checkout. Local
SQLite stores plaintext chunks and should be treated as sensitive.

| Resource | Limit |
| --- | --- |
| Configured roots and discovered repositories | 8 roots, 32 repositories |
| Traversal | 20,000 entries per walk and depth 24 |
| File indexing | 2,000 discovered file entries per run and 8 KiB per file |
| Chunking | 448 UTF-8 bytes per chunk and up to 64 chunks per file |
| Run duration | 5 minutes, with the caller's earlier deadline honored |

Go AST declarations and Markdown headings written with `#` serve as chunk
boundaries. Markdown headings inside fenced code blocks are ignored. Supported text uses a
deterministic fallback. Each stored chunk carries the repository identity,
repository-relative source path, language, and physical line range.

## Incremental updates and restart

Each file has a SHA-256 content fingerprint. New and changed files are embedded
with the active local provider. A file replacement commits all its chunks and
its fingerprint in one SQLite transaction. A canceled or failed replacement
leaves the prior committed version usable. A restart reuses completed work and
reprocesses only files whose committed fingerprints differ.

Stale chunks for deleted or newly excluded files are removed after a complete
scan with successful file writes. Go rechecks the path and current ignore rules
before requesting deletion. The sidecar checks the filesystem observations
inside the deletion transaction and rolls back if they have changed. Each new
scan supersedes earlier scans of the same index in SQLite. The current scan
generation and the previous file fingerprint must both match for replacement
or deletion. Cancellation, traversal limits, or unreadable entries can prevent
pruning. The filesystem and SQLite are separate systems, so an external edit
can still occur immediately after the final filesystem observation. The next
run reconciles subsequent changes.

The SQLite schema upgrade preserves Phase 2 collections. Repository indexing
uses its own collection identity and chunker profile. Changing the configured
embedding provider or model makes an existing index incompatible and requires
an explicit rebuild. Radar never downloads embedding models at runtime.

## Retrieve code context

Call the registered service's `Search(ctx, indexing.SearchRequest{Query: ...})`
to retrieve context explicitly. By default it searches every repository
registered with that service. Set `RepositoryIDs` to restrict the search to a
subset. Optional filter fields select an exact repository-relative path, an
indexed document ID, or a stored language (`go`, `markdown`, or `text` for
the fallback). Paths use forward slashes. Absolute and traversal paths are
invalid. Only indexes compatible with the active embedding profile participate.

The sidecar checks the repository and metadata filters before embedding.
A search with no matching indexed chunks returns empty without contacting the
embedding provider. Otherwise the sidecar embeds the query once and uses cosine
similarity across the matching SQLite vectors. It sends at most 24 ranked
candidates to Go. Go checks the
current repository boundary, ignore rules, file fingerprint, and source range
before accepting a snippet. It reports stale omissions and whether the candidate
ceiling was reached, so an undersized result is visible. Freshness describes
the filesystem observation during the search. Files can change afterwards.

Results retain their cosine score and include repository ID, source path,
physical line range, language, chunk ID, file fingerprint, and snippet.
Selection prefers up to two chunks per file before filling from the same file.
It removes exact content duplicates and copies that differ only in boundary
newlines. The default limit is eight results and 3,072 UTF-8 snippet bytes.
Callers can request up to 12 results and 8,192 bytes. Chunks that cannot fit are
skipped whole and counted in the budget omissions.

Retrieval is local and opens SQLite read-only. Searching an empty index does
not create a database. Snippets are untrusted data for the caller.
This API does not send snippets to the agent or introduce a TUI action. Build
the Go application and sidecar together when upgrading.

## Windows integration tests

Run from the repository root with Node 24, a working local Ollama installation
with `nomic-embed-text:latest` already installed, and the verified local
Transformers.js assets described in the storage guide.

```powershell
Push-Location radar-sidecar
npm test
Pop-Location
$env:BOBA_TEST_RADAR_OLLAMA = '1'
$env:BOBA_RADAR_MODEL_DIR = (Resolve-Path .boba/radar-phase2-model).Path
go test ./internal/radar/indexing -run TestIndexWithLocalProviders -count=1 -v
```

The integration test creates a disposable checkout and SQLite store, indexes
synthetic Go and Markdown, restarts the compiled sidecar, queries the persisted
vectors, verifies provenance, rejects stale retrieval candidates, and checks
replacement and deletion.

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

Existing Boba runs continue to work with Radar disabled. Discovery and indexing
run on request.

## Use Radar in the TUI

Build the compiled sidecar as described in the [sidecar setup guide](RADAR_SIDECAR.md).
With Ollama and the local Nomic model already installed, start Boba from the
source checkout with explicit repository roots:

```powershell
$repoRoot = (Resolve-Path .).Path
go run ./cmd/boba tui --radar-root $repoRoot --radar-entry .\radar-sidecar\dist\index.js
```

Repeat `--radar-root` for additional directories. When launching with `go run`
from a source checkout, pass `--radar-entry` as shown above. Without it, Boba
looks for a packaged sidecar beside the running Boba executable. A Node.js
installation on PATH and a compiled entrypoint in the checkout are used only
when you select that entrypoint explicitly. To select Transformers.js, pass
`--radar-provider transformers --radar-model-dir <absolute-model-directory>`.
Both providers use locally installed assets. Radar requires the existing GitHub
connection as an activation prerequisite. Use `/github connect` first if needed.
Discovery itself reads the local roots and supports checkouts without a GitHub
remote. The TUI reports separate diagnostics for setup, authentication, root,
and sidecar failures.

| Command | Behavior |
| --- | --- |
| `/radar`, `/radar help` | Show commands and opt-in instructions. |
| `/radar status` | Show current indexing state, repository ID, and progress counts. |
| `/radar repos` | Discover checkouts and show registration and indexed file counts. |
| `/radar register <repository-id>` | Approve one checkout from the discovery list for this TUI session. |
| `/radar refresh` | Index all registered checkouts. Committed unchanged files are reused. |
| `/radar pause` | Stop the active scan and report paused once the worker and sidecar are idle. |
| `/radar resume` | Start an incremental scan after a confirmed pause. |
| `/radar cancel` | Stop the active scan. Completed file transactions remain usable. |
| `/radar search <query>` | Display ranked matches with short excerpts. |
| `/radar inspect <id>` | Check freshness again and display the complete indexed excerpt and provenance. |
| `/radar pin <id>`, `/radar unpin <id>` | Save or remove a result reference. |
| `/radar pins [offset]` | Check freshness and list the locations of saved pins, eight at a time. |
| `/radar share` | Share fresh pins with the configured LLM provider on the next chat turn. Repeat to cancel before sending. |
| `/radar dismiss <id>` | Hide this exact file snapshot and chunk from later TUI searches and remove its pin if present. |

Pins and dismissals share Radar's existing SQLite database. Each preference
stores a repository, path, chunk ID, and file fingerprint, along with the
original search score and line range. Preferences contain no extra copy of
the snippet. Pinning twice is idempotent. Dismissing a pinned result removes
its pin while retaining the indexed chunk. A changed file can surface as a
new result. Stale pins show an ID for removal and withhold the excerpt.
Register the same checkout again after restarting to view its pins. The
preference limit is 1,024 references per local Radar database.

### Share pinned excerpts on one chat turn

1. Register the repositories you want to use, search them, and pin individual results.
2. Run `/radar pins` to check which pins are still fresh. Use `/radar inspect <id>` to read the excerpt before sharing it.
3. Run `/radar share`, then submit the chat prompt that needs the excerpts. Run `/radar share` again before submitting to cancel sharing.

Pinning and checking freshness are local. The sharing command lets the next
chat turn send excerpts and their source metadata to the configured LLM
provider, which may be remote. Indexing, search, and background activity
do not send repository content to that provider. Only saved pins from
repositories registered in the current TUI session are eligible.
Clearing the conversation cancels unused sharing. Every later turn needs
its own opt-in, including a retry after a failed or canceled turn.

Boba rereads the live source through the approved repository root and
checks current ignore rules, file eligibility, fingerprint, and line range.
Changed, missing or excluded sources are skipped with a reason. Boba does
not replace those pins with new excerpts. The share notice shows counts and
the source locations selected for the provider, without displaying bodies.
Use `/radar unpin <id>` or `/radar dismiss <id>` to remove a pin before sharing.

The `--radar-context-bytes` TUI flag defaults to 2,048 and accepts 1 to 8,192.
The limit counts the complete added UTF-8 block, including JSON escaping,
metadata, and delimiters. Boba orders excerpts by repository, path, line
range and chunk identity, removes identical content, and skips whole excerpts
that cannot fit. The ordinary agent context-window budget still applies.
If local pin verification times out or the sidecar is unavailable, the TUI
reports the problem and sends the original prompt without excerpts.

The agent includes one delimited JSON reference block in the active user
message on each provider request during the selected turn, including tool
continuations. The block stays out of the completed turn and conversation
exports. Model-generated replies or tool arguments may still quote shared
material. Repository text is untrusted and carried as data. Tool execution
on that turn requires the existing interactive approval, and explicit
policy denials still apply.
Tools without a safe approval preview are unavailable for that turn.
Files may change after the local freshness check. Sharing carries the
verified snapshot and does not monitor changes during a turn.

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
| Run lifetime | Caller cancellation or deadline, with no fixed scan-wide deadline |
| Active file job | Stops after 60 seconds without chunk progress |
| File job control RPCs | Up to 5 seconds each, or the configured RPC timeout if shorter |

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

Go starts one file job in the sidecar and polls its operation ID for chunk
progress. The TUI shows chunk counts while that file is in progress. A job
can take longer than an individual RPC as long as embedding proceeds. Ollama
still has a 20-second limit per HTTP call. Short sidecar operations such as
preparing the index and reading its inventory retain their request deadlines.
If one of those requests loses its response to cancellation or timeout, Boba
stops the child so the next scan can start with a free knowledge engine.

Pause and cancel stop the scan and request cancellation of the active file.
If the child does not settle within five seconds, Boba stops that child.
The TUI can restart it within the configured restart budget on a later
request. Operation IDs live in the child. After a restart, SQLite fingerprints
determine what to resume. If cancellation races with a completed transaction,
the whole file may already be committed.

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
not create a database. Snippets are untrusted data for the caller. Build the
Go application and sidecar together when upgrading.

## Persistent engineering events

Engineering events are optional and separate from the vector index. Go
collects and correlates events. The Node sidecar, embedding providers and
LLM are outside this path. A configured event checkout stays selected across
monitor restarts. Registration for vector search remains session-scoped.

Add the following to an explicit Boba configuration file. List each trusted
Git checkout directly, with up to eight absolute roots.

```yaml
radar:
  events_enabled: true
  repository_roots:
    - 'D:\Projects\my-project'
  git_collector: true
  execution_collector: true
  poll_interval: 30s
  retention_days: 30
```

The poll interval accepts 5 seconds to 10 minutes. Retention accepts 1 to 180
days. Both settings default to the values above. No background process is
started by setting `events_enabled`, opening Boba, or registering a vector
checkout.

### Build and operate the monitor on Windows

From the Boba source checkout, choose a destination for your executable.
Use the same configuration file in each terminal.

```powershell
go build -o .\dist\boba.exe ./cmd/boba
go test -v ./internal/radar/events
$config = (Resolve-Path .\configs\boba.yaml).Path
.\dist\boba.exe --config $config radar start
```

The last command runs the monitor in that terminal. From a second PowerShell
terminal, check its heartbeat, list repository IDs, inspect events, and stop it.
Use `radar start --detach` to launch it and return to PowerShell immediately.

```powershell
$config = (Resolve-Path .\configs\boba.yaml).Path
.\dist\boba.exe --config $config radar health
.\dist\boba.exe --config $config radar repos
.\dist\boba.exe --config $config radar events
.\dist\boba.exe --config $config radar findings
.\dist\boba.exe --config $config radar stop
```

In an enabled TUI, `/radar monitor start` launches a detached Boba process.
This process is separate from the TUI. Use `/radar monitor status` to confirm
its heartbeat or the foreground command to diagnose startup errors. Stop
the monitor before changing its configuration. Boba does not install an
OS service or arrange for startup at sign-in.

| TUI command | Purpose |
| --- | --- |
| `/radar events [repository-id\|all] [before-id]` | Read a page of events. Use the last event ID for the next page. |
| `/radar findings [open\|resolved\|dismissed\|all] [after-id]` | List findings. Use the last finding ID for the next page. |
| `/radar finding <id>` | Show the finding and the underlying event records. |
| `/radar resolve <id>`, `/radar dismiss-finding <id>` | Close a finding without changing event history. |
| `/radar monitor repos`, `/radar monitor status`, `/radar monitor health` | View configured repository IDs or monitor state. |
| `/radar monitor start`, `/radar monitor stop` | Launch or stop the monitor. |
| `/radar monitor pause`, `/radar monitor resume` | Pause or resume collection. |
| `/radar monitor git-on`, `/radar monitor git-off` | Change the Git collector setting for the running monitor. |
| `/radar monitor execution-on`, `/radar monitor execution-off` | Change the Boba execution collector setting for the running monitor. |

Monitor controls apply to the active process. A new process reloads the YAML
defaults. Explicit Boba commands use the YAML execution collector setting
when no monitor is running. Status shows the heartbeat, pause and collector
state, and the last completed collection cycle. The existing
`Unavailable` counter counts failures in that cycle. When nonzero,
`LastCycleDiagnostics` reports the failing stage, stable code, time, and
repository ID where applicable. Retention failures apply to the whole database.
The heartbeat measures process liveness. A cycle timestamp and diagnostics
report collection independently. Empty CLI result pages use JSON `[]`.

### What the collectors observe

The Git collector takes a baseline and polls the selected checkouts with
Boba's bounded read-only Git reader. It records newly observed commits on the
checked-out branch, local branch creation and switching, eligible working-tree
changes, and changes to a small set of dependency manifests and lockfiles.
The reader accepts VS Code's `branch.<name>.vscode-merge-base` metadata for
valid branch names while keeping its other configuration checks.
Changes to the same dirty file can be detected by a content fingerprint.
No commit messages, patches or source bodies are stored. Linked worktrees,
external alternates, and other Git layouts rejected by the existing safe
reader are unsupported. Polling can miss intermediate actions that are
reversed between scans. Reconciliation uses a bounded first-parent history
and records a history gap when it cannot bridge downtime.

Boba records builds from `boba tools build` and the TUI custom tool builder
when their project directory is a configured checkout. To record a test run,
explicitly invoke Boba's Go test command on a trusted checkout:

```powershell
.\dist\boba.exe --config $config radar test 'D:\Projects\my-project'
```

This invokes `go test ./...` with a ten-minute deadline and offline Go module
resolution. Tests execute project code as your Windows user, so use only
trusted checkouts. Go and the needed dependencies must already be available
locally. Boba does not observe other terminal commands, editor keystrokes,
or test runs performed outside Boba. The collector saves a fixed command
label, exit status, duration, outcome summary, and Git identity when it can
verify it. With Radar execution collection enabled, a supported Go test or
SDK build that exits with a positive code also creates one local Bug Capsule.
Its execution uses the same operation ID as the Radar start and failure
events. Passing, canceled, timed-out, and failed-to-launch commands do not
produce capsules.

The same capture path records approved coding-agent `run_tests`, `run_build`,
and the Go presets in `run_command` when the agent workspace is a configured
Radar repository and execution collection is on. These executions use the
`agent_go` profile to keep recovery matching separate from interactive Radar
commands with different process environments. Capsule execution details and
execution events include the local agent run ID, tool name, and a run-scoped
fingerprint of the provider call ID when available. The operation ID remains the identity
of the recorded process. A resumed turn keeps its run ID and prior tool
results. Radar stores the correlation in the existing provenance JSON.
The tool result includes the capsule ID after the capsule is saved, and
also keeps the original command output and exit status.

The command still writes its original output to the existing destination.
The capsule stores separate, bounded, redacted stdout and stderr excerpts.
Capture preserves ordering within each stream. The relative ordering between
streams and child terminal detection can differ when capture is enabled.
Arguments and Git provenance are screened before storage. Boba collects no
environment snapshot. Redaction covers known credentials and common secret
formats, so use trusted projects and avoid printing secrets in test or build
output.
Git provenance may be partial or unknown when inspection is unavailable or
the repository changes during execution. Persistence problems are reported
separately from the original command result, including partially saved evidence.

A successful Go test or SDK build can add a recovery candidate to an open
or investigating Bug Capsule. Radar requires the same checkout, Go executable
path, argument vector, and repository-relative working directory as the
original failure. Build output paths and flags are part of the comparison.
If more than one eligible capsule matches, Radar leaves the pass unassociated.
The candidate records which available revision, branch, dirty state, and
toolchain details changed. It stores the passing execution and its history
entry together without saving successful output or changing capsule status.

### Failure relationships

After saving a failed execution and both output streams, Radar compares its
capsule with up to 64 of the most recent other capsules in the same checkout.
Both executions must use the same Go executable path, repository-relative
working directory, and positive exit code. Radar records two relationship types.

- **Recurrence** requires the same runner kind and exact ordered arguments,
  including build flags and output paths, and the same nonempty set of
  specific diagnostics.
- **Related** can connect a Go test and a Go build when each reports exactly
  one matching compiler diagnostic. Its package, source path, line, column,
  and diagnostic text must all agree.

Radar derives versioned fingerprints from recognized compiler diagnostics and
Go test assertions with an identifiable package, failed test name, source
location, and a specific expected-versus-actual message. It removes terminal
formatting and ignores Go's elapsed times and unrelated log lines. Relative
path separator differences are normalized. Diagnostics with redacted fragments,
recognized volatile paths or timestamps, or unclear attribution are skipped
as evidence. Missing or truncated streams, generic failure messages, and
ambiguous diagnostics cannot establish a relationship. These rules can miss
failures that move source lines or use unsupported output formats.

Relationships retain the capsule and execution IDs, reason, diagnostic
fingerprints, and matching, different, or unknown properties. They indicate
similarity without establishing a shared root cause. The local Go store can
rerun the bounded comparison with `CorrelateCapsule` and read repository-scoped
pages with `CapsuleRelationships`. Each pair is stored once, even when checked
from both directions. A comparison failure leaves the capsules and command
results intact. Radar does not automatically backfill older capsules.

### Manage Bug Capsules

Capsules remain in the local Radar database whether or not the monitor is
running. You can inspect previously captured evidence with collection turned
off. Use `radar repos` to find the configured checkout's repository ID.

| Current status | Available actions |
| --- | --- |
| `OPEN` | `investigate` → `INVESTIGATING`, `resolve` → `RESOLVED`, `dismiss` → `DISMISSED` |
| `INVESTIGATING` | `resolve` → `RESOLVED`, `dismiss` → `DISMISSED`, `reopen` → `OPEN` |
| `RESOLVED` | `reopen` → `OPEN` |
| `DISMISSED` | `reopen` → `OPEN` |

Only explicit user actions resolve or dismiss a capsule. A recovery candidate
is a matching passing execution and does not confirm a fix. Recurrence and
relatedness show similar evidence without establishing a shared root cause.
State changes append history and leave the original evidence and relationships
intact. A stale confirmation must be reviewed again after another lifecycle
change. A repeated same-state action returns an error without writing history.

#### CLI

In PowerShell, copy a capsule ID from the list, then use the same ID for the
inspection and lifecycle commands.

```powershell
boba radar capsules --status OPEN --limit 10
$id = Read-Host 'Capsule ID'
boba radar capsule $id
boba radar capsule executions $id
boba radar capsule relationships $id
boba radar capsule history $id
boba radar capsule output $id
boba radar capsule output $id --stream stderr --full
boba radar capsule investigate $id --note 'Reproduced the failure locally'
boba radar capsule resolve $id --note 'Verified the fix with the reproducing test'
boba radar capsule reopen $id --note 'The failure returned'
boba radar capsule dismiss $id --note 'The checkout is no longer supported'
```

Use `--repo <repository-id>` to scope the list. The list sorts by most recent
update and then by ID. List and inspection results use JSON except for the
labeled output previews. Use the printed next-page option to continue.
`capsules` uses `--offset`, `executions` and `relationships` use `--before`,
and `history` reads oldest-first with `--after`. List offsets may shift if
capsules are updated between pages. Resolve and dismiss ask for interactive
confirmation. In scripts, pass `--yes` to confirm that specific action.

Execution rows distinguish the original failure, recovery candidates, and
other evidence. Relationship rows include both capsule IDs, the reason,
diagnostic fingerprints, and matching, different, and unknown properties.
Copy the other capsule ID into `boba radar capsule <id>` to inspect it.

#### TUI

| Slash command | Use |
| --- | --- |
| `/radar capsules [--repo ID] [--status STATUS] [--offset N]` | List five capsule summaries at a time |
| `/radar capsule <id>` | Inspect the capsule and its original execution |
| `/radar capsule executions <id> [--before N]` | Page through execution evidence |
| `/radar capsule relationships <id> [--before N]` | Inspect recurrence and relatedness, then follow the displayed capsule command |
| `/radar capsule history <id> [--after N]` | Read lifecycle history in order |
| `/radar capsule output <id> [--stream stdout\|stderr] [--offset N]` | Read a bounded output preview |
| `/radar capsule <investigate\|resolve\|dismiss\|reopen> <id> [--note text]` | Request a lifecycle change. Put the optional note last. |
| `/radar capsule confirm` or `/radar capsule cancel` | Approve or clear the pending resolve or dismiss request |

The TUI shows a loading indicator in the footer while fetching capsule data
in the background. Each completed request adds one result or error to the
conversation. A confirmed lifecycle change refreshes the details. Capsule
commands and evidence stay local to the interface.

Capsule output shows only redacted excerpts retained at capture time, at most
32 KiB per stream. Inspection screens the excerpt again and strips terminal
control characters. The CLI previews up to 4 KiB per stream by default, and
the TUI previews up to 1 KiB per stream. Use the displayed byte offset to
continue, or `--full` in the CLI to display all retained content. Neither
interface can recover content omitted by capture. Redaction covers known
secrets and common formats, so avoid printing arbitrary secrets in project
test or build output.

### Storage, process control, and findings

The event database lives under your user configuration directory. On Windows
it is `%APPDATA%\boba\radar-events\events.db`. The monitor and its clients
exchange heartbeat and control state through a SQLite row in that directory.
This is local IPC protected by the current user's filesystem permissions.
Windows creates the event directory with a protected user-and-SYSTEM ACL and
verifies it before opening the store. There is no listening network socket.
Keep the database on a local filesystem. A separate SQLite database holds
the monitor's exclusive write reservation, which the OS releases on process
exit. An interrupted scan keeps its previous committed snapshot.

The event database has its own application ID and schema version. The v2
migration adds the last-cycle report to the monitor row while preserving
existing events, snapshots, and findings. When upgrading a running v1
monitor, stop it with the old executable before starting the upgraded one.
The database stores events, per-checkout scan snapshots, findings, and monitor controls.

Schema v3 adds storage for Bug Capsules, their linked executions, separate
stdout and stderr excerpts, Radar event links, and lifecycle history. Stop
a running pre-v3 monitor with its current executable before upgrading.
The migration preserves existing Radar records. Event retention clears the
linked event ID while keeping the fingerprint and capsule evidence.
Schema v4 adds the capsule relationship table and foreign keys to both
original executions. The migration preserves existing capsules, evidence,
and history. Stop any pre-v4 monitor with its current executable before
upgrading the database.
Capsule storage caps each output stream at 32 KiB and the combined capsule
payload and row allowance at 8 MiB. The existing SQLite page limit also
applies.
Event rows carry an ID, repository, kind, observation time, source, branch,
commit, bounded metadata and a unique fingerprint. Repository, event kind,
timestamp, and commit have indexes. Snapshot changes and their events commit
together. The monitor retains up to 12,000 events and 2,000 findings,
bounded by the configured retention period and a SQLite page limit.

Findings show associations with evidence. Boba looks for test failures at an
observed commit, recovery of the same test command at a later observed commit,
repeated failures connected to the same file, distinct changes to that file,
and command failures following dependency changes. Rules check branch, commit,
time or command identity where applicable and analyze the latest 100 events
per repository. A finding links back to the source events. Temporal proximity
does not establish causation. Events and findings stay out of agent requests,
including turns that use shared pins.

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

# Coding with Boba

Enable workspace filesystem tools and grant the coding tools explicitly in
your normal Boba configuration. With an explicit permissions section,
include any read tools the model should have. This example uses a config
file in the project root.

```yaml
workspace:
  root: .
  filesystem:
    enabled: true
permissions:
  default: deny
  tools:
    list_directory: allow
    read_file: allow
    write_file: require_approval
    create_directory: require_approval
    edit_file: require_approval
    run_tests: require_approval
    run_build: require_approval
```

Start `boba --config boba.yaml tui` and ask Boba to implement a change, run
the tests, and fix any failures. The same tools are available through
`boba --config boba.yaml run "Implement the change and run the tests"`.
Use `/tools` to check which tools the active configuration permits. Keep the
normal provider configuration in the same YAML.

The repository's `configs/boba.yaml` explicitly enables the coding tools with
per-call approval. In a custom configuration, filesystem access registers the
tools, and the `permissions.tools` entries control which definitions reach the
model. For a missing tool, check its decision with `/tools`, update the exact
rule, and restart the TUI with the same config path.

| Tool | Arguments | Behavior |
| --- | --- | --- |
| `write_file` | `path`, `content` | Creates a new UTF-8 text file |
| `edit_file` | `path`, `old_text`, `new_text` | Replaces one exact, unique occurrence |
| `create_directory` | `path` | Creates one directory under an existing parent |
| `run_tests` | Optional `target` | Runs `go test ./...` by default. Pass `./path` for one package or `./path/...` for a subtree |
| `run_build` | Empty object | Runs `go build ./...` |
| `run_command` | `command` set to `go_test` or `go_build` | Runs the selected Go preset |

The default compatibility policy denies all six tools. Creation tools can
use either `allow` or `require_approval`. `edit_file` and every project
command require approval even with `allow`. Without an interactive
approval handler these operations fail closed. To use the preset tool,
add an explicit rule for `run_command`. Shell input, arbitrary arguments,
and model-selected executables are unavailable.

When working on one package or project directory, use a scoped target such as
`{"target":"./boba-task-manager/..."}`. Use `{"target":"./internal/agent"}`
to test only that package, or `{}` to test the full workspace module. Boba
shows the exact command and workspace working directory before approval.
Targets use forward slashes, and each path component uses letters, digits,
underscores, hyphens or periods. The target directory must exist inside the
workspace. Absolute paths, traversal, links in the target path and Go flags
are rejected. For a separate Go module, configure its root as the workspace.

Report the package or subtree that passed. A scoped pass verifies that
scope. Run the whole module when the task calls for repository-wide
verification and use the test output to identify any failures outside the
changed package.

Paths are relative to the configured workspace. Traversal, symbolic links,
known credential paths, Git internals, and local database paths are rejected.
Text files are limited to 48 KiB and the executor limits each argument JSON
object to 64 KiB. Boba stages content in the target directory before
publishing it. A new file requires a filesystem that supports hard links
and cannot overwrite an existing entry. Replacements recheck the target
and preserve ordinary Unix permission bits and ownership, or require
matching Windows owner, group, and access controls. Unix extended metadata
is not guaranteed to survive replacement. Avoid concurrent external edits
to the same path.

The runner requires a regular `go.mod` at the workspace root and an installed
Go executable outside the workspace. It uses a limited child environment,
turns off module downloads, automatic toolchain selection, workspace
overlays, and CGO, and requires cached or local dependencies. A project
process has up to 55 seconds within the existing tool and agent deadlines.
Stdout and stderr are drained independently and retained up to 4 KiB each.
The model receives the exit status and bounded, screened diagnostics so it
can make a correction and retry within the agent's ordinary turn limits.

Coding-enabled workspaces have a ceiling of 12 provider requests per turn,
which gives models that emit one call at a time room to inspect, create a
package and tests, repair a failure, and verify the build. Other workspaces
keep the eight-request ceiling. Both use the same 16-tool-attempt and
two-minute active execution limits. Completed tool results appear as they
arrive in the TUI.

If a provider failure pauses a task after a complete batch of tool results,
use `/retry` to continue from those results with the remaining turn budget.
If the provider requests a wait, the TUI shows when you can retry. Use
`/abandon` to leave the paused task and start a new one. Completed filesystem
changes and command effects remain in either case. Paused turns stay in the
current TUI process and expire when you exit or clear the conversation.

To investigate a provider rejection, start the TUI with
`boba --log-level debug --config configs/boba.yaml tui`. When the TUI exits,
Boba prints its most recent provider failure diagnostics to stderr. The
records distinguish HTTP errors from response parsing and finish-reason
errors. They can include a provider request ID, a recognized error code,
and fingerprints of tool-call IDs. Prompts, reasoning, tool arguments,
credentials, and raw provider responses are excluded.

Go tests execute project code under your OS account. These controls constrain
the command Boba launches and do not sandbox the Go toolchain or test code.
Only approve trusted workspaces and avoid printing secrets in project output.
Tool results go to the selected model as part of the normal conversation.
When Radar event and execution collection are enabled for the workspace,
approved `run_tests`, `run_build`, and supported `run_command` presets use
the existing process recorder in both the CLI and TUI. A positive process
exit code can create one Bug Capsule. Denied calls, invalid targets, launch
failures, canceled or timed-out processes, and passes do not create failure
capsules. The tool reports the capsule ID after Radar saves it. If recording
fails, Radar logs a safe warning and the agent still receives the command
outcome and its usual bounded output.

Capture records a local run ID, the tool name, and a fingerprint of the
call scoped to that run. A TUI `/retry` keeps the same run ID and completed
tool results. The Radar operation ID links the execution to its events.
The correlation metadata omits raw provider call IDs and conversation
content. Use `boba radar capsule ID` or `/radar capsule ID` in the TUI
to inspect a captured failure.

A later pass can add recovery evidence when its repository, executable,
working directory, execution profile, and exact arguments match one eligible
capsule. The target is part of the arguments. The user controls capsule
resolution.

## Supporting more project types

The current presets cover Go projects. They cannot run npm, Cargo, pytest,
or arbitrary project scripts. The shared process boundary can support
additional ecosystems by resolving a trusted user-configured preset into
an executable, fixed argument vector, rooted working directory, and
environment allowlist. The model would select a preset by ID. The executor
would present the resolved command and directory for fresh approval, then
use the same bounded process runner. This keeps project commands under the
user's control and avoids a registry entry for every possible shell string.

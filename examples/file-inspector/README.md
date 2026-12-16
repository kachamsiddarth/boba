# file-inspector

This standalone MCP server exposes `inspect_repository`, `get_project_structure`,
`inspect_module` and `find_entry_points`. Supply an absolute workspace directory.
For a module, also supply a relative `module` directory inside it.

The scanner visits at most 1,500 entries and reads at most 250 source or
manifest files of up to 32 KiB each. It skips hidden directories, common
secret names, build directories, symlinks and binary files. Results describe
only inspected evidence. The scan is not a security audit.

After the SDK is published, run `go mod tidy`, `go test ./...` and
`boba tools build .` in this directory. During repository development use a
Go workspace containing this module and `../../toolsdk`. Register the built
executable with `boba tools add inspector --command <absolute-path>`.
Use `boba tools test inspector` and `boba tools inspect inspector`.

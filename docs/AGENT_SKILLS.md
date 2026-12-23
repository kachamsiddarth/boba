# Agent skills

A skill is a directory with a `SKILL.md` file. Start the file with YAML
frontmatter between two `---` lines. Include a lowercase `name` that matches
the directory and a `description` that tells the model when to use it. Write
the instructions as Markdown below the closing delimiter. Optional
`references/`, `scripts/`, and `assets/` directories can hold supporting
files. The [Agent Skills specification](https://agentskills.io/specification)
defines the format.

Enable skills in your Boba YAML. To try the bundled examples in this repository,
add the example directory relative to the configured workspace root.

```yaml
skills:
  enabled: true
  directories:
    - examples/skills
```

Boba checks `<workspace>/.agents/skills`, additional directories in YAML order,
and `~/.agents/skills` in that order. The first valid package with a name wins.
Missing roots are fine. Restart the TUI to refresh the catalog after changing
skill metadata. Boba reads the body again on each load. The runtime limits a
discovery root to 256 entries, the catalog to 64 skills, and each file to 48 KiB.
Resource reads support UTF-8 text and paths relative to the package.

With an explicit `permissions` section, add exact rules for `load_skill` and
`read_skill_resource` under `permissions.tools`. Use `allow` for automatic
reads or `require_approval` to review each request. With the permission section
omitted, enabling skills allows both reads. For a child agent, include the
corresponding names in its `allowed_tools` list. Set `allowed_skills` on any
agent profile to restrict it to exact skill names. An empty list permits no
skill loads.

For example, merge these entries into an existing `permissions.tools` mapping.

```yaml
    load_skill: allow
    read_skill_resource: require_approval
```

Run these commands with your configuration file to inspect or validate skills
offline.

```powershell
boba --config configs/boba.yaml skills list
boba --config configs/boba.yaml skills show go-backend
boba --config configs/boba.yaml skills validate
boba --config configs/boba.yaml tui
```

In the TUI, ask Boba to review Go cancellation handling or design an HTTP API.
The model chooses whether to load a skill. Boba shows load activity while the
instructions travel through the normal provider conversation. Like other tool
results, loaded text can also appear in saved sessions and conversation exports.
Keep secrets out of skills and review packages before enabling their roots.
Script files can be read as text. Execution remains subject to the ordinary
tools and approval rules. Radar agent traces can record skill outcomes without
recording the instructional text.

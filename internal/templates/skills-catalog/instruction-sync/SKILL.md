---
name: instruction-sync
description: Manage ordered local and Git-backed Agent Layer instructions. Use for known instruction imports, status, diff, pull, resolve, reset, push, removal, and projection.
compatibility: Requires al and Git access for remote operations.
allowed-tools: Bash(al instructions *) Bash(al sync)
---

<!-- agent-layer-catalog-skill: instruction-sync -->

# Instruction sync

For machine-level User Config, pass `--user-config` to every `al instructions` command. These commands work from any directory. Run `al sync` inside the target project to refresh client files. User instructions precede project instructions. Project files shadow matching user filenames.

Read `al instructions --help` and the relevant subcommand help before operating.
Start with `al instructions status --all`, which is offline. `al sync` projects
current local content without fetching. Use `pull` to update imports.

`al instructions add <repository> <exact/path.md> --order <integer> --yes`
imports one regular Markdown file. Order is required, nonnegative and
unique across imported and local blocks in the selected scope. Zero and gaps are valid. Source ref,
tracking, write policy, push repository and push branch use the skills defaults
and flags. Order is configuration-owned and never published upstream.

`diff <filename.md>` accepts `--from` and `--to` base, local, upstream, or
destination. `pull` preserves edits through a three-way merge. For a conflict,
resolve the reported Git workspace index, then run `resolve <filename.md>`.
`reset <filename.md> --yes` discards local imported edits. `remove <repository>
<selector> --yes` removes one import block; modified files block retirement.
`push --yes` respects configured write policies and excludes project-local files.

Use destructive commands and upstream writes only when the user authorizes them.
Import only known repositories/files; do not search or recommend sources.

Local files stay in the selected scope’s `instructions/`, each declared once in
`[[instructions.local]]` with `selectors = ["filename.md"]` and `order = N`.
Imports live in `instructions-imported/` with shared lifecycle state
in `instructions.lock.json`. Edit imported files there, then sync.

Use the CLI to maintain the lockfile.

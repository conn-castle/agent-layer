# Agent Skills Client Support Spec

Agent Layer projects skills from the canonical user-managed tier `.agent-layer/skills/` and Git-imported tier `.agent-layer/skills-imported/` into client discovery locations that support directory-format Agent Skills. Those two source tiers are the single source of truth; client skill roots are disposable sync outputs.

## Sources

- Agent Skills specification: https://agentskills.io/specification
- Agent Skills implementation guide: https://agentskills.io/client-implementation/adding-skills-support
- Claude Code skills: https://docs.anthropic.com/en/docs/claude-code/skills
- OpenAI Codex skills: https://developers.openai.com/codex/skills
- VS Code Agent Skills: https://code.visualstudio.com/docs/copilot/customization/agent-skills
- VS Code Copilot settings: https://code.visualstudio.com/docs/copilot/reference/copilot-settings
- GitHub Copilot CLI skills: https://docs.github.com/en/copilot/how-tos/copilot-cli/customize-copilot/add-skills
- Google Antigravity skills: https://antigravity.google/docs/skills

## Support Matrix

| Client | Documented project skill locations | Agent Layer projection | Notes |
|---|---|---|---|
| Claude Code | `.claude/skills/<name>/SKILL.md` | `.claude/skills/<name>/SKILL.md` | Claude documents project, personal, enterprise, and plugin skill scopes, including symlinked skill directories. When a shared-skill consumer is enabled, each Claude skill directory is a relative symlink to its `.agents/skills/` counterpart; Claude-only configurations receive real copies. |
| OpenAI Codex | `.agents/skills/<name>/SKILL.md` and Codex-specific metadata under `agents/openai.yaml` | `.agents/skills/<name>/SKILL.md` | Codex `agents/openai.yaml` metadata is deferred to BACKLOG.md item `codex-openai-yaml-skill-metadata`; Agent Layer does not generate it in this slice. |
| Antigravity | `.agents/skills/<name>/SKILL.md` | `.agents/skills/<name>/SKILL.md` | Agent Layer launches Antigravity with repo-local config via `agy --gemini_dir=<repo>/.agy`. Agent Layer projects only the shared `.agents/skills/` tier; the per-agy `<gemini_dir>/skills/` tier (visible to `agy` per the probe baseline) is left to user/global ownership. |
| VS Code / GitHub Copilot | `.github/skills/`, `.claude/skills/`, `.agents/skills/`; configurable with `chat.agentSkillsLocations` | `.agents/skills/<name>/SKILL.md` plus managed `chat.agentSkillsLocations` | Agent Layer enables `.agents/skills/`, disables duplicate generated project locations `.github/skills/` and `.claude/skills/`, and preserves personal skill locations. |
| GitHub Copilot CLI | `.github/skills/`, `.claude/skills/`, `.agents/skills/` for project skills | `.agents/skills/<name>/SKILL.md` | Copilot CLI also supports resources in the skill directory, so the shared tree preserves scripts, references, assets, and other support files. |
| Grok | `.agents/skills/<name>/SKILL.md` | `.agents/skills/<name>/SKILL.md` | Uses the shared skill tree. |
| Muse | `.agents/skills/<name>/SKILL.md` | `.agents/skills/<name>/SKILL.md` | Uses the shared skill tree; no additional Muse copy is generated. Claude skill symlinks resolve to the same shared files, preventing duplicate discovery and shadow diagnostics. |

## Projection Rules

- Write `.agents/skills/` when at least one shared-skill consumer is enabled: Codex, Antigravity, Grok, Muse, VS Code/GitHub Copilot, or Copilot CLI.
- Write `.claude/skills/` when Claude Code or the Claude VS Code extension is enabled. If the shared projection is enabled, populate it with relative per-skill symlinks (`../../.agents/skills/<name>`); otherwise materialize standalone skill trees. If `.claude` itself is a user-relocated symlink, use absolute skill targets so links still resolve to this project.
- Require an uppercase `SKILL.md` in every source directory. Lowercase `skill.md` is not accepted, and having both spellings is ambiguous.
- Read each source once under the project lock and project its complete tree byte-for-byte, including hidden and nested files and executable bits. Ignore only `.git`, `.DS_Store`, and `Thumbs.db`.
- Accept additional frontmatter fields without interpreting or filtering them. Provider-specific fields therefore reach every enabled client projection unchanged.
- Reject symlinks and every other non-directory, non-regular source node without dereferencing or silently skipping it.
- Compare each enabled client skill root against the desired snapshot, including bytes, permissions, extra entries, and symlink targets. Preserve an unchanged root without staging or publication. Replace a changed root as one complete staged tree. If publishing fails, attempt to restore the previous root and report both errors if restoration also fails. Retry rebuilds from canonical sources. Direct edits and extra files in a client root are discarded on the next sync.
- Publish the shared tree before Claude links and retain the previous shared tree until Claude publication succeeds. If Claude publication fails, restore the previous shared tree so existing links remain readable, including when a skill was renamed or removed. When disabling the shared projection, replace Claude links with standalone copies (or remove Claude output) before removing their shared targets.
- Remove the entire client skill root when its projection is disabled.

### Ownership of current projection paths

Agent Layer exclusively owns `.agents/skills/` and `.claude/skills/` in an Agent Layer project. Do not install or edit skills directly in either directory. Put user-managed skills in `.agent-layer/skills/`; imported skills live in `.agent-layer/skills-imported/` and are managed through `al skills`. Every other entry in the client roots is removed during sync.

Reachable cleanup of obsolete client artifacts is retained after the v1.2.0 source boundary, including when a client is enabled later. This cleanup is independent of retired pre-1.0 conversion executors.

### Ownership of legacy projection paths

If a project uses Agent Layer, it must use Agent Layer to manage skills. `.agent-layer/skills/` and `.agent-layer/skills-imported/` are the two canonical source tiers, and the following client-side directories are claimed exclusively by Agent Layer and removed unconditionally on every `al sync`:

- `.codex/skills/` entries other than the native `.system` cache
- `.agent/skills/` (singular; legacy Antigravity location)
- `.gemini/skills/`
- `.github/skills/`
- `.vscode/prompts/`

Legacy skill cleanup never follows symlinks. If the listed directory itself is a symlink, sync removes only the link. If a parent such as `.gemini` is a symlink or file, cleanup skips that path without checking what lies beyond it, reports `LEGACY_SKILL_CLEANUP_SKIPPED`, and continues with the other legacy projections. This warning gives explicit `al sync` a nonzero exit status. Upgrade readiness checks legacy markers only in regular files under real directories.

Independent errors can still stop sync before cleanup runs. For example, a file at `.github` prevents sync from writing Copilot instructions.

The `.codex/skills/` root is shared with Codex's bundled-skill installer. Agent Layer preserves the native `.system` namespace and leaves that root in place, even when empty, so a concurrent native installation cannot be recursively removed. Upgrade readiness does not inspect that cache. Other entries in `.codex/skills/`, and any content in the other listed directories — generated or hand-authored — are removed during sync. Users who want skills surfaced through Codex, Antigravity, GitHub Copilot, or Copilot CLI must define them in one of the two canonical source tiers. The unconditional removal is intentional: it keeps the projection deterministic and prevents drift between a source and any disposable client folder.

## VS Code Settings Contract

When `[agents.vscode]` is enabled, Agent Layer writes `chat.agentSkillsLocations` inside the existing managed `.vscode/settings.json` block:

```json
{
  ".agents/skills": true,
  ".claude/skills": false,
  ".github/skills": false,
  "~/.agents/skills": true,
  "~/.claude/skills": true,
  "~/.copilot/skills": true
}
```

This makes the shared project tree explicit and prevents VS Code/GitHub Copilot from loading duplicate generated project skills from `.claude/skills/` or legacy `.github/skills/`. Personal locations remain enabled.

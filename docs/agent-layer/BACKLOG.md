# Backlog

Note: This is an agent-layer memory file. It is primarily for agent use.

## Purpose
Unscheduled user-visible features and tasks (distinct from issues; not refactors).
Maintainability refactors belong in [GitHub Issues](https://github.com/conn-castle/agent-layer/issues).

## Format
- Insert new entries immediately below `<!-- ENTRIES START -->` (most recent first).
- Keep each entry **3–5 lines**.
- Line 1 starts with `- Backlog YYYY-MM-DD <id>:` and a short title.
- Lines 2–5 are indented by **4 spaces** and use `Key: Value`.
- Keep **exactly one blank line** between entries.
- Prevent duplicates: search the file and merge/rewrite instead of adding near-duplicates.
- When implemented, remove the entry from this file.

### Entry template
```text
- Backlog YYYY-MM-DD short-slug: Short title
    Priority: Critical | High | Medium | Low. Area: <area>
    Description: <what the user should be able to do>
    Acceptance criteria: <clear condition to consider it done>
    Notes: <optional dependencies/constraints>
```

## Features and tasks (not scheduled)

<!-- ENTRIES START -->

- Backlog 2026-12-25 antigravity-local-config-dir: Add opt-in `local_config_dir` toggle for Antigravity
    Priority: Medium. Area: providers / antigravity / config
    Description: Allow `[agents.antigravity] local_config_dir = false` (default for new repos, preserving `true` on `al upgrade`) so Antigravity can share `~/.gemini` across repos like Claude, Codex, Muse, and Grok while keeping repo-specific MCP servers, permissions, hooks, and model settings isolated per repository.
    Acceptance criteria: `agy` supports standalone workspace `mcp_config.json` (without plugin tool-name prefixing or placing resolved secrets inside `.agents/plugins/`) and workspace `settings.json`, and `al agy`, `al sync`, `al dispatch`, and `al dispatch quota` work cleanly with both `local_config_dir = false` and `true`.
    Notes: Blocked on upstream `agy` (verified against `agy 1.6.4` on 2026-12-25; see `DECISIONS.md` `provider-auth-and-local-dir-boundaries`).

- Backlog 2026-11-10 muse-session-approval-rules: Use session approval rules for Muse dispatch
    Priority: Medium. Area: Muse / dispatch / approvals
    Description: Adopt client-supplied per-session command approval rules once Muse serves experimental `session/start.approvalRules`, so dispatch can stop persisting global command grants.
    Acceptance criteria: Verify served support, preserve approval-mode and native denial behavior, and retire dispatch’s persistent grants safely.
    Notes: Muse 1.4.15’s offline experimental schema explicitly says hosts refuse this field with `-32602` until served; do not send it today (#529).

- Backlog 2026-10-06 copilot-review-context: Evaluate repository context for Copilot reviews
    Priority: Low. Area: review tooling / skills / MCP
    Description: Evaluate a review-focused `code-review` agent skill and relevant MCP context so Copilot reviews can use repository-specific review guidance.
    Acceptance criteria: Assess GitHub's agent-skills/MCP review documentation, identify useful context, and demonstrate its use through review attributions or session logs before adopting a setup in separately scoped work.
    Notes: New review tooling outside #313; no skill installation or GitHub/Copilot service configuration in #350, #409, or #410. Sources: https://github.com/conn-castle/agent-layer/pull/350#pullrequestreview-5424998042 ; https://github.com/conn-castle/agent-layer/pull/409#pullrequestreview-5508021722 ; https://github.com/conn-castle/agent-layer/pull/410#pullrequestreview-5508629802 ; Docs: https://docs.github.com/copilot/how-tos/use-copilot-agents/request-a-code-review/use-code-review?tool=webui#mcp-servers-and-agent-skills

- Backlog 2026-08-25 dispatch-state-retention: Bound dispatch state and log artifact retention
    Priority: Medium. Area: dispatch / state / logs
    Description: Define a safe automatic retention policy that preserves useful completed dispatch results/history while cleaning stale lock files and bounding or archiving old dispatch state, log, and capability-cache records.
    Acceptance criteria: Dispatch cleanup removes stale zero-byte `.lock` files without affecting active work, retains a documented useful window of completed results/history, and automatically caps or archives older records so `.agent-layer/state/dispatch` and related state/log storage cannot grow without bound.
    Notes: Observed cleanup found 212 JSON dispatch records paired with 212 zero-byte `.lock` files under `.agent-layer/state/dispatch`, plus dispatch capability-cache state; make retention recoverable and safe for in-flight dispatches. Confirmed evidence expiry exists; lock-file unlinking while flocked is unsafe and is not part of that policy.

- Backlog 2026-08-17 grok-dispatch-usage: Keep Grok dispatch usage/cost events
    Priority: Low. Area: providers / grok / dispatch
    Description: Record Grok streaming `usage` events instead of dropping them in `reduceGrokEvent`, so dispatch results can report cost like Claude/Codex.
    Acceptance criteria: A completed Grok dispatch retains observed usage when the stream includes it; missing usage stays explicitly absent rather than inferred.
    Notes: Current reducer returns nil for `usage` events.

- Backlog 2026-06-30 shared-live-options: Discover reasoning-effort suggestions from harnesses
    Priority: Medium. Area: providers / dispatch / wizard
    Description: Replace hard-coded reasoning-effort suggestions with provider-backed discovery where an authoritative source is available.
    Acceptance criteria: Wizard and dispatch share reasoning metadata from harness discovery, retain explicit fallback diagnostics, and preserve custom overrides.
    Notes: Model discovery is implemented for Claude, Codex, Grok, Antigravity, and Copilot CLI. Remaining work is reasoning metadata and its model-dependent presentation; Claude initialization and Codex model/list already expose candidate capability fields.

- Backlog 2026-06-15 interactive-html-review-skill: Skill to make any HTML output file browser-commentable
    Priority: High. Area: skills / UX
    Description: A skill that turns any agent-produced HTML file (report, visualization, mockup) into a live, commentable document without leaving the terminal. Mechanic: (1) inject a small JS/CSS feedback overlay into the HTML via a script tag; (2) start a local stdlib Python server that serves the file and accepts POST batches of comments to a JSONL inbox; (3) the agent monitors the inbox via the Monitor tool, edits the HTML in response to each comment, and appends each change to a `history.json` log; (4) the page polls `history.json` every ~4 s and auto-reloads with a walkthrough tour of changes using `data-cf-change` markers. Net effect: iterating on HTML outputs feels like editing a Google Doc instead of describing changes in text.
    Acceptance criteria: User can run the skill against any `.html` output file, leave comments in the browser, and see agent-applied edits reflected in the page within ~10 s; `history.json` records each change with a timestamp; the Python server and overlay inject no external network dependencies.
    Notes: Before building, research the Codex native equivalent of this pattern (paraschopra/make-pages-interactive on GitHub is the conceptual reference; OpenAI Codex may have a first-party version). The investigation should determine whether to build from scratch, adapt an existing implementation, or provide a thin Agent Layer wrapper around a Codex-native mechanism.

- Backlog 2026-05-26 shipped-skill-update-channel: Complete verification of refreshed skills
    Priority: High. Area: skills / refresh verification
    Description: Complete the review/verification procedure for refreshed third-party and catalog skills using the existing explicit import-update channel. Tavily and development skills are now external imports; bundled Agent Layer integration skills still need review before distribution.
    Acceptance criteria: A repeatable refresh procedure identifies the reviewed upstream commit/diff, confirms license/notice preservation and local policy retention, checks positive/negative routing and repository-specific guardrails, and records verification before adopting refreshed imports or distributing changed bundled skills. Reuse existing structural validation and update commands rather than adding another update mechanism.
    Notes: Upstream detection via al skills diff, three-way policy preservation via pull/resolve, and complete-tree validation already exist in internal/skillimport and internal/skilltree and are documented in site/docs/skill-imports.mdx. docs/SKILL-DESIGN.md provides routing/evaluation guidance, but a completed refresh-specific verification procedure satisfying the remaining acceptance has not been established. Keep only that remaining work; do not restore the former bundled third-party catalog or treat structural parsing as behavioral verification.

- Backlog 2026-05-22 antigravity-slash-skill-verification: Re-verify Antigravity slash skill dispatch syntax
    Priority: Medium. Area: providers / antigravity
    Description: Re-check that `agy --print "/skill-name"` still invokes projected skills when Antigravity changes its CLI or skill behavior, especially on minor version bumps.
    Acceptance criteria: Compatibility/probe coverage catches a broken Antigravity slash-skill invocation contract before Agent Dispatch relies on it in a release.
    Notes: Official Antigravity docs say skills can be mentioned by name but do not currently guarantee slash syntax as a CLI contract.

- Backlog 2026-05-22 codex-app-server-stability: Revisit Codex App Server when it becomes stable
    Priority: Medium. Area: providers / codex
    Description: Track OpenAI Codex CLI releases and documentation for when `codex app-server` is no longer experimental, then reassess whether Agent Dispatch should switch Codex from `codex exec` final-answer output to App Server's streamed `item/agentMessage/delta` protocol.
    Acceptance criteria: A future review confirms Codex App Server stability status from official docs/local help and records whether Agent Dispatch should migrate to it.
    Notes: Current dispatch design uses stable `codex exec` despite final-answer-only assistant output because the true streaming App Server path is still experimental.

- Backlog 2026-05-22 agent-cli-compatibility-tests: Comprehensive automated compatibility testing for agent CLIs
    Priority: High. Area: testing / providers
    Description: Build a comprehensive, automated compatibility test suite that exercises each supported agent CLI (Claude Code, Codex, Antigravity, and any future providers) against the concrete assumptions Agent Layer makes — config file formats and paths, settings/hook schemas, skill discovery layout, memory file locations, MCP server registration, command/flag surface, exit codes, stdout/stderr conventions, and session/launcher behavior. The suite should run against pinned and latest CLI versions on a schedule (CI matrix) so that when a new release breaks an Agent Layer assumption, the failure is detected and attributed to a specific CLI version before users hit it. Build on the existing `al probe agy` pattern (stable JSON contract, forensic workspace, non-zero exit on failure) by generalizing it to `al probe claude` and `al probe codex`, then drive the CI matrix off probe output diffed against pinned baselines.
    Acceptance criteria: A dedicated compatibility test suite exists and runs in CI against at least Claude Code, Codex, and Antigravity; each supported assumption (config paths, schema fields, command surface, sync/launch behavior) is covered by an explicit test; the suite runs against both a pinned baseline and the latest released version of each CLI on a recurring schedule; failures report which CLI, which version, and which Agent Layer assumption broke.
    Notes: Should be cheap to extend when a new provider lands. Consider version-matrix CI (e.g., GitHub Actions matrix over CLI versions) and snapshotting expected config/output shapes. Coordinate with ROADMAP for scheduling — this is foundational reliability work, not a user-visible feature, but it directly protects user-visible features from silent breakage. The Antigravity probe (see COMMANDS.md "Run the Antigravity capability probe") is the established precedent — extend it rather than invent a parallel mechanism. Part of this work is factoring the probe pattern into a shared primitive other providers can adopt.

- Backlog 2026-05-22 refresh-marketing-readme: Refresh README and marketing copy for current features
    Priority: Medium. Area: docs / marketing
    Description: Update the repository README and public marketing page copy to sell the major features shipped since the older v0.6-era messaging, including newer launcher, skills, upgrade, wizard, sync, and Antigravity capabilities.
    Acceptance criteria: README and marketing page accurately present the current product value, name the strongest current features, and no longer read like the v0.6-era feature set.
    Notes: Identify the current marketing-page source during planning; likely includes the sibling website repo.

- Backlog 2026-05-07 codex-openai-yaml-skill-metadata: Support Codex `agents/openai.yaml` skill metadata
    Priority: Medium. Area: skills / codex
    Description: Evaluate generation or interpretation of Codex-specific `agents/openai.yaml` metadata, including UI metadata, implicit invocation policy, and tool dependencies, when a concrete skill needs it.
    Acceptance criteria: A concrete use case establishes which metadata Agent Layer should author or interpret, and the client spec and implementation support that behavior without duplicate source-of-truth files.
    Notes: Byte-exact projection of authored metadata already works through skilltree.Tree; the bundled benchmark skill includes agents/openai.yaml. The outstanding scope is metadata generation/interpretation, which docs/SKILL-CLIENT-SPEC.md still defers.

- Backlog 2026-04-26 design-space-no-cost-prefilter: Do not pre-filter design options by implementation cost
    Priority: Medium. Area: instructions / templates
    Description: Add a principle to template instructions: when presenting design options to the user, present the full design space without pre-filtering by implementation cost, migration size, or code-change effort. Lead with quality and correctness. Cost (migration size, lines touched, test surface) is a separate dimension to lay out alongside the options, not a filter that prunes them. The user picks. Likely home: extend `01_base.md` Critical Protocol rule 3 ("Stop and ask when real tradeoffs exist") with an explicit no-cost-prefilter clause, or add a sibling rule under the same section. If neither fits cleanly, consider a new "Decision presentation" subsection.
    Acceptance criteria: Template instructions state explicitly that design-option presentation must not suppress higher-quality options on cost/effort grounds, and that cost is presented as a parallel dimension; agents surface the full design space and let the user choose.
    Notes: Source: castle-steward (the project that dogfoods agent-layer), 2026-04-26. Agent suppressed cleaner schema designs because they required larger migrations. Nick's correction: "I don't like accidental schema choices driving any decision-making. We have complete control over our design and can do anything that we want. Remove all constraints you're putting on yourself and leave those for me to decide. It is your job to tell me pros and cons and ramifications, but then I get to make the final call." General agent-behavior pattern, not Nick-specific.

- Backlog 2026-04-25 codebase-cleanup-rules-6-7-8: Codify cleanup rules 6–8 into skills and agent instructions
    Priority: High. Area: skills / code quality
    Description: Codify three cleanup rules in audit/cleanup skills and coding conventions: remove unnecessary try/catch or defensive programming; remove deprecated, legacy, or fallback code; remove AI slop, stubs, larp, and unhelpful in-motion comments or replace them with concise useful comments.
    Acceptance criteria: Rules 6–8 appear verbatim (or as direct derivatives) in at least one audit/cleanup skill and in coding conventions; agents flag violations during code review.
    Notes: Source: @shawmakesmagic 8-subagent cleanup prompt (x.com/shawmakesmagic/status/2044269097647779990). Nick flagged these as strongly aligned with his existing values but underrepresented in current firmware.

- Backlog 2026-04-18 cross-provider-hook-matrix: Audit hook support across Claude Code, Codex, and Antigravity
    Priority: Medium. Area: providers / hooks
    Description: Claude Code has 8 documented hook types (SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, Notification, Stop, SubagentStop, PreCompact). Determine what equivalent hook systems exist in Codex and Antigravity — specifically session-start, pre/post-tool, and stop hooks — and identify gaps or provider-specific capabilities worth exploiting. Produce a cross-provider hook compatibility matrix in agent-layer docs.
    Acceptance criteria: Matrix doc exists in agent-layer docs listing each Claude hook type with Codex and Antigravity equivalents (or "not supported"); firmware improvements that use hooks (e.g., auto-load git context at session start, post-tool formatting) are annotated as cross-provider or Claude-only.
    Notes: Source: The Code newsletter review session, 2026-04-18. Current hook implementations in agent-layer assume Claude-specific hook names; gaps block parity improvements for Codex and Antigravity.

- Backlog 2026-04-18 dynamic-context-injection: Audit skills for `!` dynamic context injection opportunities
    Priority: Medium. Area: skills
    Description: Claude Code SKILL.md files support a `!` prefix that auto-executes a shell command and injects the output as context before the skill runs (documented in Anthropic docs under 'Inject dynamic context'). Audit existing skills for places where `!` injection could replace manual setup steps — e.g., current branch, git log, open PRs, inbox state. Also add a `!` injection example to SKILL-DESIGN.md as a design pattern.
    Acceptance criteria: Priority skills updated to use `!` injection where applicable; SKILL-DESIGN.md documents the pattern with a concrete example (e.g., `!` + gh pr diff for a pr-summary skill).
    Notes: Source: The Code newsletter review session (2026-04-18). Open questions: whether syntax works in frontmatter vs body only, and token-cost implications for large command outputs (e.g., full git log).

- Backlog 2026-04-15 audit-skill-priority-ranking: Add priority-ranked checks to audit-style skills
    Priority: Medium. Area: skills
    Description: SKILL-DESIGN.md now requires audit-style skills to order checks by impact and label them Critical → High → Medium → Low. Retrofit `audit-documentation`, `audit-tests`, and `audit-memory` to apply this ordering throughout their check lists.
    Acceptance criteria: All three audit skills have their checks explicitly ordered and labeled by priority level; highest-impact checks appear first in each section.
    Notes: SKILL-DESIGN.md updated 2026-04-15. Leverages primacy bias — agents under context pressure apply earlier checks most reliably.

- Backlog 2026-04-14 lsp-integration: LSP integration for precise code navigation in agent sessions
    Priority: Low. Area: tooling / agent capabilities
    Description: Provide Language Server Protocol access as a tool for agents working in any registered project. Enables go-to-definition, find-all-references, and call hierarchies — things grep approximates but cannot do precisely (e.g., can't distinguish a function call from a same-named variable, or find all implementations of an interface across files).
    Acceptance criteria: Agents can query an LSP for a symbol and get precise cross-file results; works for at least one language (TypeScript or Python); accessible via MCP tool or CLI wrapper from al.
    Notes: Each language needs its own server (pyright, typescript-language-server, gopls). Run on-demand rather than always-on. Grep covers most cases today — this is a quality-of-life improvement for large, complex codebases.

- Backlog 2026-04-13 magic-constant-rationale-comments: Require motivation comments on magic constants
    Priority: Medium. Area: conventions / code quality
    Description: Add a convention to the agent-layer rules (or `04_conventions.md`) that any magic constant — retry counts, timeouts, failure caps, rate limits — must include an inline comment documenting the specific observed failure or reasoning that motivated it. Example pattern: `MAX_RETRIES = 3  # 2026-03-10: saw 27 consecutive failures on email triage burning ~250K API calls — capped at 3`. Makes future decisions auditable and prevents constants from being removed by someone who does not know why they exist.
    Acceptance criteria: Convention documented in the rules or conventions file with the example pattern; scope (retry counts, timeouts, failure caps, rate limits, and similar thresholds) is explicit.
    Notes: Optional follow-up: audit the existing codebase for undocumented magic constants and backfill rationale where the reasoning is known.

- Backlog 2026-04-12 worktree-isolation-for-agent-sessions: Worktree isolation mode for risky agent coding tasks
    Priority: Medium. Area: execution / safety
    Description: Add an `al worktree` command (or session flag) that creates a fresh git worktree and isolated branch before launching an agent session. Agent work happens on the branch; changes only reach main after review. Prevents incomplete or incorrect agent runs from polluting the default branch, especially in multi-step coding tasks.
    Acceptance criteria: `al worktree <project> "<prompt>"` creates a worktree, launches the agent scoped to that directory, and prompts to merge or discard on exit; existing `al claude` sessions are unaffected.
    Notes: Inspired by Claude Code's EnterWorktree/ExitWorktree tool pattern. Known upstream issue: compaction mid-session can cause nested worktrees if CWD reconstruction is wrong — design should account for this.

- Backlog 2026-03-23 disable-client-memory-config: Agent-specific config option to disable client memory systems
    Priority: Medium. Area: config / sync
    Description: Claude and Grok are now covered. Remaining work is Antigravity (and any future client with a memory system) so users do not have to know each client's setting name. Codex `memories` is intentionally excluded (experimental and already off by default — pinning it would write a redundant key).
    Acceptance criteria: For each remaining client with a memory system besides Claude and Grok, the wizard (or config) can disable it via the correct client-specific setting; documented in README or CONTEXT.md.
    Notes: Source: claude-assistant project discovered the need while disabling memory across all agents. Each client has a different mechanism — the mapping must be maintained as new clients are added. The chosen pattern is direct `agent_specific` keys per client, not a single translated flag.

- Backlog 2026-03-21 reassess-skill-resources: Audit template skills for scripts/references/assets opportunities
    Priority: Medium. Area: skills
    Description: Now that skill sync copies subdirectories (scripts/, references/, assets/) to all clients, audit existing template skills to identify where adding scripts, reference docs, or asset files would improve skill effectiveness (e.g., validation scripts, detailed reference guides, config templates).
    Acceptance criteria: Each template skill has been reviewed; skills that benefit from subdirectories have them added; a decision is recorded on which skills are body-only vs resource-enhanced.
    Notes: Re-evaluate against current code (post-Phase 16). Antigravity now consumes the shared `.agents/skills/` tier, so resource-enhanced skills also surface there.

- Backlog 2026-03-17 reassess-memory-pruning: Observe strengthened memory-pruning approach
    Priority: Low. Area: instructions / memory
    Description: Memory pruning was strengthened: DoD now explicitly names DECISIONS.md and CONTEXT.md pruning, a "What NOT to store" section was added to 02_memory.md, and a character-budget awareness rule (~8,000 chars/~2,000 tokens per file) was added. Observe whether agents follow these guidelines and whether memory files stay lean without excessive friction.
    Acceptance criteria: Decision recorded on whether the strengthened approach is effective, needs further tuning, or should be replaced with a periodic audit trigger.
    Notes: Strengthened 2026-03-17 based on audit of research from Anthropic, OpenAI, JetBrains Research, and Letta on memory system best practices.

- Backlog 2026-03-16 conventions-entry-markers: Add insertion markers to 04_conventions.md
    Priority: Low. Area: templates / conventions
    Description: Add `<!-- ENTRIES START -->` markers to `04_conventions.md` so that users and agents can add project-specific conventions below the marker, matching the pattern used by memory files. Keep the header and preamble above the marker as managed content.
    Acceptance criteria: `04_conventions.md` template has entry markers; `al init` and `al upgrade` preserve user entries below the marker; existing conventions in deployed repos are not lost on upgrade.
    Notes: Requires an ownership policy update in `internal/install/ownership_policy.go` (the release manifest generator reuses it) to treat this file as section-aware.

- Backlog 2026-03-06 skill-line-width-warning: Warn on long lines in skill files
    Priority: Low. Area: skills / validator
    Description: Add a soft warning (not a hard error) when a skill file contains lines exceeding a character threshold (e.g., ~1000 chars). Protects against silent truncation by tools that impose per-line limits (Claude Code's Read tool truncates at 2000 chars) regardless of how skills are loaded at runtime.
    Acceptance criteria: `al doctor` emits a warning for skill files with lines over the threshold; no hard error; threshold is configurable or clearly documented.
    Notes: This is a DX/tooling concern, not an LLM performance concern — tokenization ignores line breaks. The current native skill sync path is unaffected, but future delivery mechanisms may impose different line-length limits.

- Backlog 2026-03-06 audit-security-skill: Add a security audit skill
    Priority: Medium. Area: skills
    Description: A skill that scans for dependency CVEs, code-level vulnerabilities (OWASP patterns), secrets/credentials in code, and insecure configurations, then produces a findings report.
    Acceptance criteria: Skill produces an actionable findings report with severity levels and recommended verdict groups that downstream fix workflows can consume.
    Notes: Should leverage available tools (dependency audit commands, grep-based pattern matching) rather than requiring external scanners.

- Backlog 2026-02-25 playwright-headless-parity: Evaluate headless Playwright mode without functional regressions
    Priority: Medium. Area: test automation / Playwright runner UX
    Description: Evaluate whether Playwright can run in headless mode by default without functional regressions. Headed mode is noisy and disruptive during normal development.
    Acceptance criteria: Headless and headed modes compared for behavior parity; headless made default if parity is confirmed; explicit opt-in path preserved for headed debugging.
    Notes: Keep an explicit opt-in path for headed runs for local debugging even if headless becomes the default.

- Backlog 2026-02-10 test-agents: Multi-agent test strategy and execution workflows
    Priority: High. Area: workflows/testing
    Description: Multi-agent workflow where one agent "dreams up" and documents test strategies/cases (unit/E2E/integration), while a second agent implements tests, runs them, fixes failures, and opens PRs.
    Acceptance criteria: E2E agents use tools like Playwright to actively "break things," turning failures into new tests; results are delivered as complete PRs with code and tests.
    Notes: Must distinguish between test types; requires full product access for E2E agents to explore and find edge cases.

- Backlog 2026-01-25 c3d4e5f: Auto-merge client-side edits back to agent-layer sources
    Priority: Medium. Area: config synchronization
    Description: Auto-merge client-side approvals or MCP server edits back into agent-layer sources.
    Acceptance criteria: Changes made in client configs are detected and merged back to source files.
    Notes: Needs conflict resolution strategy and user confirmation for ambiguous merges.

- Backlog 2026-01-25 deep-cluster: Aspirational ideas (low priority, kept as searchable headlines)
    Priority: Low. Area: research / aspirational
    Description: One-line headlines preserved from 2026-01-25 brainstorming (original short-slugs kept for searchability): interaction monitoring (a1b2c3d); task queue for chained ops (d4e5f6a); multi-agent chat tool (f6a7b8c); unified docs repository with MCP access (a7b8c9d); indexed/searchable chat history (b8c9d0e); per-provider conversation persistence (c9d0e1f); unified shell/command MCP for centralized allowlisting (1a2b3c4).
    Acceptance criteria: Each headline either promoted to its own 5-line entry and scheduled into ROADMAP.md, or explicitly retired with rationale in DECISIONS.md.
    Notes: Expand any single item back into its own 5-line entry only when promotion to ROADMAP looks likely.

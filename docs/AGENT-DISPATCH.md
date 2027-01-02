# Agent Dispatch

Agent Dispatch runs headless provider conversations. Each conversation has an
opaque handle; each invocation has an immutable UUID. Discovery, lifecycle,
inspection, and evidence retrieval use the same backend.

It has two surfaces over one backend. The MCP tools are the canonical
agent-facing path; the CLI is the human and scripting path. Both use the same
handles, states, result files, and cancellation semantics.

## MCP tools

Agent Layer projects a built-in MCP server, `agent-layer`, into the generated
configuration of every enabled Codex, Claude, Antigravity, VS Code, Copilot
CLI, Grok, and Muse caller. It is derived state, not a `[[mcp.servers]]` entry, and its
reserved ID cannot be taken by a user-defined server. It exposes nine tools:

Projection does not prove that a client exposes MCP tools at runtime. In
particular, the current Antigravity probe baseline accepts the generated config
but does not register its servers; use `al probe agy` before treating
Antigravity as a caller. Antigravity remains available as a dispatch target.

Muse reads the shared project `.mcp.json`, with client-specific exclusions.
Its project schema does not support required-server startup. Command grants
use workspace-scoped native rules; MCP grants use the project PermissionRequest
hook, including Agent Dispatch, without saving global MCP permissions.

Codex and Muse filter MCP subprocess environments. Their generated built-in
server definitions explicitly forward dispatch depth (`AL_DISPATCH_ACTIVE`),
the effective depth cap (`AL_DISPATCH_MAX_DEPTH`),
parent-run metadata (`AL_RUN_ID`, `AL_RUN_DIR`), development executable
selection, and the `AL_<AGENT>_API_KEY` variable names required by any enabled
agent configured with `auth_method = "api_key"`. These are launch-time values, so a later session does not inherit the
session that ran `al sync`. Muse uses depth zero when `AL_DISPATCH_ACTIVE` is
unset and no inherited cap when `AL_DISPATCH_MAX_DEPTH` is unset.

Agent-facing tool and parameter descriptions are maintained in
`internal/agentdispatch/mcpserver/tool_descriptions.toml` and embedded at build time.

| Tool | Purpose |
| --- | --- |
| `dispatch_options` | List dispatchable providers and their allowed overrides |
| `dispatch_start` | Start a conversation and return its handle and invocation_id |
| `dispatch_wait` | Block for the configured wait, then report state |
| `dispatch_fork` | Create an independent conversation from a completed invocation |
| `dispatch_continue` | Start the next invocation in a terminal conversation |
| `dispatch_steer` | Give a running invocation another prompt |
| `dispatch_cancel` | Request that provider work stop (destructive) |
| `dispatch_inspect` | Prompt state and termination-confirmation observation |
| `dispatch_output` | Bounded final-answer or event text retrieval |

`dispatch_start` accepts `agent`, optional `model`, `reasoning_effort`, `role`,
`skill`, `allowed_skills`, and `max_depth`, and exactly one of `prompt` or `prompt_file`. `dispatch_continue`
accepts `handle` and exactly one prompt source. [`dispatch_fork`](#forking-a-conversation)
also accepts an optional `from_invocation_id`. [`dispatch_steer`](#steering-a-running-invocation)
accepts exactly one of `handle` or `invocation_id` and exactly one prompt source. `dispatch_wait`,
`dispatch_cancel`, `dispatch_inspect`, and `dispatch_output` accept exactly one
of `handle` or `invocation_id`. An explicit invocation ID never follows a later
continuation. Results carry `handle`, `invocation_id`, `state`, `result_path`,
`error`, and `termination_confirmed`. A wait that returns `running` also
includes recorded `last_activity_at` and `last_output_at` timestamps when
available. `dispatch_inspect` does not return or persist caller prompt text.

Successful results are returned as `structuredContent`; the SDK also emits the
serialized text fallback required for compatibility with older clients. The
tools omit optional output schemas to keep their always-loaded definitions
small; their descriptions state the fields callers need.

### Timeouts and retention

Optional settings in `.agent-layer/config.toml` control MCP timing and how long
inactive conversations are kept:

```toml
[dispatch]
session_retention_days = 30
reservation_expiry_days = 7
mcp_wait_timeout_minutes = 30
mcp_tool_timeout_minutes = 40
```

`mcp_wait_timeout_minutes` bounds one `dispatch_wait` call: a healthy wait
blocks at most that long and then returns the current state and `condition_met`.
`mcp_tool_timeout_minutes` is a
hard server-side bound applied to every Agent Dispatch tool call, so a wedged
handler always releases the caller. Both are optional positive integers; when
omitted they resolve to 30 and 40. The tool timeout must be greater than the
wait timeout, and an invalid relationship fails configuration validation.
`session_retention_days` bounds inactive conversation mappings and confirmed
terminal evidence (default 30). Unconfirmed execution evidence is never expired.
`reservation_expiry_days` bounds how long an unstarted reservation stays
startable (default 7); see [Reservations](#reservations).
Fork checkpoints live beside the invocation in `fork-checkpoint.json`.
Ordinary conversations retain their existing state format. Older binaries
that reject unknown fields cannot read forked runs. Reconnect MCP servers
after upgrading before working with forked conversations.

Antigravity normally allows three minutes per tool call and five minutes to
connect to an MCP server and list its tools. For the built-in `agent-layer`
server, sync converts `dispatch.mcp_tool_timeout_minutes` to seconds and writes
[`timeoutSeconds`](https://antigravity.google/docs/mcp/#mcp-server-timeouts)
in `mcp_config.json`. The default value of 2400 gives each operation 40 minutes.
A setting below five minutes shortens the time available for startup and
can prevent a slow server from connecting.

Codex, Grok, and Muse read the same timeout in seconds as `tool_timeout_sec`.
Agent Layer leaves Claude Code's client-wide
`MCP_TOOL_TIMEOUT` unchanged because it affects unrelated MCP servers.

### Cancelling a request is not cancelling a dispatch

Abandoning a `dispatch_wait` request — a client-side timeout, a disconnect, or
a cancelled tool call — stops only that wait. Provider work remains active and
the same handle can be waited on again.

Only `dispatch_cancel` and `dispatch_steer` (or their CLI commands) terminate
provider work, and steering does so only when it must [stop and continue](#steering-a-running-invocation).
`dispatch_start`, `dispatch_continue`, `dispatch_fork`, `dispatch_steer`, and `dispatch_cancel` are annotated
destructive because dispatched agents can modify their environment; cancellation
is never inferred from elapsed time, silence, or a `running` result.

### Transport risk

MCP clients receive an RPC acknowledgement for `dispatch_start`,
`dispatch_continue` or `dispatch_fork`. If the transport disconnects
after the backend has started but before the client observes the response,
provider work remains active while the caller never learns its handle.
`dispatch_inspect` and `dispatch_output` can read that invocation by ID when
the ID is known; evidence remains in the [run directory](../site/docs/reference.mdx#ephemeral-artifacts-under-agent-layertmp).

`dispatch_start`, `dispatch_continue` and `dispatch_fork` honor cancellation
while waiting for the project lock and checking the provider version.
Cancellation before sync starts leaves generated files untouched. Once sync
starts, dispatch lets it finish under the lock so cancellation cannot split
the file updates or interrupt a linked worktree’s sync stamp update. The
request then stops before launching a worker. A CLI reservation that was
still unclaimed when dispatch observed cancellation remains available for retry.

Dispatch checks the request context again at the start of publication,
before writing the worker request or launching the worker. If the request
has ended, no worker launches and `dispatch_continue` keeps the conversation’s
current invocation. After that check, even before the launch call, a caller
can receive a cancellation or timeout error while the worker launches and
the agent runs.

## Commands

```text
al dispatch options [--no-live-models]

al dispatch reserve [--continue <handle>]

al dispatch start --agent <agent> [--model <model>] \
  [--reasoning-effort <effort>] [--role <role>] [--skill <skill>] \
  [--allow-skill <name>... | --no-skills] \
  [--max-depth <N>] [--reservation <handle>] [--mcp-config <path>]... \
  [--sandbox host|isolated] (--prompt <text> | --prompt-file <path>)

al dispatch wait <handle-or-invocation-id> [--condition terminal|termination_confirmed]

al dispatch inspect <handle-or-invocation-id>

al dispatch output <handle-or-invocation-id> --artifact final_answer|events [--offset <next_offset> | --tail]

al dispatch continue [--reservation <invocation-id>] [<handle>] \
  [--sandbox host|isolated] (--prompt <text> | --prompt-file <path>)

al dispatch fork <handle> [--from-invocation <invocation-id>] \
  [--sandbox host|isolated] (--prompt <text> | --prompt-file <path>)

al dispatch steer <handle-or-invocation-id> (--prompt <text> | --prompt-file <path>)

al dispatch cancel <handle-or-invocation-id>
```

`options` returns the known dispatch agents, their current availability, configured
defaults, and supported model and reasoning-effort overrides.

For headless preflight, `approvals_mode` gives the resolved `approvals.mode`
(`all`, `mcp`, `commands`, `none`, or `yolo`). Only enabled Codex includes
`linked_worktree_trust` in its agent entry. When `ready` is false, `reason`
and `fix` explain how to grant trust.

In a linked worktree, `ready` reports the same trust check as `start`. In the
main checkout, new worktrees are ready if `al sync` manages the effective
`CODEX_HOME` in the main checkout (`agents.codex.local_config_dir = true`)
or if `CODEX_HOME/config.toml` already trusts the main Git root. Sync adds the
trust entry before a worktree's first dispatch, so a linked worktree that has
not been synced yet is also ready with that managed home. A main checkout
outside Git reports `ready: true` because it cannot have linked worktrees.

Run `al inspect` to list effective instructions and skills. For skill filters, use names from `al inspect --json` where `skills[].status` is `active`. Project skills shadow same-name User Config skills. User instructions precede project instructions, with separate ordering in each scope.

Model suggestions are discovered from the installed Claude, Codex, Grok,
Antigravity, Muse, and Copilot CLI harnesses, concurrently and without sync or an
inference prompt.
Discovery uses the same project environment and provider configuration helpers
as launching an agent. Each lookup has a ten-second timeout. Claude discovery
closes stdin and drains output through graceful shutdown after its reply, an
error, or cancellation, allowing in-flight credential refresh to finish saving.
MCP returns the catalog while retaining cleanup in the background. It waits before another discovery, Claude dispatch, continuation or shutdown.
Failed lookups report their complete error once. If the caller times out or
cancels before delivery, the owner retains any later native shutdown failure.
After a successful catalog, late shutdown failures are reported by the next MCP
discovery/Claude operation or server exit.
Short-lived CLI calls and Doctor wait
for shutdown before returning. Claude's timeout bounds receiving the catalog;
a timely catalog remains valid if clean shutdown takes longer. Agent Layer kills
the direct Claude process if it is still running ten seconds after cancellation,
timeout or, in MCP and the wizard, returning its catalog. It reports the shutdown
error, which CLI options and Doctor return instead of a catalog. Launcher children
are unaffected.
Model fields report
`source: "harness"` on success; when discovery fails, they report
`source: "unavailable"`, `discovery_error`, and an empty suggestions list.
Skipped lookups report `source: "not_requested"`. No model catalog or fallback
is shipped. The `catalog` source is reserved for non-model option metadata.
Suggestions are not an exhaustive account-access guarantee: custom model IDs
and aliases remain accepted. Starting or continuing a dispatch does not repeat
model discovery. `AL_NO_NETWORK` disables live model discovery.

`al dispatch options --no-live-models` skips model lookups while retaining
version checks, availability, defaults, reasoning efforts, capabilities,
pricing and worktree trust. MCP `dispatch_options` still requests live models.

The interactive wizard queries selected providers in parallel and offers manual entry even if discovery fails. Scripted runs skip discovery. It offers Claude's models, or manual entry after the timeout, without waiting for Claude's shutdown, then waits for that shutdown before applying or exiting. Copilot
CLI uses its headless SDK protocol to list models without creating a session.
Doctor checks only enabled
harnesses with configured model overrides and reports discovery
failures or configured models absent from their lists as warnings. Neither
operation syncs as part of model discovery. Discovery may create the normal
repo-local `.agy` directory when absent, and an empty
owner-only `.codex` or `.grok-config` home when `local_config_dir = true` selects
it; it does not sync configuration or create dispatch runs.

Each explicit dispatch-options request obtains fresh results; no persistent
model cache is used. Provider-version queries also run concurrently. Launch,
sync, and dispatch start/continue/fork do not run model queries just to pass through
an explicit configuration value or use the harness default.

Before each start, continue or fork, dispatch checks the provider's `--version`
against its tested version and records it on the run. The result is cached in
`.agent-layer/state/dispatch-capabilities/cache.json`, keyed on the resolved
command's file identity, for at most one hour. A launcher that updates a
separate binary without changing itself (such as Muse's) is therefore
re-probed within an hour of the update.

`start` requires an agent and exactly one prompt source. Model and reasoning
effort are optional overrides. When omitted, Agent Layer uses its configured
value; when that is also empty, it omits the provider flag so the provider uses
its own default. `--role` is optional caller-defined workflow evidence retained
on the run record; it does not change provider selection or prompt text.
`--max-depth` (or `max_depth` in `dispatch_start`) is an optional positive
integer that caps nested dispatch depth for the conversation and its
descendants. The effective cap enforced on each operation is
`min(dispatch.max_depth, inherited cap, session cap, requested max_depth)` — it
can only tighten, never relax, repository config or an inherited parent cap.
Non-positive or invalid values fail validation (exit 64). If the caller's
current depth is already at or above the effective cap, `start` fails before
launch with exit 75 (`ExitNested`). When an explicit cap is requested or
inherited, the explicit cap (`min(inherited cap, session cap, requested max_depth)`)
is persisted on the conversation record (including reserved starts and
continuations) so every later `continue` enforces it without re-supplying
`--max-depth` and a temporary drop in repository `dispatch.max_depth` does not
permanently overwrite it. Each launched worker receives the clamped effective
cap (`min(dispatch.max_depth, explicit cap)`) via `AL_DISPATCH_MAX_DEPTH` so it
propagates across children and repositories without relaxing the launch
repository's ceiling. Conversation records that persist `max_depth` are not
readable by older binaries that reject unknown fields. Omitting `--max-depth`
with no inherited cap leaves the conversation uncapped (`max_depth` is omitted
from the session record and `AL_DISPATCH_MAX_DEPTH` is not set), preserving
repo-local `dispatch.max_depth` behavior. Interactive launches strip leaked
`AL_DISPATCH_ACTIVE` and `AL_DISPATCH_MAX_DEPTH` markers (from both the shell
and project `.env`); malformed or non-positive inherited values fail closed
with exit 75. Tools and skills stay fixed for prompt-cache stability; once a
worker is at or above its effective cap, all state-changing CLI operations
(`reserve`, `start`, `continue`, `fork`, `steer`, and `cancel`) fail immediately with exit 75,
and the MCP tools `dispatch_start`, `dispatch_continue`, `dispatch_fork`, `dispatch_steer`, and `dispatch_cancel`
return a tool error with the depth-cap message (MCP has no exit codes), while
read-only operations (`options`, `wait`, `inspect`, `output`, `quota`) remain
allowed.
`start` returns immediately after durably creating the
conversation and starting its first invocation.

`reserve` and `--reservation` are described in [Reservations](#reservations).
Without `--reservation`, `start` is unchanged.

### Session-scoped MCP servers

CLI callers can attach one or more stdio MCP servers to a single conversation
using repeatable `--mcp-config <path>` flags on `al dispatch start` (including
with `--reservation`). The MCP dispatch tools do not expose `--mcp-config`.

Each file must be a strict JSON object (`<= 1 MiB`) containing a non-empty
`"mcpServers"` map of stdio server definitions:

```json
{
  "mcpServers": {
    "workflow": {
      "type": "stdio",
      "command": "/path/to/server",
      "args": ["--session", "123"],
      "env": {
        "PATH": "/opt/venv/bin:/usr/bin:/bin",
        "WORKFLOW_TOKEN": "value"
      }
    }
  }
}
```

`"type"` is optional and, when set, must be `"stdio"`. Server names must use
ASCII letters, digits, hyphens, or underscores without leading, trailing, or
adjacent hyphens/underscores. Invalid definitions, duplicate names, collisions
with `agent-layer` or any project-configured MCP server (including normalized
tool namespaces on Claude and Muse), explicit Claude `permissions.deny`
conflicts, or supplying `--mcp-config` to an agent that does not support
session-scoped MCP servers fail before launching the provider (and before
claiming a reservation). All five dispatch providers (`codex`, `claude`, `muse`,
`grok`, and `antigravity`) support session-scoped MCP servers (`grok` and
`antigravity` run over ACP stdio so session servers stay isolated without
mutating shared provider homes). Note that Antigravity CLI ACP currently marks
`session/new` MCP tools eager against its shared 20k-token customization budget
(upstream `google-antigravity/antigravity-cli#1530`), so very large toolsets or
skill catalogs may be truncated by `agy`.

Session servers are persisted in an owner-only store outside the repository
checkout (keyed by a per-session UUID and integrity digest recorded on the
conversation mapping) for as long as the conversation can be continued. This
keeps caller environment secrets and launch commands out of the workspace while
ensuring every `continue` (including after a failed or cancelled invocation)
re-attaches identical names and definitions for prompt-cache stability alongside
existing project-configured MCP servers. Per-invocation staged server specs,
wrapper tracking files, and handshake proofs live in an owner-verified private
temporary directory so workspace-sandboxed providers cannot tamper with them
and read-only provider sandboxes remain compatible. Per-invocation staged specs
are removed once the provider exits or fails. Runtime tracking directories are
removed once termination is confirmed or during retention pruning.

When a conversation expires under `dispatch.session_retention_days`, retention
removes its definition only if the private store identifies the owning repository
and conversation. Older definitions without ownership records remain in the
cache because a mapping can be copied between checkouts.
If a start fails before saving its conversation mapping, dispatch immediately
tries to remove the new definition and reports any cleanup failure.
Concurrent conversations in the same checkout
are isolated from each other, interactive sessions, and nested dispatches; the
repository working tree is never modified.

Session servers run with the dispatch working directory (the repository root
when launched from the root, or the caller's working directory otherwise) and
receive caller-specified environment variables (including `PATH`, which is
also used to resolve bare commands). Agent billing API key variables (both
`AL_<AGENT>_API_KEY` and provider-native names) are stripped from the inherited
environment unless the server's own `--mcp-config` `env` explicitly sets them. Tools exposed by session servers are
permitted without interactive approval prompts in every `approvals.mode` without
changing approvals for any other tool. Startup or tool-discovery failures fail
the invocation with an actionable error instead of running without the server
(all providers fail before inference; Claude receives the prompt only after it
reports every required session server connected, and rejects completion if one
disconnects before the turn starts). Session
server processes are tracked in isolated process groups and terminated and
proven dead before `termination_confirmed` becomes true.

### Session-scoped skills

Callers can restrict effective skills across both scopes without modifying the shared workspace projections. This
capability is available on both the CLI (`al dispatch start`, including with
`--reservation`) and MCP (`dispatch_start`):

- **All effective skills (default):** omit `--allow-skill` / `--no-skills` on
  the CLI, or omit `allowed_skills` in MCP. Zero extra flags or overlays are
  applied.
- **No effective skills:** pass `--no-skills` on the CLI, or
  `"allowed_skills": []` in MCP. Disables all configured skills.
  Provider built-in skills remain available, except that Claude
  (`skillOverrides`) and Antigravity (`skills.json` `exclude`) filter by bare
  skill name—if a repository defines a skill with the exact same name as a
  provider built-in (for example `code-review` on Claude) and excludes it, the
  same-named built-in is also suppressed.
- **Explicit allowlist:** pass repeatable `--allow-skill <name>` on the CLI, or
  `"allowed_skills": ["a", "b"]` in MCP. Loads only the named skills.

`--no-skills` and `--allow-skill` are mutually exclusive. Unknown, blank,
whitespace-padded, or duplicate skill names, and combining `--skill <name>`
with a session skill scope that excludes `<name>`, fail fast before launch with
exit 64 (`ExitUsage`) without claiming a reservation. All five dispatch
providers (`codex`, `claude`, `muse`, `grok`, and `antigravity`) support
session-scoped skills and report `"session_skills": {"supported": true}` in
`options`.

The resolved skill scope is persisted on the conversation mapping
(`session_skills`) so every `continue` (including `continue --reservation`)
enforces it automatically without re-supplying flags; any skills added to either scope later—as well as any stale projections left in ancestor directories,
even for a previously allowlisted skill that was later removed from the effective configuration—remain excluded under an existing allowlist or empty scope.
Codex receives compact per-invocation inline `-c` overrides for existing
projections (failing with a configuration error if an oversized catalog exceeds
the 64 KiB inline argument safety limit), Muse receives native per-invocation
`-c` overrides (which Muse 1.3.0 does not accept, so session-scoped servers and
skills fail there at launch), Claude receives a per-invocation `--settings` JSON file in the
private runtime directory, and Antigravity and Grok receive private
per-invocation overlays (`--gemini_dir` and `GROK_HOME`) that symlink every
canonical home state store (`.agy/antigravity-cli/`,
`.agy/config/projects/`, and the effective Grok home's `sessions/`, `logs/`,
`memory/` — `.grok-config/` when `local_config_dir = true`, or `~/.grok/`
otherwise), register existing canonical Grok hook and policy files in the
overlay's `hooks-paths` so Grok's sandbox keeps them read-only, and keep Grok
auth at canonical `<effective-grok-home>/auth.json` via `GROK_AUTH_PATH`,
so canonical symlinked state stores (conversation history, sessions, and
credentials) persist directly in their canonical homes across concurrent runs,
sandboxes, and continuations while overlay `config.toml` and `skills.json` files
remain temporary per-invocation merged settings recreated on each launch.
Every host Grok run gets this overlay, because it also sets Grok's
[steering mode](#steering-a-running-invocation). The home's other files are
linked too. Grok replaces a linked file instead of writing through the link, so
its own changes to those files last only for that run.

`continue` uses the conversation's existing agent, model, reasoning effort,
effective `max_depth` cap, session-scoped MCP servers, session-scoped skills,
and provider context. It requires exactly one new
prompt source and returns immediately after starting the next invocation.

Headless Claude receives string entries from `[agents.claude.agent_specific.env]`
in its process environment at startup, including on continuations and reserved
invocations. Values are literal and replace inherited values, including empty
strings. The startup overlay skips Agent Layer variables, HerdR and Git
discovery variables, Claude's background wait and credential directory
selectors, `HOME`, and dynamic linker variables. Launch preflight returns
exit 65 for malformed entries before claiming a reservation or starting a
worker. Session-scoped MCP servers use the original dispatch environment.

`--prompt-file` reads the named file as the prompt. It avoids shell escaping
and command-length limits; `--prompt` remains convenient for short prompts.
Prompt sources are limited to 10 MiB, a named pipe is read until its writer
closes, and interrupting the command (or ending the MCP request) before the
prompt is read cancels the start or continuation without contacting the
provider.

### Linked Git worktrees

In a linked Git worktree (`ConfigRoot != WorkspaceRoot`), `al dispatch` runs the
provider in the linked worktree while reading `.agent-layer/` configuration,
secrets, and provider homes from the main checkout and storing durable dispatch
state under the main checkout's `.agent-layer/state/`.

- Linked worktrees run full sync on first use. Later launches and dispatches automatically refresh instruction shims and skill roots when User Config changes. Run `al sync` in the worktree to apply changes from the main checkout and refresh other generated files. Dispatch from a subdirectory reuses the canonical skill projections at the workspace root. Per-session filters and `--skill` validation use those same projections.
- **Main checkout unchanged:** When `ConfigRoot == WorkspaceRoot`, dispatch
  keeps automatic workspace sync on every `start` and `continue`.

## Isolated sandbox

All five agents support `al dispatch start --sandbox isolated` on macOS and
Linux. The default, `--sandbox host`, needs no Docker. Only the CLI accepts
`--sandbox`. Empty values are rejected. MCP `dispatch_start` always uses the host.

### Prerequisites

- Run a local Docker daemon. Agent Layer rejects `tcp://` and `ssh://` in
  `DOCKER_HOST`. Check `al dispatch options` for `sandboxes.host` and
  `sandboxes.isolated`. Each reports `supported` and a `reason` if unavailable.
  The isolated check covers only the Docker daemon, not the other prerequisites
  below. MCP `dispatch_options` omits `sandboxes`.
- Authenticate the selected provider according to `[agents.<name>].auth_method`:
  - `auth_method = "subscription"` (default): sign in to the provider on the
    host with a subscription. Native API keys and custom endpoints are rejected.
    Only the short-lived login reaches the temporary home; refresh tokens and
    other accounts stay on the host. See [Login renewal](#login-renewal).
  - `auth_method = "api_key"`: set the agent's documented `AL_<AGENT>_API_KEY`
    variable (`AL_CLAUDE_API_KEY`, `AL_CODEX_API_KEY`, `AL_ANTIGRAVITY_API_KEY`,
    `AL_GROK_API_KEY`, or `AL_MUSE_API_KEY`) in the environment or
    `.agent-layer/.env`. Agent Layer delivers the key to the container in memory
    through the bridge handshake (never via Docker arguments, `docker inspect`,
    or host disk files) and never reads or copies any stored host subscription
    login. Missing or blank keys fail before container creation.
- First use downloads the pinned provider CLI, verifies its SHA-256 and builds
  a local image independently of the host CLI. With `AL_NO_NETWORK`, missing
  artifacts cause an error. Development builds need `AL_ISOLATED_BRIDGE_BIN`
  pointing to a Linux `al` binary unless already running on Linux with the
  daemon's architecture.

### Login renewal

Agent Layer renews Antigravity, Grok and host-renewable Codex logins with
five minutes or less left. Claude uses a two-minute cutoff. Codex logins
managed externally or missing a refresh token must have more than two
minutes left. Agent Layer runs the host CLI once for renewal and checks
the login again. Fresher tokens need no host CLI.

Antigravity and Grok reject tokens in their final five minutes even without
a refresh token. Their host CLIs do not renew earlier, so a login just above
five minutes can still cross the cutoff during startup.

Launches share the renewal lock with `al dispatch quota` and allow up to one
minute for renewal, including the lock wait. Renewal sends no prompt, rejects
a known account change and adds no fallback to another login or an API key.

If the provider refuses the login, the run fails with `auth_required`. Sign in
again on the host. If renewal cannot finish, check the host CLI and network
and retry. The error leaves `failure_kind` unset.

Muse 1.5.1 sends the expired access token even with a refresh token on file
and requests sign-in instead of refreshing it. A known expiry within two
minutes requires sign-in. Muse's usual file login has no stored expiry
or refresh token, so the provider checks it at launch.

### What the provider can access

The container runs as a non-root user with a read-only root filesystem, all
capabilities dropped and `--network none`. A host proxy permits HTTPS on port
443 only to the single destination host required by the provider and its
configured `auth_method` (`api.anthropic.com` for Claude; `chatgpt.com` or
`api.openai.com` for Codex; `daily-cloudcode-pa.googleapis.com` or
`generativelanguage.googleapis.com` for Antigravity; `cli-chat-proxy.grok.com`
or `api.x.ai` for Grok; `api.meta.ai` for Muse). The workspace starts empty. The
repository, host home and host environment stay outside the container.

Built-in shell, file, web and subagent tools are disabled. Project approvals,
commands, MCP servers, instructions, memory and hooks do not apply.
**Only attach trusted servers with `--mcp-config`.** Their tools are the only
ones available, and the servers run on the host through the usual session wrapper.

Use `--allow-skill` to include specific skills, including any named by `--skill`.
Codex and Muse receive each skill's `SKILL.md` inline. Other providers load
the skills from the temporary home.
Continuation skips skills removed from the repository.

### Continuation and forking

CLI and MCP continuations and forks keep the source conversation's sandbox. The
optional `--sandbox` assertion on `al dispatch continue` and `al dispatch fork`
rejects a mismatch with exit code 64. MCP `dispatch_continue` and
`dispatch_fork` accept no sandbox.

Claude, Antigravity, Grok and Muse persist only conversation state under
`.agent-layer/state/isolated-sessions/`, one directory per conversation. Each
completed turn saves a copy of that state beside its invocation. A fork starts
from the copy in a directory of its own, so forks of one checkpoint can run
concurrently, even while the parent runs a later turn, and never see later
parent or sibling history. Cancelling or expiring one conversation leaves the
others intact. A conversation without a saved checkpoint needs another
completed turn before it can fork. A fork fails with exit code 69 if retention
removes its source invocation first.

Codex runs one ephemeral app-server thread with dynamic session tools. Upstream
Codex (`0.179.0` pinned; also verified on `0.180.0`) keeps built-in tools
disabled only on ephemeral `isolatedDynamicTools` threads and does not persist
them for `thread/resume` or `thread/fork`. To keep the isolation boundary,
isolated Codex stays single-turn: `continue`, `reserve --continue` and `fork`
fail with exit code 69 (MCP `structuredContent.exit_code: 69`). Start a new
conversation for the next turn.

Cancellation and termination checks cover every container labeled for the
invocation, including Muse's offline `muse serve` helpers.

## States

The current invocation has exactly one public state:

```text
running -> completed | failed | cancelled
```

- `reserve` creates a start reservation in `reserved`.
  `start --reservation <handle>` launches it and moves it to `running`.
  If it is cancelled or expires first, it moves to `cancelled` and the
  conversation never starts.
- `reserve --continue <handle>` creates the next invocation in `reserved`.
  `continue --reservation <invocation-id>` launches it and moves it to
  `running`. If it is cancelled or expires first, that invocation moves to
  `cancelled` and the caller can still continue the conversation or reserve
  another invocation.

Terminal states are immutable. Continuing a terminal conversation creates a
new current invocation in `running`; it does not change the previous
invocation.

| Command | `running` | `completed` | `failed` | `cancelled` |
| --- | --- | --- | --- | --- |
| `wait` | Waits for the bounded interval, then returns `running` | Returns `result_path` | Returns the failure | Returns `cancelled` |
| `continue` | Errors | Starts the next invocation | Starts the next invocation | Starts the next invocation |
| [`fork`](#forking-a-conversation) | Uses the latest completed turn if available | Branches from this or an earlier completed turn | Requires an earlier completed turn | Requires an earlier completed turn |
| [`steer`](#steering-a-running-invocation) | Delivers the prompt, or stops the run and continues with it | Errors: already ended | Errors: already ended | Errors: already ended |
| `cancel` | Requests cancellation | Errors: already completed | Retries stopping unconfirmed execution, preserving `failed` | Retries an unconfirmed stop; confirmed cancellation succeeds immediately |

`failed` means the invocation could not complete, for example because of a
provider, authentication, network, process, or response error. `cancelled`
means a caller requested cancellation. Neither state proves execution has
stopped. Continuation requires termination confirmation and sufficient provider
conversation or prompt delivery evidence.

Muse dispatch remains available in every approvals mode. Outside `yolo`, it
retains native approvals and disables the approval judge. Sync projects the
selected command and MCP grants; unmatched actions retain native prompting. A
new approval request, including one from a subagent, fails the invocation and
triggers provider termination. Host dispatch reads these requests from its own
`muse serve` session. Isolated Muse runs `muse exec`, so a read-only `muse serve`
observer checks `approval/listPending` for it. Ordinary tool progress does not
imply a blocked run.

No one can answer a question from a dispatched run, so Muse is not offered its
`request_user_input` tool. Isolated Muse receives
`--disable-request-user-input`.

Only one invocation may run for a conversation at a time. Concurrent
`continue` calls cannot start duplicate work: one may succeed and the others
must fail without contacting the provider.

When `wait` returns `running`, the provider invocation is unchanged. Call
`wait` again with the same handle until it returns a terminal state.

## Output

Every successful command writes exactly one JSON object to standard output.
Diagnostics go to standard error. Field names and state values are stable API
values.

Once started, the background worker writes its own diagnostics to
`.agent-layer/state/runs/<invocation_id>/worker.log`, for CLI and MCP calls
alike. With `local_config_dir = true`, check it for a warning that an inherited
`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `GROK_HOME`, or `MUSE_SESSIONS_DIR` redirected
provider storage away from the repository.

Both `al dispatch options` and MCP `dispatch_options` include `agents[].pricing`.
Check `pricing.provider_reported` independently of the estimate list. When true
(Claude and Grok), dispatch prefers the provider's USD cost when supplied.
Grok can return `costUsdTicks` even for an unlisted model. If Grok omits it,
only listed models have a fallback estimate.

`pricing.kind` describes coverage independently of availability and `model.suggestions`.

- `provider_reported` (Claude) uses the provider's USD cost across model aliases.
  `models` is empty because no table lookup is needed.
- `estimated_api_equivalent` (Codex, Antigravity, Grok, Muse) lists every model ID
  in the embedded pricing table in sorted order under `models`. Match IDs
  exactly after stripping one leading `openai/` for Codex only.
  Muse lists Standard mode models with published Meta Model API rates.
  Subscription-only `muse-wonder-full-1.0` is excluded.
- `unavailable` has an empty `models` array and a `reason`.

Coverage does not guarantee a turn will return `cost_usd`. That depends on
the actual model and usage data the provider returns.

Example CLI output with the model lists shortened:

```json
{
  "approvals_mode": "all",
  "agents": [
    {
      "agent": "codex",
      "available": true,
      "fork": {
        "supported": true
      },
      "isolated": {
        "continue": {
          "supported": false,
          "reason": "isolated Codex conversations are single-turn; upstream Codex requires an ephemeral isolatedDynamicTools thread to disable built-in tools and does not persist it for continuation"
        },
        "fork": {
          "supported": false,
          "reason": "isolated Codex conversations cannot fork; upstream Codex requires an ephemeral isolatedDynamicTools thread to disable built-in tools and does not persist rollouts for forking"
        }
      },
      "pricing": {
        "kind": "estimated_api_equivalent",
        "provider_reported": false,
        "models": ["gpt-6.3-astra"]
      },
      "model": {
        "supported": true,
        "configured": "gpt-6.3-astra",
        "suggestions": ["gpt-6.3-astra"],
        "allow_custom": true
      },
      "reasoning_effort": {
        "supported": true,
        "configured": "medium",
        "suggestions": ["low", "medium", "high"],
        "allow_custom": true
      },
      "session_mcp_servers": {
        "supported": true
      },
      "session_skills": {
        "supported": true
      },
      "linked_worktree_trust": {
        "ready": true
      }
    }
  ],
  "reservations": {
    "start": true,
    "continue": true
  }
}
```

CLI `options` includes `reservations` advertising support for start and
continuation reservations; MCP `dispatch_options` omits it because reservations
are CLI only. Known but unavailable agents remain present with `available: false` and an
`unavailable_reason`. Unsupported overrides have `supported: false`; callers
must omit those flags. `session_mcp_servers.supported` reports whether an agent
accepts `--mcp-config` session-scoped MCP servers, and
`session_skills.supported` reports whether an agent accepts session-scoped skill
filtering (`--allow-skill` / `--no-skills` / `allowed_skills`). All five
dispatch agents (`codex`, `claude`, `muse`, `grok`, and `antigravity`) report
`supported: true` for both.

Each agent's `fork` reflects the installed host CLI. Its `isolated.continue` and
`isolated.fork`, in both CLI and MCP options, reflect the pinned isolated
provider release instead, with a `reason` when unsupported. Only Codex reports
them as unsupported.

`start` and `continue` return:

```json
{
  "handle": "abc123",
  "invocation_id": "11111111-1111-4111-8111-111111111111",
  "state": "running",
  "termination_confirmed": false
}
```

A fork returns the same fields plus `forked_from` with the selected source handle and invocation ID.

`wait` returns a `running` object when its bounded interval expires
before the invocation reaches a terminal state. The CLI waits eight minutes;
`dispatch_wait` waits `dispatch.mcp_wait_timeout_minutes` (30 by default).
When available, `last_activity_at` is the UTC timestamp of provider startup or
the most recent normalized stream event, and `last_output_at` is the UTC
timestamp of the most recent answer event. While a provider streams only
progress events, such as text deltas, the recorded `last_activity_at` is
refreshed at most once per second, so it can trail the latest event by up to a
second. These are observations, not a health check: absence of new events does
not prove a provider has stopped working.

`wait` on a completed invocation returns:

```json
{
  "handle": "abc123",
  "state": "completed",
  "result_path": "/absolute/path/to/result.md"
}
```

The Markdown result is written atomically before the invocation becomes
`completed`. Each invocation has its own immutable result file. A completed
invocation without a readable result file is invalid and must be reported as
an error rather than as completed.

`wait` on a failed invocation returns:

```json
{
  "handle": "abc123",
  "state": "failed",
  "error": "Provider authentication failed",
  "failure_kind": "auth_required"
}
```

When a failure comes from a structured, deterministic provider authentication
check — ACP JSON-RPC `-32000`, HTTP 401 RPC errors, or interactive-only auth
negotiation, Codex `unauthorized` or HTTP 401 turn errors, host Muse
`authRequired` turn errors, pre-launch fresh-login checks on Codex/Claude/Muse,
or Claude's structured `"error": "authentication_failed"` stream event — the run
record persists `failure_kind: "auth_required"` and `wait`, `inspect`, `output` (when an output
artifact is available), CLI JSON, and MCP responses all report the same field.
Non-authentication failures and non-failed states omit `failure_kind`.

`wait` on a cancelled invocation, or a repeated successful `cancel`, returns:

```json
{
  "handle": "abc123",
  "state": "cancelled"
}
```

## Waiting and idempotency

`wait` is the agent synchronization operation. It blocks for its bounded
interval — eight minutes on the CLI, `dispatch.mcp_wait_timeout_minutes` for
`dispatch_wait`. Its default condition is a terminal outcome. Select
`condition="termination_confirmed"` in MCP or `--condition termination_confirmed`
on the CLI to wait for stop confirmation, including after cancellation. A timeout
returns the current state with `condition_met=false`; it never establishes
termination. A handle is resolved once per wait; an invocation UUID always
addresses that invocation, even after a continuation.

`termination_confirmed` becomes true only after submission is fenced (or legacy
submitters are proven gone) and the owned provider process and group have stopped.
The timestamp and proof are persisted. A crash between provider start and identity
publication remains explicitly uncertain. Confirmation says nothing about reverting
edits or finishing external jobs the provider started.

CLI and MCP results and inspections report two more facts per invocation.
`prompt_delivery` is `not_delivered` only after a confirmed stop with proof
that the prompt never reached handoff. Evidence of a turn gives `delivered`.
All other cases, including pending launches and interrupted writes, give `unknown`.
`resumable_session_confirmed` means the provider conversation is known. A
locally assigned Claude or Muse ID alone does not confirm a session.

After `termination_confirmed=true`, ordinary and reserved continuations resume
a confirmed conversation. A first turn with proven non-delivery can retry fresh
on the same handle, using the newly supplied prompt. This includes ACP setup
failures before `session/prompt`, even after `session/new`, fresh Claude
invocations that fail, exit or are cancelled before any of the prompt is
written, such as when a required session MCP server cannot start, and fresh Claude
invocations that fail immediately with structured `"error": "authentication_failed"`
and a terminal error `result` (`is_error: true`, `subtype: "success"`) before
any model turn, streaming output, tool activity, or usage. With missing default
login files, dispatch can stop before launch on a Codex login or configuration
check failure, a signed-out Claude status, or a missing Muse file in file-only
mode. Fix the configuration or sign in, then continue the handle. Other login
errors after handoff cannot establish non-delivery.

Without either recovery path, continuation fails with exit 87 even after
cancellation. MCP operation errors include numeric `structuredContent.exit_code`,
`isError=true` and diagnostic text. A failed invocation returned by
`dispatch_wait` remains a structured outcome.

Dispatch requires a structured terminal result, a final answer, a consistent
conversation ID, successful provider exit, and proof that its process group
has stopped. After terminal evidence, stdout closure, or provider exit, shutdown
and output draining have a five-second bound; expiry fails the invocation and
terminates its owned process group. Surviving descendants are also terminated
after normal leader exit. Termination signals a group only while the captured
leader identity still matches or, after that leader is a zombie, descendants
still reserve the ID; a reused leader is never signalled. The worker reaps the
leader with a non-blocking wait rather than a background `cmd.Wait` goroutine,
so unproven termination cannot leak a blocked waiter. Output is drained
independently of process waiting so inherited pipes cannot hide that exit.
Failure to prove termination retains the active claim rather than permitting
overlapping work. The group-termination grace and proof windows are separate
from the process/I/O shutdown deadline.

Muse can complete a turn while a background command, workflow or subagent is
still running, then start another turn to report the result. Dispatch waits for
that turn in the same session and takes its answer. An empty final answer fails
the invocation. Muse does not announce the next turn, so host dispatch also waits
up to one second after a turn that used tools or ended without an answer.
Host dispatch waits for background work without a limit: a command that never
ends, such as a dev server, keeps the invocation running until it is steered or
cancelled. Meanwhile the `events` output has the answer that Muse already gave.

Claude can report a successful result while a task it started, such as a
background command or subagent, is still running. Dispatch records that answer
but waits for a terminal `task_notification` or `task_updated` record and
Claude's later result; the earlier result does not start the shutdown grace.
Terminal updates clear the task even if Claude omits the notification; updates
whose status is `pending`, `running`, or `paused` keep it outstanding. If the
stream ends first, the latest successful result is the final answer unless a
tracked task reported `stopped`, `killed`, or `failed` after it. In that case,
dispatch fails rather than returning the earlier answer as success; a later
successful result can acknowledge the task failure or report recovery.

Dispatch sets `CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS=0`, removing Claude's idle
wait limit for background subagents and workflows. A subagent or workflow that
never ends keeps the dispatch running until it is cancelled. Claude's separate
Bash exit grace still applies: with stdin closed and no subagent or workflow
keeping the session open, Claude can stop background Bash about five seconds
after its result, even with this override. Run commands whose completion is
required, such as `make ci`, in the foreground.

If the worker and leader have died but descendants survive, automatic recovery
retains the claim and reports the group ID. Inspect the saved run evidence and
the surviving processes to establish ownership before manually stopping any of
them; never signal a group based solely on its numeric ID. Once the owned group
is gone, another `wait` reconciles the abandoned run. A verified different start
identity for a replacement group leader proves ID reuse, allowing recovery
without signalling the unrelated group. This relies on the
[POSIX process-ID reuse guarantee](https://pubs.opengroup.org/onlinepubs/009696699/basedefs/xbd_chap04.html#tag_04_12).

This shutdown bound is not an idle-work timeout. In particular, Antigravity may
save a planner response while withholding its structured terminal result until
managed background tasks end. A saved transcript is not a completed dispatch.

`cancel` succeeds immediately for confirmed cancellation. For unconfirmed
cancelled or failed invocations it retries termination when process ownership
can be verified. It preserves an existing failed outcome; detailed proof and
attempt errors remain private run evidence.

`start`, `fork` and `continue` must durably reserve their work before contacting the
provider. A new `start` or `fork` invocation cannot become eligible to contact the
provider until its complete handle response has been written. If a `continue`
response is interrupted, the caller uses the already-known handle with `wait`
instead of repeating `continue`.

## Steering a running invocation

Use `al dispatch steer` or MCP `dispatch_steer` to redirect running work.
The response keeps the `handle` and includes the usual `state` and
`termination_confirmed` fields. Wait on the returned `invocation_id` for the
answer. The JSON field `delivery` tells you which invocation received the prompt.

- `native` keeps the invocation ID. Claude accepts a write to the open turn.
  Codex, Antigravity, Grok and Muse have up to 30 seconds to acknowledge the prompt.
- `continuation` returns a new invocation ID. Dispatch cancels the old invocation,
  waits up to 30 seconds for confirmed termination, then continues with the same
  settings in the old invocation's directory. Unfinished work stops and existing
  edits remain.

| Provider | How steering works |
| --- | --- |
| Claude | Native until only background tasks remain. Steering then stops those tasks and continues. A prompt that just misses the turn runs as another turn, whose answer replaces the first. |
| Antigravity | Native. The newest prompt owns the answer. |
| Grok | Native. The private config sets `[ui] follow_up_behavior = "steer"`. The answer can include earlier text from the same turn. |
| Codex | Native on the host, through app-server `turn/steer`. Isolated Codex cannot be steered because it takes no mid-turn prompts and cannot resume. |
| Muse | Native on the host, through `muse serve` `turn/steer`, until only background work remains. Steering then stops that work and continues. A prompt that arrives while Muse writes its answer runs as another turn, whose answer replaces the first. A prompt that arrives after the answer, just before the turn ends, is reported as uncertain; Muse 1.3.0 and 1.5.5 do not read it. Isolated Muse always uses a continuation. |

A prompt that the provider refuses as invalid, that Muse rejects, or that was
never written, also uses a continuation. Codex and Muse refuse as invalid only a
prompt that is too long, which a continuation could not deliver either, so
steering fails and the run keeps going.
After any other provider error, delivery is uncertain and the run is left alone.
Dispatch stops a run only after confirming its original prompt
and resumable session, and that the continuation passes its launch checks. It
continues only the invocation it stopped. If another caller continued first,
steering fails.

| CLI exit | Meaning and recovery |
| --- | --- |
| 64 | Supply one selector and one prompt source. Shorten a prompt that is over Muse's limit. |
| 65 | The worker's socket directory or a runtime parent failed the ownership or `0700` check. Dispatch sent nothing. |
| 69 | A reservation, finishing, cancelled, ended or non-resumable run cannot be steered. Retry shortly during startup. If delivery is uncertain, inspect the invocation before retrying. |
| 70 | Termination was unconfirmed. Wait for `termination_confirmed` before using `continue`. |
| 75 | The caller reached its dispatch depth cap. |

If the continuation fails to start, `steer` reports the `continue` exit code.
MCP reports errors in `structuredContent.exit_code`. The worker removes its private
Unix socket on exit. Cancellation waits for any prompt write in progress (up to
30 seconds), so no write starts after cancellation is recorded.

Avoid steering a [benchmark](BENCHMARK.md) attempt. Its billing check expects
one successful provider result per run.

## Reservations

Reservations let callers allocate a conversation name before starting, or
reserve the next invocation of an existing conversation before continuing. A
repeated launch is rejected, so an at-least-once workflow step cannot launch
the same retained reservation twice. They are CLI only: no MCP tool exposes
them, and agents using MCP should use `dispatch_start` and `dispatch_continue`.
`al dispatch options` advertises CLI reservation support under
`"reservations": {"start": true, "continue": true}`.

```text
al dispatch reserve
al dispatch start --reservation <handle> --agent <agent> ... (--prompt <text> | --prompt-file <path>)

al dispatch reserve --continue <handle>
al dispatch continue --reservation <invocation-id> [<handle>] (--prompt <text> | --prompt-file <path>)
```

### Start reservations

`reserve` durably creates an invocation in the `reserved` state, with an Agent
Layer generated handle and invocation ID, and launches nothing. It returns:

```json
{
  "handle": "small-blue-relay",
  "invocation_id": "11111111-1111-4111-8111-111111111111",
  "state": "reserved",
  "termination_confirmed": false,
  "reservation_expires_at": "2026-10-02T12:00:00Z"
}
```

The caller records the `handle`, then starts it with
`start --reservation <handle>`, passing the normal launch arguments. Callers
never choose identifiers: a reservation selector that Agent Layer did not
return fails without launching. The `invocation_id` remains available for
tracking an exact invocation; it is not accepted by `start --reservation`. A
repeated start recognizes the original reserved invocation even after the
conversation has been continued (including when a continuation reservation is
pending or completed). After retention removes the reservation, its
three-word handle can be reused. A retry of that old handle could then start a
different reservation, so callers must stop retrying before retention ends.

### Continuation reservations

`al dispatch reserve --continue <handle>` checks ordinary continuation
eligibility and durably creates a `reserved` continuation invocation for
`<handle>`, returning the same JSON shape (`handle`, `invocation_id`,
`state: "reserved"`, `termination_confirmed: false`, `reservation_expires_at`)
without launching anything.

- **Idempotency**: Calling `reserve --continue <handle>` while an unexpired
  pending continuation reservation already exists for `<handle>` returns that
  existing reservation rather than creating another or stranding the
  conversation.
- **No disturbance while pending**: While a continuation reservation is pending,
  `wait`, `inspect`, and `output` addressed by `<handle>` continue to report the
  conversation's latest launched invocation. Address the pending reservation
  directly by its `invocation_id` with `wait`, `inspect`, `output`, or `cancel`.
- **Exclusivity**: While a continuation reservation is pending, competing
  `continue` calls that do not target that reservation are refused without
  launching anything.
- **At-most-once launch**: Launch the reservation with
  `al dispatch continue --reservation <invocation-id>` (optionally also passing
  `<handle>` to verify conversation ownership) and the prompt source.
  Continuation eligibility is re-checked at launch; failures before claiming
  leave the reservation startable. Concurrent launches are serialized so at most
  one starts. Every later launch of that retained reservation — including after
  later continuations — fails with exit 82 and launches nothing.
- **Cancel, expiry, and crashes**: Cancelling an unstarted continuation
  reservation (`al dispatch cancel <invocation-id>`) or letting it expire
  launches nothing and returns the conversation to a continuable state. A launch
  interrupted by a crash is never relaunched under the same reservation. Once
  termination is provable, it resolves to a failed invocation. Another
  continuation requires a usable provider session ID or proof that the
  prompt was never handed off. A crash between provider
  launch intent and process identity publication leaves termination uncertain
  and the launch fenced, matching ordinary dispatch recovery.

### Launch, expiry, and exit codes

The first launch that reaches a reservation runs it through the normal
intent-before-start protocol and returns the normal start or continue result.
Concurrent launches are serialized under the lock, so at most one launches.
Replaying an already-claimed start reservation returns exit 82 once
`start --reservation` reaches reservation lookup. It reads the prompt first,
so a missing prompt file can produce a prompt error. Replaying a retained,
already-claimed continuation reaches reservation lookup before reading the
prompt and can report exit 82 even if the original prompt file is gone.
A launch interrupted mid-launch is resolved by the normal
launch recovery (for example `failed` with unknown provider acceptance) and is
never relaunched. This guarantees at-most-once launch while the reservation is
retained, not eventual execution: a crash after claiming can leave a failed
invocation that never contacted the provider. For a start reservation, inspect
the failed invocation before starting a new conversation; continuation may be
unavailable.

`inspect`, `wait`, `output`, and `cancel` accept a reservation's invocation ID
(and for start reservations, its handle). `inspect` reports `reserved` and
`reservation_expires_at`. `wait` on an unstarted reservation waits for the
bounded interval like any other nonterminal invocation, but its timeout result
reports `reserved` rather than `running`, with `condition_met: false`. `cancel`
retires an unstarted reservation as `cancelled` with confirmed termination,
without launching. `continue` rejects a live start reservation that never started
(exit 86), and reports exit 81 or 83 if it expired or was cancelled before launch.

A reservation that is not started within `dispatch.reservation_expiry_days`
(default 7) is retired as `cancelled` with the error `reservation expired
before it started`. Retired reservations never launch and are removed by
normal `session_retention_days` retention, counted from retirement. An unexpired
pending continuation reservation prevents its conversation from being pruned by
retention. Retention also applies to a started reservation: once its invocation
ended longer ago than the retention window, even while later continuations keep
the conversation, a repeat launch fails with exit 80.

`start --reservation` and `continue --reservation` fail with exit codes 80–83
when lookup of their selected reservation fails (`continue --reservation` checks
the selected continuation reservation and returns 80 if given a start
reservation's ID). `continue` and `reserve --continue` also return exit 81 or 83
when targeting a conversation whose unstarted start reservation expired or was
cancelled, and exit 86 when targeting a live unstarted start reservation;
`continue`, `reserve --continue`, and `continue --reservation` return exit 87
when delivery is uncertain and no resumable provider session is confirmed. None
of them launches anything:

| Exit code | Commands | Meaning |
| --- | --- | --- |
| 80 | `start --reservation`, `continue --reservation` | Not found: the selector names no matching reservation, for example a typo, an invented or empty value, the wrong reservation kind or conversation handle, a non-reservation target, or a reservation already removed by retention. |
| 81 | `start --reservation`, `continue --reservation`, `continue`, `reserve --continue` | Expired: the reservation expired before it started (`continue --reservation` reports the selected continuation reservation; `continue` and `reserve --continue` report an expired unstarted start reservation). It never launched and never will; reserve again. |
| 82 | `start --reservation`, `continue --reservation` | Already started: this reservation has claimed its one launch. Inspect it before taking further action; nothing new was launched. |
| 83 | `start --reservation`, `continue --reservation`, `continue`, `reserve --continue` | Cancelled: the reservation was cancelled before it started (`continue --reservation` reports the selected continuation reservation; `continue` and `reserve --continue` report a cancelled unstarted start reservation). It never launched and never will. |
| 86 | `continue`, `reserve --continue` | Never started: continuation targeted a live reserved conversation whose first invocation never started; launch it with `start --reservation`. |
| 87 | `continue`, `reserve --continue`, `continue --reservation` | No confirmed session or safe fresh retry. Inspect the previous invocation before starting a new conversation. This includes a reserved start interrupted between the launch claim and recording the conversation. |

Other failures keep the ordinary dispatch exit codes. A launch that fails
before it claims the reservation, for example because the agent is disabled
or unavailable or continuation eligibility no longer holds, leaves the
reservation startable.

## Public surface

There is no public fanout resource. Parallel work consists of independent
conversations, each with its own handle, state, result, cancellation, and
resumability.

`inspect` returns promptly with state, activity timestamps, and termination
confirmation. Process identities and proof details remain private. `output`
retrieves bounded UTF-8 text for `final_answer` or `events`; events can contain
partial output from failed or cancelled runs. Reads return at most 65,536 bytes.
Use `offset` (`--offset` on the CLI) with the returned `next_offset` to page
forward, or `tail: true` (`--tail`) to retrieve the last page of late evidence.
Offset and tail cannot be combined. `offset`, `next_offset`, and `size_bytes`
are byte positions; continue while `next_offset < size_bytes`. Pages preserve
UTF-8 rune boundaries, but JSONL records may span pages and need assembly.
Use the same exact `invocation_id` and artifact for every page; a conversation
handle can select a later invocation after continuation. Fetching another page
does not require continuing the provider conversation.
`truncated` indicates a remaining suffix, or an omitted prefix on a tail read.
Tail is a diagnostic excerpt rather than a complete read. Reaching the current
end of live events does not establish completion; use wait or inspect for state.
Output also reports invocation `state`, optional `failure_kind`, and
`termination_confirmed`; captured answers and provider completion events from a
failed run remain partial evidence.
`final_answer` stays available only for a completed invocation. Missing,
unreadable, invalid, or unavailable output fails explicitly.

Terminal responses from `al dispatch wait` and `al dispatch inspect`, including
their MCP equivalents, can include a `usage` object for that invocation.
After cancellation, collected usage may appear once the worker finalizes its
evidence. When a workflow reports a counter for only some turns or models, that
counter is omitted from the invocation total.

| Field | Meaning |
| --- | --- |
| `model` | Effective model, when known. Omitted when the invocation uses multiple models. |
| `input_tokens` | Uncached input tokens, excluding cache reads and cache creation as described below. Omitted when a required cache count is unavailable or subtraction would give a negative count. |
| `cached_input_tokens`, `cache_creation_tokens` | Cache reads and cache creation, respectively. |
| `output_tokens`, `thinking_tokens` | Output tokens include thinking tokens. When available, `thinking_tokens` reports the thinking portion of that output. |
| `provider_cost_usd` | USD cost reported by the provider, when available. |
| `estimated_cost_usd` | API-equivalent estimate from Agent Layer's pricing table. Subscription billing is separate from this estimate. The estimate is omitted when model pricing or sufficient token evidence is unavailable. |
| `cost_usd`, `cost_kind` | The preferred cost and its provenance. `provider_reported` takes precedence over `estimated_api_equivalent`. Both fields are omitted when neither cost is available. |

Token counts are omitted when unavailable. An explicit zero is preserved except
for Codex's cache-write placeholder.
Claude and Grok report their own cost. Codex, Antigravity, and Muse costs are
API-equivalent estimates.

Muse subtracts `cached_tokens` from the reported input total to get
`input_tokens`. Missing or inconsistent counts leave both `input_tokens` and
the cost estimate omitted.
Automatic cache writes use the ordinary input rate, so Muse omits
`cache_creation_tokens`. Estimates use [Meta Model API Standard rates](https://dev.meta.ai/docs/pricing-rate-limits).
The table's `effective_from` dates document the rates. Dispatch uses the
embedded rates without applying historical promotions such as Ember 1.1's
free period through December 15, 2026.

For Muse Ember 1.0, requests above 200,000 input tokens including cache reads
use higher rates for the entire request. When the run reports one call per
model, dispatch prices each model at its exact tier. Otherwise, an Ember 1.0
total above that threshold may span requests, so dispatch uses the midpoint
of the two estimates.

Usage is saved with the invocation. A Codex continuation reports the increase
in session counters during that invocation. When the Codex cache-write count
is missing, zero, or negative, `input_tokens` is the input total minus cached
input and `cache_creation_tokens` is omitted. When Codex reports a positive
cache-write count, `input_tokens` excludes it and `cache_creation_tokens`
reports it. If no request reports a positive cache-write count, the cost
estimate uses the midpoint of the range between uncached input and
cache-creation rates. Codex records normalized by earlier builds may still
show `cache_creation_tokens: 0` and omit `input_tokens` when inspected.

Claude Code 2.1.305 and earlier report only session totals, so their
continuations omit `usage`. Invocations recorded before usage collection and
runs without usable telemetry also omit `usage`. Previously saved usage may
omit `model` when the record cannot establish a single model for the totals.

Agent Layer v1.9.0 rejects invocation records saved with normalized usage.
Use a build that supports normalized usage to inspect those invocations or
continue their conversations. Save any needed results before rolling back.

The MCP surface exposes `options`, `start`, `wait`, `continue`, `fork`, `steer`, `cancel`, `inspect`,
and `output` with the `dispatch_` prefix. `reserve`, `start --reservation`,
`--sandbox`, and the `sandboxes` options field are CLI only.
`al dispatch mcp-server`, which serves those tools over stdio, is a hidden entry
point for generated client configuration, not a public command.

## Subscription login expiration

In `full` and `summary`, `al dispatch quota` reports `login_expires_at` (RFC 3339
UTC) when the latest credential gives a deadline for signing in again. This
includes renewed credentials and `no_usage` or `login_expired` results. Unknown
deadlines are omitted. Check `status` and `reauth_required` for early revocation.

With a refresh token, only Claude exposes a deadline (`refreshTokenExpiresAt`,
when recorded, or the access token's `expiresAt` if that is later). It can
survive token removal on a `loginEnded` record.
For the other providers, a renewable login omits the field.

Without a refresh token, the deadline is the token's own expiry when known.

- Claude uses `expiresAt`. Externally supplied `CLAUDE_CODE_OAUTH_TOKEN` is excluded.
- Codex uses the access token's JWT `exp` claim.
- Antigravity uses `expiry` and Grok uses `expires_at`.
- Muse uses `expires_at` or, if absent, JWT `exp`. Keychain logins are excluded.

## Forking a conversation

Use `al dispatch fork <handle>` or MCP `dispatch_fork` to give a new prompt
to an independent child. Supply the source handle and exactly one of
`prompt` or `prompt_file`. Each call returns a new handle and invocation ID.
Wait for the child to learn whether the native fork and the prompt succeeded.
The child's results include `forked_from.handle` and
`forked_from.invocation_id`, including on subsequent continuations.

By default, Agent Layer selects the latest completed invocation under a short
mapping lock. A running continuation can keep working. Its pending prompt and
partial answer are excluded. If completion falls between two calls, the
defaults can differ. **Pin the same completed invocation for every sibling**
with `--from-invocation` or MCP `from_invocation_id` for identical history.

```bash
al dispatch fork "$handle" --from-invocation "$id" --prompt "Review the API."
al dispatch fork "$handle" --from-invocation "$id" --prompt "Review the tests."
```

- The source must have a durable provider session and a completed,
  termination-confirmed invocation with a recorded checkpoint. The first
  in-flight turn has none. A different handle's invocation, an expired
  record or an unavailable provider checkpoint fails. Complete another turn
  after upgrading to establish a checkpoint for an older conversation.
  The latest confirmed completion stays available while the handle is
  retained. Older checkpoints follow normal evidence retention.
- Forks accept no settings overrides. They inherit the provider, sandbox, model
  and reasoning settings, skill allowlist, session MCP definitions, depth cap,
  original workspace and selected turn's working directory. An unset provider
  default stays unset. Current trust, availability and tighter depth limits
  still apply. A role or skill invocation belongs to its original request.
  CLI `--sandbox` only asserts the source's sandbox. See
  [Continuation and forking](#continuation-and-forking) for isolated forks.
- Children own their provider sessions, cancellation, usage, evidence and
  continuation history. They share the working tree, external services and
  account quota. Coordinate conflicting writes separately. Account limits and
  prompt caching remain under provider control. An isolated child has its own
  empty workspace and session directory.
- Check each agent's `fork.supported` and optional `fork.reason` in
  `dispatch_options` or `al dispatch options`, or `isolated.fork` for an
  isolated conversation. This reports provider support,
  not the health of any particular checkpoint. Agent Layer uses native
  operations only. There is no transcript replay or fallback to a fresh start.

### Fork measurements

Measured December 22, 2026 on Linux x86-64 with a Ryzen 5 7640HS and
in-memory session storage. The versions shown are the minimums enabled
for forking. All times are milliseconds. A dash means unmeasured.

| Provider | Native boundary | Offline median / p95 | Live fork RPC | CLI acknowledgement (two children) | CLI through completed answer (same order) |
| --- | --- | ---: | ---: | ---: | ---: |
| Claude Code 2.1.355 | `--resume --fork-session --session-id` with `--resume-session-at` assistant UUID | 111.76 / 120.41 | — | 7 / 109 | 2,326 / 2,327 |
| Codex 0.179.0 | app-server `thread/fork` with `lastTurnId` | 12.65 / 21.98 | — | 10 / 111 | 3,835 / 3,633 |
| Antigravity 1.6.2 | ACP `session/fork` with `_meta.jetbrains.air.fork.messageId` | — | 726.1 | 14 / 112 | 4,344 / 3,835 |
| Grok 1.0.25 | ACP `_x.ai/session/fork` with `targetPromptIndex` | 0.41 / 0.63 | 10.1 | 10 / 111 | 9,361 / 3,532 |
| Muse 1.5.1 | MSP `session/fork` with `cutPoint.lastTurnId` | 260.27 / 281.27 | 1,003.2 | 12 / 111 | 7,053 / 9,062 |

**Live CLI** measured one pair per provider with all five providers running
concurrently. Start a conversation with a random label. Continue with a new
label and a longer response. While the parent is running, launch two forks
pinned to the first turn, asking for the current label. Time each CLI call
from launch to receipt of its handle, then through `al dispatch wait` on its
invocation ID. All ten children returned the original label. All five
parents kept their continuation and returned the new label. Every family
had three distinct provider session IDs. These observations include startup,
contention, network, inference and wait polling in the completion column.
Claude reported 26,781 cached input tokens per child and Codex reported
16,000. The counters cannot establish how much caching came from the
fork. Cache reuse, tail latency and behavior after compaction can vary.

**Offline** used 20 sequential native forks per row with networking disabled.
The p95 is the 19th sorted sample. Claude timed print-mode startup through
exit with a simulated reply. Codex timed an initialized RPC with
`excludeTurns: true`. Both parents had an active turn. Grok used an empty
saved session. Muse used one completed echo turn and `excludeItems: true`.
Antigravity required live authentication. These operations differ in scope
and timing them does not rank provider speed.

**Live fork RPC** timed one request per measured provider on an initialized
host through receipt of the child identity, excluding resume and inference.
Antigravity honored the message cutoff even with an intervening completed
turn. Agent Layer also verifies the last message ID with ACP `session/load`
before submitting the prompt and excludes replayed history from the child's
capture. Codex can copy an unfinished prompt if the cutoff is omitted. Agent Layer
always specifies the cutoff and verifies the child's final turn header.
Grok verifies the copied prompt index. For Muse, two of three simultaneous
native requests hit `InvalidCut` on both shared and separate hosts. Agent
Layer serializes Muse session creation per source while allowing parent
work and child inference to overlap. One fork still returned `InvalidCut`
while the parent was active. Muse 1.5.1 marks it `retryable: false`, but
repeating the same request succeeded in contention tests. Agent Layer
retries only that rejection once after 350 ms with the same command ID
and turn ID. A second rejection fails the fork before the child prompt.

## MCP code freshness

The MCP launcher follows normal CLI version selection: the project pin or
`AL_VERSION` override. Updating the global `al` preserves older project pins.
Source Make workflows embed the stable development executable in launcher argv,
scoped to the configuration root by `AL_DEV_SOURCE_ROOT`. The client parent
needs no development environment. Ordinary release sync restores release selection.

GUI and background MCP clients, such as a Codex app daemon, often start servers
with a shorter `PATH` than a terminal. The release launcher therefore records
the `al` entry that `al sync` resolved (the first `al` on its `PATH`, else the
absolute path it was invoked by), executes it directly, exports it so
in-server regeneration records the same entry, and appends its directory to the
server `PATH`. Nested `al` calls from providers reach that entry only when
no other `al` precedes it on the client `PATH`. If that entry is moved or removed, the launcher falls
back to `al` on the client `PATH`; after reinstalling `al` elsewhere, re-run
`al sync` and reconnect the server, because a running server keeps recording
its own entry while that file exists. Provider CLIs (`codex`, `claude`, `agy`, `grok`, `muse`) must be on
the client's `PATH` or in that `al` directory. Otherwise `dispatch_options`
names the missing binary, and start, fork and continue also report the `PATH` the
server searched. Provider lookup stops at the first match on `PATH`; when that
match is under a relative or empty entry, which is refused, options, start and
continue report it instead of a missing binary. Remove that entry or put the
directory of the intended provider CLI before it. A project
pinned to a release older than this launcher (#513) still generates the older
launcher; run `al update`, then `al upgrade` in the project.

Running MCP servers keep their code until reconnected. A same-root development
server running the selected development executable, or a release server whose
project pin or `AL_VERSION` selects the running release, first re-executes from an
immutable content-addressed copy of its own image,
`<cache root>/images/<sha256>/al` (default cache root `~/.cache/agent-layer`,
or `AL_CACHE_DIR`). `images/` must be a real directory owned by the user: a
symlinked or foreign-owned `images/` makes handoff run in place with its warning;
to relocate storage, set `AL_CACHE_DIR` or symlink the cache root. The copy is written through a synced temporary file, verified
by SHA-256, and renamed into place under a file lock. An existing entry is reused
only after it is re-hashed. The copy never goes into `versions/<v>`, which
holds only checksum-verified downloads. Image handoffs automatically prune
lease-aware entries with no live lease and no lease acquisition in the last
24 hours. A long-running entry can therefore be pruned as soon as its last holder
exits. Installed MCP entry launchers never execute image paths directly. Internal
detached workers can execute image paths on macOS and inherit the server's lease.
A direct launch waits up to five seconds for a busy creation lock before continuing
unleased; another attempt before each detached-worker launch does not wait. Pruning can
remove the path before acquisition, and retries do not recreate a missing entry.
The process keeps its mapped image, while later path-based worker launches on
macOS can fail. Servers and detached dispatch workers hold lifetime leases, so a worker
that outlives its server keeps the image available. Complete images from earlier
releases without lease files are retained. Incomplete entries without an executable
can be pruned when their creation lock is free and their directory, lock and temp
files have not changed for 24 hours. Completely empty entry directories older
than 24 hours are also removed, without creating a lock. For manual cleanup, stop all `agent-layer` MCP
servers and dispatch workers; deleting `<cache root>/images/` or a specific entry
is then safe, and the next snapshotted server start recreates its entry. If snapshot
creation or handoff fails, the server runs in place after one stderr warning, and
replacing the installed `al` then makes it stale as before. A release server records its starting selection (version and
source: pin, `AL_VERSION`, or current). `dispatch_options`, `dispatch_start`,
`dispatch_continue`, `dispatch_fork` and `dispatch_steer` refuse new provider work when any of these hold:

- that release selection changes, including a pin change, pin removal or a corrupt pin
  that falls back to the running version;
- the selected release code differs from the running code;
- an unpinned server's executable, or the installed entry it was dispatched
  through, is replaced;
- a source rebuild replaces the development executable of a server that could
  not create a snapshot and is running in place;
- freshness cannot be verified.

A pinned server therefore keeps accepting work after `al update` or `brew
upgrade` replaces the global `al` while the pin still selects its release. Switching source/release mode or changing the
launch environment also requires reconnecting; the running server cannot detect
those projection changes. Wait, inspect, output and cancel remain available for existing runs. Already admitted work finishes on its original
image; a rebuild does not cancel or replay it. Snapshotted development servers
also keep accepting new work after a rebuild. Their detached workers run the
server's own image on both Linux and macOS. A server running in place still
requires reconnecting after even a same-byte atomic replacement; on macOS that
replacement before worker publication fails cleanly. Source wrappers keep the
existing development executable when rebuilt output is unchanged.

MCP `dispatch_options` includes a provider-independent `server` object that is
absent from CLI options output: `version`, the running image's `sha256`, and
`snapshot` (boolean).
In development mode it also includes `development` with `executable`, `replaced`
(boolean), and an optional `notice` (omitted when unchanged). For a snapshot-backed server, `replaced` reports changes
to the selected dev file's identity or mode, including deletion, a non-regular
replacement or removed execute permission. An unusable source is also reported
as replaced when identity is unchanged (for example after access permissions
change). A usable changed source gets a notice
to reconnect for the current build; an unusable source gets a notice that start
and continue are refused until the executable is restored, or projections are
restored and the server reconnected. Identity comparison uses inode, size and modification
time, so touching the file or replacing it with identical bytes also sets it.
An in-place server refuses options after replacement with a freshness error
instead of returning structured replacement status.

Startup verifies the snapshot content and its selected regular executable.
Missing or unverifiable startup evidence, including a rebuild during the
handoff/startup verification window, refuses work until reconnect. After successful
verification the server's own immutable snapshot gates code freshness. Options
continues answering when the selected dev path is missing, non-regular or
non-executable, reporting `replaced: true` and the reconnect notice. Start and
continue perform an early usability check. Projection sync rechecks the selected
dev executable under its project lock before any output steps, and launcher and
HerdR construction reject an unusable source instead of persisting it or silently
falling back to global `al`. These checks also cover CLI and nested sync, preserving
operator-restored launchers and HerdR hooks. Restore an executable at the selected
path to resume work, or restore project projections and reconnect the server.
Rebuilds that leave a regular executable at that path keep accepting work on the
original snapshot. Wait, inspect, output and cancel remain available. Changing
or removing the executing snapshot itself still refuses options/start/continue/fork.
These checks use cached build identity and file stats without opening or hashing
the selected executable on each request.
The handoff preserves the development environment and `PATH` without adding shim
or installed-entry markers, so child agents and nested MCP servers continue
selecting the development executable through their inherited environment.

For release updates, run `al update`, then `al upgrade` in each repository and
reconnect the `agent-layer` MCP server once; the upgrade changes the pin.
Servers started by v1.2.0 or earlier ran from the replaceable install path, so
they refuse new work after the update that installs a newer release even
before the project is upgraded. In Claude Code use `/mcp` to
reconnect; for a persistent Codex app restart the app or reload MCP configuration.
A new chat can reuse an existing server. Source workflows use `make al-sync` or
`make al-upgrade` to build and project source despite an older repository pin;
reconnect to run the new code after a rebuild. Do not edit the pin manually to select source.
Servers from before the freshness guard need this reconnect once to acquire it.
`al sync` updates launch configuration without replacing a running server.
Timeout configuration changes also require reconnecting and reloading projected
client timeouts.

## Provider lifecycle and Muse recovery

Host Muse runs as one `muse serve` process that Agent Layer drives over standard
input and output. Model, reasoning effort and approval mode are set on the session,
because a resumed session otherwise keeps its saved ones. Each `turn/started`
event supplies the turn ID, view cursor and sequence that the invocation records.
The invocation completes only when the last turn has ended and no tool, workflow,
subagent or steering prompt can start another one. If a turn starts while dispatch
is still fetching a long answer, that turn's answer or failure replaces it. Muse
reads each steering prompt it accepts for the running turn, in that turn or in the
next one. The invocation fails if Muse does neither within five seconds.

Muse reports at most 64 KiB of an answer in its events. Dispatch asks Muse 1.5.5
for the rest. Muse 1.3.0 cannot supply it, and also stops reporting a session
permanently after one command prints about 6 MB, although its turns still run. In
both cases dispatch reads the session log whose path Muse returns when it opens
the session. After Muse stops reporting, dispatch replays the invocation from that
log and then follows it, so the answer, usage, approvals, steering and later
continuations still work. Dispatch does the same if Muse reports that it dropped
events.

Muse accepts at most 10 MiB for a prompt, including JSON escapes. Dispatch
refuses a longer one before launching Muse or contacting a run to steer it.

When a conversation outgrows the model's context, Muse summarizes it. `muse serve`
writes that summary with Muse's default model instead of the configured one.
Muse 1.5.5 can change this with `serve --model`, but dispatch does not pass it
because Muse 1.3.0 rejects it.

Isolated Muse runs `muse exec`, which takes no mid-turn prompts. The ownership
rules below describe its event stream.

Its root ownership comes from a same-session `session.run.linked` event whose
command and run IDs agree. A second root requires an accepted `turn.submit`
from `muse-runtime-background-terminal` after the preceding root terminal.
A text-bearing terminal is provider-turn completion; an authenticated background
announcement emits `continuation`, retracts its provisional completion/answer,
and cancels a shutdown deadline triggered solely by semantic completion. Leader
exit, reader failure and termination retain their own shutdown bounds. The
invocation publishes a final answer only after the latest root completes,
output drains, and process termination is proven. An announcement arriving after
containment has begun cannot revive an already failed invocation.

Before a Muse resume launches, a separate bounded MSP host makes read-only
`session/read` with `excludeItems: true`. The expected session and available
view/turn cursor establish its starting baseline. If the view fold is missing
after a crash, a confirmed stopped, failed invocation's persisted root linkage
supplies ownership; `muse exec` captures without it are replayed through the same
lineage validator. Completed historical snapshots alone cannot seed an unlinked terminal.

A resumed exec can also submit a new root yet omit its announcement/linkage from
stdout. In that case an earlier same-session task link must nominate that exact
command/run ID, and an independent read-only snapshot must identify its root
terminal at an advanced view cursor. A terminal cannot nominate itself; stale
cursors, foreign roots/sessions and contradictory terminal states fail. Root
ownership is established before judging terminal success, and its provenance
is persisted. Normal root linkage supersedes recovery. These reads do not
attach, resume, submit, or read transcript items; absent authoritative evidence
fails explicitly rather than trusting session equality.

Normalized events include Agent Layer receipt timestamps and Muse root,
background-command, event-ID/sequence and lineage-source provenance. Muse
`complete` records have `CompletionScope: provider_turn`; a later `continuation`
retracts them. On a protocol rejection or shutdown deadline failure, a sanitized
`lifecycle` event captures the trigger/time/deadline, current semantic terminal,
leader/reap/exit observations, process-group observation/proof, termination
request, independent pipe-writer and reader/drain state, last event receipt and
root/cursor baseline. `leader_reaped_known` distinguishes the wait loop's
observation from a reader-side protocol snapshot. These events are retrievable
with output pagination or tail, including on a failed invocation.

The executing worker records its Agent Layer executable path and SHA-256 plus
available Go/module/VCS build metadata in `dispatch.json` and lifecycle snapshots.
Snapshots contain identifiers and local observations; prompts, credentials,
answers, arguments and unrestricted provider/tool payloads are excluded.

## MCP server lifecycle diagnostics

Every client using the built-in Agent Dispatch stdio server shares the same
lifecycle recording path. Each server instance exclusively creates
`<Root>/.agent-layer/state/dispatch-mcp/<connection-id>.jsonl`. The directory is
created with mode `0700` and each file with mode `0600`. Records are appended
and synced synchronously: `start` before configuration and tool registration,
`error` for startup failures, observed transport failures, or unclassified
serving errors, and `stop` when serving returns.
The connection ID is a fresh random identifier, independent of dispatch handles
and invocation IDs. Every record includes schema `1`, UTC `timestamp`,
`connection_id`, Agent Layer `version`, the original `pid`, and the current
`parent_pid`.

Lifecycle files contain only these identity fields and fixed categories:
`event`, `phase` (`startup`, `transport`, `serving`), `operation` (`configure`,
`connect`, `read`, `write`, `run`), `condition`, `client_eof`, `input_eof`,
`context_condition`, and `uncertain`. Raw error strings, prompts, protocol
messages, tool request/response bodies, credentials, and environment values
are excluded. Errors still reach the caller through the existing error path;
that output is separate from lifecycle evidence. MCP stdout remains exclusively
protocol traffic. A diagnostics write failure emits a fixed warning on stderr
and serving continues best effort.

| Stop condition | Observed evidence |
| --- | --- |
| `startup_error` | Configuration/registration or transport connection failed. |
| `transport_error` | A read or write begun while open failed; uncertainty indicates local closure may have caused it. Partial JSON followed by input EOF is an error. |
| `client_eof` | Both physical input EOF and clean framed EOF were observed before local closure. |
| `context_cancelled` / `context_deadline` | The serving context ended without competing input EOF or a stronger failure. |
| `uncertain` | Input EOF and context termination were observed; clean framing or their causal order may be unknown. |
| `run_error` | Serving returned an error without an established cause. |
| `completion_unknown` | Serving returned without a stronger observation; the shutdown cause is unknown. |

`input_eof` retains physical input EOF observed before local closure;
`client_eof` additionally requires clean framed EOF observed before closure.
A latched physical EOF survives overlapping Close, but the SDK may then return
its closed-channel EOF while a partial frame remains undecoded. That retains
`input_eof: true` with `client_eof: false` and explicit uncertainty.
`context_condition` retains observed cancellation/deadline even when another
condition takes precedence. Failures from reads/writes begun while open survive
overlapping Close with `uncertain: true`: they establish an observed failure,
not that the peer caused it. A raw read error identified as a locally closed
pipe/file after our transport reader's Close began is local-close fallout,
not competing transport evidence. Attribution assumes exclusive reader ownership:
peer closure yields EOF; concurrent in-process closes are outside this contract.
Pure context cancellation with only that fallout or local-close EOF remains
certain cancellation. Unknown causes and competing input
EOF/cancellation are uncertain. None of these records establishes a graceful
shutdown. SIGTERM/SIGINT normally cancel the CLI serving context.
On Unix, process-owned MCP stdin and stdout use pollable I/O, including when a
launcher connects both to the same socket. After context cancellation
or terminal input, replies already being written have one second to drain
before pending output times out, allowing shutdown even if the client keeps an
unread pipe open. Detached provider work remains active until explicitly
cancelled.
On Unix, the MCP server temporarily handles SIGPIPE so a broken stdout pipe
can be recorded as a write failure instead of killing the process immediately.

Lifecycle files have no automatic expiry and are independent of invocation and
conversation retention/cleanup. They survive idle intervals and process exit;
remove files manually when the evidence is no longer needed, preferably after
the relevant server has stopped. Observed read/write errors are synced before
waiting for in-flight work to finish, but a stop record requires the server to
return.
SIGKILL, an out-of-memory kill, or another abrupt termination cannot emit a
final record. A missing stop record, or a trailing partial JSON line, never
establishes a graceful shutdown. A missing file can mean failure before the
common server path (including root resolution or CLI preflight), failure to
persist diagnostics, or termination before the initial sync. These records do
not provide external exit observation, automatic retries, or client transport
reconnection.

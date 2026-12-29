# Development

This repo is built around determinism: the same inputs should produce the same client outputs locally and in CI. These steps keep tooling pinned, workflows repeatable, and changes reviewable so you can trust what ships.

## Prerequisites
- Go 1.27.0+
- Git
- Make (via Xcode Command Line Tools on macOS)
- Recommended: `pre-commit` for local hooks

## macOS quick start (fresh machine)
1. Install Xcode Command Line Tools (includes Git):
   ```bash
   xcode-select --install
   ```
2. Install Go 1.27.0+ (from https://go.dev/dl/) and confirm it works:
   ```bash
   go version
   ```
3. Install `pre-commit` (recommended) and confirm it works:
   ```bash
   pre-commit --version
   ```

## One-time setup (per clone)
```bash
./scripts/setup.sh
```

## Daily workflow
- Use `make help` to find formatting, lint, test, coverage and release targets.
- Use `make dev` for the fast local formatting and lint loop. Run `./scripts/setup.sh` or `make tools` first. Use `make test` for the global test gate and `make coverage` for diagnostic coverage reporting, and use `make ci` as the complete local/pre-PR verification command (hosted CI runs the same target).
- **Template sources live in `internal/templates/`**, not in `.agent-layer/`. The `.agent-layer/` directory is the *install output* created by `al init`/`al upgrade` in target repos. When adding or editing templates (memory files, operator skills, config), always edit the source in `internal/templates/`. If you change installer templates, run `al upgrade` in a target repo to apply the updated templates. For scratch-project testing, run `make al-dev-build` in this checkout, then invoke the absolute path printed by `make -s al-dev-path` with `AL_DEV_EXECUTABLE` set to that path and `AL_DEV_BYPASS_VERSION_DISPATCH=1` and `AL_DEV_SOURCE_ROOT` set to the scratch project's absolute configuration root; use `upgrade` for an existing project or `init` for a fresh one.
- If template-managed file semantics change for release upgrades, regenerate the release manifest: `./scripts/generate-template-manifest.sh --tag vX.Y.Z`.
- If you change upgrade behavior or upgrade-facing guidance, update the canonical upgrade contract page at `site/docs/upgrades.mdx` and keep release notes/docs links aligned.
- If you change VS Code launch behavior, update `docs/architecture/vscode-launch.md` and keep troubleshooting guidance aligned.

`make al-sync`, `make al-upgrade`, `make al-wizard`, and the agent launch
commands build the development executable to a unique sibling file, then
publish it atomically only when the bytes changed; unchanged output leaves the
existing executable in place. Go stamps the commit and dirty-tree state into the
binary, so committing or first dirtying the tree changes the bytes. They explicitly set `AL_DEV_EXECUTABLE`,
`AL_DEV_BYPASS_VERSION_DISPATCH` and `AL_DEV_SOURCE_ROOT` for this repository,
and put that directory first on `PATH`.
Sync embeds the absolute development executable as a quoted positional MCP
launcher argument for every client. A client parent does not need these
variables. Development MCP servers first run from a verified content-addressed
snapshot under `<cache root>/images/<sha256>/al`. After successful startup
verification, rebuilds that leave a regular executable at the selected dev path
keep accepting work on the original image. `dispatch_options.server` reports that
build's version and SHA-256 and a reconnect notice when the selected file's
identity (inode, size, modification time or mode) changes or the path becomes
unavailable. Options keeps answering for a missing or unusable path; start and
continue refuse before projection sync or provider work to avoid writing broken
launchers and hooks. Restore that executable, or restore projections and reconnect
the server, before starting new provider work. Wait, inspect, output and cancel
remain available. If snapshot creation fails, the server runs in place and still
refuses new work after replacement. Legacy bypass without a source-root marker
never promotes an arbitrary executable or a transient `go run` path into
persistent MCP launcher or HerdR hook source selection. The root marker must
match the project's configuration root (canonical symlink spellings are
accepted). Inherited Make environment from repository A affects neither the MCP
launcher nor the HerdR hook source selection when syncing repository B, and B
honors its release pin.
Same-root nested sync preserves source selection. For deliberate scratch-project
source selection, explicitly set `AL_DEV_SOURCE_ROOT` to that scratch root;
`AL_DEV_EXECUTABLE` may still point to this checkout's stable development binary.
Generated argv carries the matching root marker without persisting provider env.

Each distinct development build used by an MCP server start adds a full-size
binary under `<cache root>/images/`. Image handoffs automatically prune
lease-aware entries with no live lease and no lease acquisition in the last
24 hours. The grace starts at acquisition, so a long-running entry can become
eligible as soon as its last holder exits. Servers and detached dispatch workers
hold lifetime leases, including workers that outlive their server. Complete legacy
images from earlier releases without lease files are retained. Incomplete entries without
an executable can be pruned after 24 hours without directory, lock or temp-file
changes, when their creation lock is free. Completely empty entry directories
older than 24 hours are also removed, without creating a lock. For manual cleanup, stop
all `agent-layer` MCP servers and dispatch workers; deleting `<cache root>/images/`
or a specific entry is then safe. The next snapshotted server start recreates
its entry.

A release `al sync` without development selection restores the pin/override
launcher. Reconnect to use a rebuilt executable or after changing
source/release mode; sync does
not replace a running server, and a new chat may reuse it. See
[MCP code freshness](AGENT-DISPATCH.md#mcp-code-freshness) for recovery and limits.

`make test-codex-mcp-native` tests installed Codex against generated MCP
configuration without provider inference. It checks runtime dispatch context,
the depth guard, unset values, and absolute development launches with an
incompatible `al` first on `PATH`. Evidence remains in
the `codex-mcp-native` subdirectory of the working directory.

## Native Muse fixtures

`make test-muse-native` verifies the checksum-pinned Muse binary against loopback
model and MCP servers with synthetic credentials and isolated HOME/XDG directories.
It requires Python 3 and `gh` (used to verify selector fallback), in addition to Go,
Git, and curl. Evidence remains in the `muse-native` subdirectory of the working directory.

For the environment and approval regressions alone, build `al` and run
`scripts/test-muse-native-review.py --al <binary> --muse <pinned-native-binary>`.
Add `--claude <claude-binary>` to compare native Claude's shared MCP catalog and
child environment with Muse disabled. The fixture checks unset, empty, and custom
selectors; explicit overrides; nested dispatch from a real MCP child; native
user-input cancellation; and native persistent approval lock/merge behavior.
No account or external inference is used. A fixture-only executable wrapper forces
the file credential backend and a synthetic API key for every native launch,
including nested MCP children; the fixture never saves credentials. HOME/XDG
isolation alone does not isolate macOS Keychain. The runner handles cancellation
and parent exit, then cancels unfinished fixture dispatches.

`make test-muse-fixture` checks these isolation and cleanup boundaries using fake
executables only. It runs in ordinary CI and before the native suite.

## Go Tooling & Environment
Agent Layer uses several light shell wrappers and `make` targets around standard Go commands (`go fmt`, `go test`, etc.). This is intentional to ensure consistent behavior across local development and CI (GitHub Actions). It also keeps tool versions explicit, which makes regressions easier to trace.

Go dependencies and compiler output use Go's standard shared caches on macOS and
Linux. Inspect the active locations with `go env GOCACHE GOMODCACHE`. Use the native
`GOCACHE` and `GOMODCACHE` environment variables or `go env -w` to configure caches
across setup, Make recipes, and direct Go commands. Legacy Make aliases `GO_CACHE`
and `GO_MOD_CACHE` apply only to recipes that explicitly map them to Go's cache
variables; `CACHE_ROOT` places both under one directory (`go-build` and `go-mod`)
for those recipes. Direct Go commands in `test-muse-native` and
`test-codex-dispatch-wait-live` use native Go configuration. Tools in `.tools/bin`,
build output, and the `.cache/golangci-lint` cache remain per checkout.
`make lint-ci-local` still uses fresh temporary caches for each invocation.

### Git fixtures

Git-using suites call `testutil.IsolateGit()` from a test-only `init`; shell test
entry points call `isolate_test_git`. Startup clears inherited Git context/config,
disables optional index refresh, and selects a physical temp parent outside
Git/Agent Layer/Go roots. Fixtures use normal `t.TempDir` cleanup. Same-binary
Go helpers inherit their parent’s test-owned Git configuration.

### Common Issues
- **`go mod tidy` or `go run` fails with network errors**: If your environment restricts access to `proxy.golang.org`, you can try setting `GOPROXY=direct` or ensure you have a working internet connection.
- **Permission errors on Go cache**: Inspect the active paths with `go env GOCACHE GOMODCACHE` and resolve access to those shared caches. If alternate paths are necessary, choose stable, writable paths outside individual checkouts.
- **Tools not found**: If `make lint` fails because `golangci-lint` is missing, run `make tools` to install all pinned dependencies into `.tools/bin`.

### Upgrading the MCP Go SDK
The Agent Dispatch MCP server wraps the SDK's stdio `Connection` to record
lifecycle diagnostics. The SDK passes the negotiated protocol version to its
connection through a package-private hook that a wrapper cannot forward. Without
that version, the SDK would accept JSON-RPC batches for every protocol version.
`internal/agentdispatch/mcp_framing.go` therefore duplicates the SDK's batch
restriction and version negotiation. When you bump
`github.com/modelcontextprotocol/go-sdk`:

- Run `go test ./internal/agentdispatch -run 'TestMCPLifecycle' -race`.
  `TestMCPLifecyclePreservesSDKBatches` sends each handshake to both the
  undecorated SDK and the decorated server and fails if batch outcomes differ.
- If the SDK adds protocol versions or changes negotiation, update
  `mcpBatchProtocolVersion` and add the new handshakes to the test matrix.
- If the SDK exports a session-state hook for `Connection` decorators
  ([modelcontextprotocol/go-sdk#1328](https://github.com/modelcontextprotocol/go-sdk/issues/1328)),
  forward it and delete the frame observer and version table.

## Run the CLI locally (always uses latest changes)

This checkout tracks its repo-local instructions and `dogfood` skill under
`.agent-layer/`. On a fresh clone with no `.agent-layer/config.toml`, seed the
local configuration and instruction ordering with:

```bash
go run ./cmd/al wizard --profile .agent-layer/repo-profile.toml --yes
make al-sync
```

`.agent-layer/config.toml` is the active, gitignored configuration.
`repo-profile.toml` is a checked-in starting configuration that the wizard uses
to create it on fresh clones, including this repo's instruction ordering.
Applying the profile to an existing configuration would replace that configuration.
Upgrade with `make al-upgrade`: it adds this checkout's tracked sources to the
gitignored `.agent-layer/upgrade-keep-list` so upgrade does not offer to delete
them.
`al init` is for projects without an existing `.agent-layer/` directory.
Configuration, credentials, generated client files, and run evidence stay local.

For work on Agent Layer itself, track defects and deferred engineering concerns in [GitHub Issues](https://github.com/conn-castle/agent-layer/issues).

Run this checkout through the development launchers:
```bash
# Generate outputs (optional; client commands already sync on run)
make al-sync

# Launch a client (always runs sync first)
make al-codex
```

### Run against a scratch repo (recommended for install/sync testing)

Create the target outside this checkout so project discovery cannot select the
source repository:

```bash
make al-dev-build
candidate="$(make -s al-dev-path)"
scratch_repo="$(mktemp -d /var/tmp/al-dev-repo.XXXXXX)"
git init "$scratch_repo"
(
  cd "$scratch_repo"
  AL_DEV_BYPASS_VERSION_DISPATCH=1 AL_DEV_EXECUTABLE="$candidate" \
    AL_DEV_SOURCE_ROOT="$scratch_repo" "$candidate" init --here --no-wizard
)
```

Notes:
- `init` seeds fresh target projects that have no `.agent-layer/` directory.
  This source checkout uses the repo profile described above instead.
- Interactive `al init` offers to run `al wizard`. Skip it with `--no-wizard` or run it later. Bare init creates empty instruction and skill directories. The wizard offers four embedded skills offline — `dispatch-agent`, `skill-sync`, `instruction-sync` and `benchmark`. Select a skill to install or repair its project directory. Deselecting an installed catalog skill removes that directory; the wizard never removes a same-name skill you wrote yourself. Use `al instructions` and `al skills` for explicit Git imports.
- Linked worktrees run full sync on first use. Later launches and dispatches automatically refresh instruction shims and skill roots when User Config changes. Run `al sync` in the worktree to apply changes from the main checkout and refresh other generated files. Dispatch from a subdirectory reuses the canonical skill projections at the workspace root.
- `./scripts/setup.sh` is only for tool + hook setup, not required just to run the CLI.

## Hidden maintenance commands
These are registered but hidden from `al --help`. They are maintenance aids, not
part of the supported CLI surface, and are not documented on the website.

### Project storage paths

Edit `internal/projectpaths/paths.go` to change the layout. Run
`go generate ./internal/projectpaths` to refresh Make and script defaults, the
embedded benchmark adapter, the reference table, and this repo’s instructions.
Edit `internal/templates/agent-layer.gitignore` by hand when those paths change;
it is not a generated section, and generate does not read it. Update the
generated files first, then the template. `make check-project-paths` checks the
generated files and that Git still ignores the template's storage paths.

Keep compatibility paths explicit where older installs still need them. Shared
rules live in the separate skills repository and ship alongside its releases.
See the [storage reference](../site/docs/reference.mdx#ephemeral-artifacts-under-agent-layertmp)
for the current layout.

### `al organize-scratch` — sort a scratch directory for review
Agent scratch directories accumulate hundreds of reports, logs, checkouts, and
dependency trees. This command sorts only the top level into folders that encode
**how much review each entry needs**. It is the canonical scratch organizer; it
never deletes, overwrites, merges, or rewrites links. Deletion is a later human
decision.

| Destination | Meaning |
| --- | --- |
| `reports/<prefix>/` | Matched a recurring report-family naming convention. No review. |
| `reports/adhoc/<topic>/` | Ad-hoc Markdown, grouped by topic (`pr`, `incidents`, `reviews`, `plans-specs`, `misc`). No review. |
| `artifacts/<kind>/` | Routed purely by file extension (`logs`, `screenshots`, `diffs`, `scripts`, `data`, `evidence`). No review. |
| `review/…` | Needs a human decision: `checkouts`, `regenerable`, `unique-assets`, `bulk-samples`, `oversized`, `symlinks`, `secrets`, or `unknown`. |

```bash
# Strictly read-only preview (default)
al organize-scratch --root .agent-layer/tmp

# Move entries and write the actual outcome document
al organize-scratch --root .agent-layer/tmp --apply
```

| Flag | Purpose |
| --- | --- |
| `--root <dir>` | Directory to organize. Required — the command never picks one itself. |
| `--apply` | Perform moves and write `ORGANIZE-REVIEW.md`. Without it the run writes nothing. |
| `--keep <a,b>` | Top-level names to leave in place, for tool-managed paths other software resolves on its own. Repeatable, accepts comma-separated values, and rejects path separators. |
| `--move-worktrees` | Also relocate registered Git worktrees, repairing their registration afterwards. |
| `--min-group <n>` | How many entries a filename prefix needs before it earns its own `reports/<prefix>` folder (default 5). |

Safety behavior:

- **Nothing is ever deleted, overwritten, or merged.** Entries are only moved. An
  entry whose destination path is already taken is reported as a collision and
  left where it is. Predicted dry-run collisions and actual apply collisions
  both make the run non-zero, so automation must not interpret a collision-bearing
  preview as a successful safety check.
- A dry run is strictly read-only: it creates no destination directories or
  review document, moves and repairs nothing, predicts collisions with `Lstat`
  (including dangling destination links), and prints the complete proposed
  review list to stdout.
- Apply writes `ORGANIZE-REVIEW.md` from actual outcomes. It preserves entries
  still present under `review/`, carries forward safely parseable earlier
  reasons, and explicitly distinguishes moved, collided, failed, and unattempted
  entries after a partial failure. Unexpected move/filesystem failures stop the
  mutation sequence immediately and return non-zero.
- `reports`, `artifacts`, `review`, `ORGANIZE-REVIEW.md`, `.git`, `.gitignore`,
  `README.md`, `.DS_Store`, and names supplied with `--keep` are never candidates.
- Entries are moved one at a time, and the destination check is not atomic with
  the move. The no-overwrite guarantee holds against existing files and earlier
  runs, not against another process writing into the scratch root concurrently.

Classification is deliberately conservative:

- The metadata/hazard walk is complete. It does not descend into `.git`
  metadata, but every nested `.git` directory or file is recorded. Filename and
  extension samples remain bounded only for JS-ratio, repo-copy, and bulk-sample
  heuristics; any sampled verdict says so.
- Credential candidates go to `review/secrets`: PEM private keys within the
  first 1 MiB of a candidate; bounded base64 content that decodes to a PEM
  private-key header (a base64 public certificate alone does not qualify);
  non-empty assignments in `.env`, `.env.*`, and `*.env` files; JSON with a
  top-level cookies array; and browser profiles containing `Cookies` with
  `Login Data` and/or `Local State`. `.env.example` is included, and a non-empty
  placeholder still requires review even when it is not a live credential.
  Candidate paths are matched broadly around key/secret/token/credential/JWT/
  password/private, auth/session, and environment-file names. A cleanly read
  1 MiB prefix with no signal keeps its normal classification and records a
  bounded-inspection disclosure; content after that prefix is not inspected.
  Content under wholly innocuous names is not probed, so a key there and a
  credential signal appearing only after the bounded prefix remain residual
  limitations.
- Authored source assets outrank statistical dependency/repo-copy heuristics,
  except that explicitly named top-level dependency/cache trees remain
  `review/regenerable`. Assets below nested dependency/cache directories do not
  count as authored evidence.
- Every top-level directory over 100 files or 250 MiB apparent size requires
  review. An immediate child over either limit forces its parent into review and
  is named in the reason. Top-level files over 250 MiB also go to
  `review/oversized`. Existing useful review categories are preserved and gain
  the size evidence; incomplete inspection also forces review.
- Every top-level symlink goes to `review/symlinks`, including dangling links.
  Links inside entries are compared against the complete move plan. Relative
  links whose relocation changes an outside resolution, and relative or
  absolute links whose in-tree target moves elsewhere, are reported. Links are
  never repaired; valid relative links that move with their target as one unit
  are not reported. Caller-provided `--keep` entries and stable control files
  are also inspected as stationary link owners, so a kept link into an entry
  that moves is disclosed in dry-run output and the applied review document.
  Existing destination trees (`reports`, `artifacts`, and `review`) and Git
  metadata are not reinterpreted as kept input.

Git and worktree protection:

- Roots outside a Git repository are supported. An untracked, non-ignored
  directory inside a repository is also allowed. Repository roots are always
  refused, including empty or unborn repositories. If Git tracks any content
  at or below another requested root, the command refuses that tracked subtree.
- Git runs with `LC_ALL=C`. Only Git's genuine “not a git repository” result
  disables repository-backed facts; a missing/broken executable, dubious
  ownership, or failures of `ls-files`/`worktree list` are fatal.
- Registered Git main or linked worktrees, and any directory containing one, are left in place
  unless `--move-worktrees` is passed, because relocating one rewrites Git's
  registration. A moved entry that is itself registered and contains nested
  registered worktrees repairs both target sets. Foreign main checkouts are
  detected from their `.git` directories and repair every linked registration
  from the moved main checkout, including registrations outside the scratch.
  Standalone foreign linked worktrees are detected from their `.git` files and
  repaired from the moved linked checkout, not through an unrelated scratch-root
  repository. Every worktree that moved
  is repaired even if a later entry move fails. A failed repair or a moved
  target registration that is missing/prunable after repair makes the run
  non-zero with the exact repair context; unrelated prunable registrations that
  predated the run do not make this operation fail.

## Run checks locally
```bash
# Fast formatting and lint loop
make dev

# Targeted or global tests and coverage
make test
make coverage
```
Notes:
- `make dev` formats Go source and runs golangci-lint. It does not run tests, coverage, or the full CI suite.
- Use `make test` for the global test suite and `make coverage` to inspect coverage without a percentage gate.
- `make test` and `make coverage` use `gotestsum` (installed via `make tools`) to print concise per-package output and the path of that run's complete logs.
- `make lint` and `make test` fail fast if tools are missing; run `make tools` once per clone.

## Full local verification (closest CI parity)
```bash
make ci
make release-dist AL_VERSION=ci DIST_DIR=dist
```
Note: `make ci` is the complete local/pre-PR verification gate and the same target hosted CI runs. It includes `make tidy-check`, which fails if `go.mod` or `go.sum` would change. While you are actively editing dependencies, use `make test`, `make lint`, and `make coverage` instead. `make ci` expects tools to be installed via `make tools`. The `make release-dist ...` command mirrors CI's dry-run release artifact build.

## Managing instructions and skills

### User Config

Use **Project Config** in `.agent-layer/` for team settings. For personal instructions and skills shared across repositories, run these commands from any directory. They use the installed CLI independently of repository version pins.

```bash
al init --user-config
al instructions status --user-config --all
al skills status --user-config --all
```

On Linux and macOS the user directory is `$XDG_CONFIG_HOME/agent-layer/`, defaulting to `~/.config/agent-layer/`. Agent Layer never uses `~/.agent-layer/` for User Config. Initialization creates `config.toml`, `instructions/` and `skills/`. Only `[instructions]` and `[skills]` are allowed. Other sections fail validation. Keep agents, approvals, MCP servers and secrets in the project.

`al sync`, client launches and dispatch compose local and already imported files offline. User instructions run first in their own numeric order, then project instructions in project order. Project Config wins when instruction filenames or skill names match after normalization. Linked worktrees automatically refresh instruction shims and skill projections when User Config changes. A separate user lock coordinates reads and writes across projects.

To omit individual user items, add this to `.agent-layer/config.toml`. Set `enabled = false` to disable the entire user layer for this project.

```toml
[user_config]
enabled = true
exclude_instructions = ["style.md"]
exclude_skills = ["reviewer"]
```

Use `AL_NO_USER_CONFIG=1 al sync` for one project-only run. Benchmarks and repository tests isolate User Config automatically. `al doctor` reports the path, active items, shadowed names, unmatched exclusions and load errors. Use `al inspect` or `al inspect --json` to list instructions and skills by name, scope, source and status.

Use `al instructions <subcommand> --user-config` and `al skills <subcommand> --user-config` for machine-level imports. For tests that exercise composition, set a temporary `XDG_CONFIG_HOME` and clear `AL_NO_USER_CONFIG` explicitly.

### Instruction order

Each imported or local instruction block declares one exact Markdown selector and
one required nonnegative scalar order. Order must be unique across local and imported files in each scope.
Order affects projection only, independently of repository/ref identity and
lock versions. Skills retain grouped selectors and wildcard behavior.

With an existing config, upgrade requires explicit local instruction orders before writing. When config is absent, upgrade seeds the template so the wizard can finish a tracked partial install. Supported wizard,
profile and preview paths retain `MigrateInstructionOrder(FS)`
for fresh and supported layouts. Sync never assigns orders or fetches content.

### Upgrade and migration internals

v1.2.0 retires pre-1.0 migration execution and optional adoption (#428). The
read-only install gate (`checkTransitionState`) blocks only needs-upgrade config
and adoption-v2 evidence. `PlanPristineConversions` lists unmodified shipped
copies: a moved skill directory whose entire tree equals one manifest version,
or a standard instruction with a published hash and its own local block.
Copies stay user-managed when a local instruction already uses the import's
name or the default catalog block is manually managed (wildcards or
exclusions). Upgrade converts them (#522): consent and a write-free preflight
run under the project lock before the snapshot. The preflight fetches the
catalog and plans every import with the same state checks the commit applies,
treating leftover copies the step deletes first as already removed and a
missing `config.toml` as the template the step seeds. Supported sources
(1.0.0 and later) have no migration operations, so the migrations that run in
between do not change what the preflight planned; the commit re-plans anyway
and rolls back on divergence. Then the
`convertPristineCopies`
step commits journaled imports through the lock-held `skillimport` conversion
API (injected from `cmd/al` as `install.PristineConverter`, because `install`
cannot import `skillimport`) and deletes each local copy only after its import
commits, before the pin advances. Deletion renames the copy into
the `upgrade-conversion-<id>/` subdirectory of the working directory and re-verifies it there; a copy
edited during the upgrade stays there, out of the rollback's reach, and fails the
step. When the conversion step itself fails, every edited copy of a pending
import still in place is renamed (or, if that fails, copied) there before the
full rollback runs; if both fail, the step error names the path and the
rollback restores the shipped copy. Later steps preserve nothing: if one fails,
the rollback resets converted paths to the snapshot, replacing anything written
there after the conversion step completed.
The step seeds a missing `config.toml` before importing. The snapshot captures configuration, both lock files and both imported
tiers whole, because an import also materializes other exact selectors already
in its block. A leftover local copy completes as delete-only only when
configuration owns its import and the imported tree matches its lock entry;
otherwise upgrade refuses before mutation. Leftover paths are neither
snapshotted nor rollback targets, so no rollback recreates them beside their
committed imports. A snapshot taken without `config.toml` removes the seeded
file along with the imports. Upgrade also refuses an unconfigured
local instruction file, which sync would refuse after the pin advanced.
Customized copies remain user content. The source
floor uses `skillmigration.MinimumCLI`; unknown clean sources receive only
source-agnostic operations after 1.0.0. Upgrade and wizard/profile entry check
before recovery and again under the project lock; the wizard refuses convertible
copies and asks for `al upgrade`. Manual rollback checks its captured pin before
recovery. Journal recovery preflights both tiers for v2 evidence before touching
either; ordinary v1 recovery remains supported.

Published template and migration manifests are immutable. Historical kinds still
parse for release tooling and the required-field guardrail, but retired kinds
fail during planning before any operation or snapshot. Generic rename, delete,
and config default/key operations remain available for supported upgrades.

## Troubleshooting
- If you see `golangci-lint: command not found` or `goimports: command not found`, run:
  ```bash
  make tools
  ```

- If `pre-commit install` fails with:
  - `[ERROR] Cowardly refusing to install hooks with core.hooksPath set.`

  Unset it for this repo and retry:
  ```bash
  git config --show-origin --get core.hooksPath
  git config --unset-all core.hooksPath
  # If it was set globally instead:
  # git config --global --unset-all core.hooksPath
  ./scripts/setup.sh
  ```

- If `go mod download` fails due to proxy access, ensure your network can reach `proxy.golang.org` or set `GOPROXY=direct` temporarily.
- If Go reports a cache permission error, inspect the active paths with `go env GOCACHE GOMODCACHE` and resolve access to those shared caches. If alternate paths are necessary, choose stable, writable paths outside individual checkouts.

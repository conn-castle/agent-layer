# Commands

Note: This is an agent-layer memory file. It is primarily for agent use.

## Purpose
Canonical, repeatable **development workflow** commands for this repository (setup, build, run, test, coverage, lint/format, typecheck, migrations, scripts). This file is not for application/CLI usage documentation.

## Format
- Prefer commands that are stable and will be used repeatedly. Avoid one-off debugging commands.
- Organize commands using headings that fit the repo. Create headings as needed.
- If the repo is a monorepo, group commands per workspace/package/service and specify the working directory.
- When commands change, update this file and remove stale entries.
- Insert entries (and any needed headings) below `<!-- ENTRIES START -->`.

### Entry template
````text
- <Short purpose>
```bash
<command>
```
Run from: <repo root or path>
Prerequisites: <only if critical>
Notes: <optional constraints or tips>
````

<!-- ENTRIES START -->

### Issue tracking

- List this repository's open defects and deferred engineering work
```bash
gh issue list --repo conn-castle/agent-layer --state open --limit 100
```
Run from: repo root
Prerequisites: GitHub CLI authentication
Notes: GitHub is the only issue tracker for this repository. Search open and
closed issues before creating a new one; include issue URLs in task reports.

### Setup

- Setup a fresh clone (installs pinned tools + pre-commit hooks)
```bash
./scripts/setup.sh
```
Run from: repo root
Prerequisites: Go 1.27.0+, Make
Notes: Installs tools into `.tools/bin`. Go package tools are pinned in `go.mod`; golangci-lint is pinned separately in `Makefile` so its dependencies cannot change the application module graph.

- Install pinned Go tooling (goimports, golangci-lint, gotestsum, deadcode) only
```bash
make tools
```
Run from: repo root  
Prerequisites: Go 1.27.0+, Make
Notes: Go package tools are pinned in `go.mod`; golangci-lint is pinned separately in `Makefile`. Installs tools into `.tools/bin`.

- Install pre-commit hooks
```bash
pre-commit install --install-hooks
```
Run from: repo root  
Prerequisites: `pre-commit` installed

- Run pre-commit on all files
```bash
pre-commit run --all-files
```
Run from: repo root  
Prerequisites: `pre-commit` installed

### Format

- Format Go code (gofmt + goimports)
```bash
make fmt
```
Run from: repo root  
Prerequisites: `make tools` has been run  
Notes: Applies formatting in place.

- Check formatting (CI/local)
```bash
make fmt-check
```
Run from: repo root  
Prerequisites: `make tools` has been run  
Notes: Fails if any files need formatting.

### Lint

- Check every tracked or untracked, non-ignored `*.sh` file for syntax errors
```bash
make shell-syntax-check
```
Run from: repo root
Prerequisites: Bash
Notes: Parses scripts without executing them and is part of `make ci`.

- Run golangci-lint
```bash
make lint
```
Run from: repo root  
Prerequisites: `make tools` has been run

- Run complementary Linux-targeted and native-host golangci-lint
```bash
make lint-ci-local
```
Run from: repo root
Prerequisites: `make tools` has been run; network access may be needed for a fresh module download
Notes: Uses disposable `GOCACHE`, `GOMODCACHE`, and `GOLANGCI_LINT_CACHE` for both a `GOOS=linux GOARCH=amd64 CGO_ENABLED=0` pass and a native-host pass. The Linux-targeted pass preserves cross-target coverage; the native pass catches host package-loading differences, including test-file contributions to occurrence-counting linters. Together they improve local detection but do not reproduce the complete Ubuntu runner image, tools, or environment.

- Run dead code analysis across all packages (test-aware default)
```bash
make dead-code
```
Run from: repo root  
Prerequisites: `make tools` has been run
Notes: Runs `deadcode -test ./...` for high-signal results that include package test executables.

- Run entrypoint-focused dead code analysis (higher noise, deeper audit)
```bash
make dead-code-entrypoints
```
Run from: repo root  
Prerequisites: `make tools` has been run
Notes: Runs `deadcode -test` from `./cmd/al` and `./cmd/publish-site` roots; useful when auditing CLI-reachability specifically.

### Test

- Benchmark live harness model discovery through the production Go no-sync path
```bash
AL_MODEL_DISCOVERY_BENCHMARK_ROOT="$PWD" go test ./internal/agentoptions -run '^$' -bench BenchmarkLiveModelDiscovery -benchtime=3x -count=1
```
Run from: repo root
Prerequisites: Installed, authenticated harnesses and an initialized project.
Notes: Uses project launch configuration without sync or inference. Each iteration
starts a harness; upstream caches are not cleared. Authentication/discovery
failures fail the affected benchmark instead of timing bundled fallback results.

- Run all tests
```bash
make test
```
Run from: repo root
Prerequisites: `make tools` has been run
Notes: Prints one line per package plus failures, skips, errors, and any package-level or go command output, then the path of a new `test-logs/test-<UTC time>-<random>/` directory. That directory holds `go-test.jsonl` (every `go test -json` event, including passing-test output) and `output.log` (the printed output). Logs are never pruned. Replay the full verbose output with `.tools/bin/gotestsum --format standard-verbose --raw-command -- cat <dir>/go-test.jsonl`. After a passing run, fails if any started package has no package-level `pass`, `fail`, or `skip` event (a test binary that was replaced or exited through a raw syscall).

- Run e2e harness self-tests (auth, helpers, dispatch)
```bash
make test-e2e-harness
```
Run from: repo root
Prerequisites: none
Notes: Runs both `scripts/test-e2e/test-harness-auth.sh` (token auth and fixture helpers) and `scripts/test-e2e/test-agent-dispatch-harness.sh` (mocked parallel dispatch diagnostics and concurrent waits). Both scripts run even if one fails; either failure fails the target. No full e2e scenarios or real providers are run.

- Run race detector on concurrency-critical packages
```bash
make test-race
```
Run from: repo root
Prerequisites: Go 1.27.0+
Notes: Covers `internal/agentdispatch`, `internal/sync`, `internal/install`, `internal/warnings`, `internal/projectlock`, and `internal/skillimport` — every package that participates in the shared project lock that serializes projection with skill import mutations.

- Run scenario-based end-to-end tests (offline, hermetic)
```bash
make test-e2e
```
Run from: repo root
Prerequisites: Go 1.27.0+, `sha256sum` or `shasum`
Notes: Builds release artifacts and runs all discovered scenarios with mock agent binaries. Auto-detects latest migration manifest version for upgrade testing. Ordinary upgrades start at 1.0.0; the unfinished-transition refusal scenario also uses real 0.24.3 and 1.0.0 binaries. Upgrade scenarios use pre-cached binaries from `~/.cache/al-e2e/bin/` (run `make test-e2e-online` once to populate cache). Override version with `AL_E2E_VERSION=vX.Y.Z`. Filter: `AL_E2E_SCENARIOS="upgrade*" make test-e2e`. `defaults.toml` profile fixture is generated at runtime from `internal/templates/config.toml` to prevent drift.

- Run e2e tests with online upgrade binary downloads
```bash
make test-e2e-online
```
Run from: repo root
Prerequisites: Go 1.27.0+, `curl`, `sha256sum` or `shasum`, network access
Notes: Same as `make test-e2e` but sets `AL_E2E_ONLINE=1` to download release binaries from GitHub. Use before releases or to populate the persistent binary cache. Pin the latest release version with `AL_E2E_LATEST_VERSION=X.Y.Z`.

- Verify live Codex Agent Dispatch waits do not create polling turns
```bash
make test-codex-dispatch-wait-live
```
Run from: repo root
Prerequisites: Authenticated Codex CLI with access to `gpt-5.6-luna`, network access
Notes: Paid, local-only integration test. It creates a disposable Agent Layer project, runs fresh Luna-low coordinator and child sessions, and inspects the coordinator rollout for one direct `dispatch_wait` with no Agent Layer code-mode wrapper or polling turns. The `live_codex` build tag excludes it from ordinary test and CI targets.

- Run e2e tests for CI (mandatory upgrade scenarios)
```bash
make test-e2e-ci
```
Run from: repo root
Prerequisites: Go 1.27.0+, `curl`, `sha256sum` or `shasum`, network access
Notes: Same as `make test-e2e-online` but also sets `AL_E2E_REQUIRE_UPGRADE=1` to fail hard if upgrade binaries are missing. Used by `make ci`. Ensures 100% of scenarios execute including upgrade paths.

### Modules

- Run go mod tidy
```bash
make tidy
```
Run from: repo root  
Prerequisites: Go 1.27.0+

- Verify go.mod/go.sum are tidy
```bash
make tidy-check
```
Run from: repo root  
Prerequisites: Go 1.27.0+
Notes: Fails if `go.mod`/`go.sum` would change.
Pre-existing intended working-tree changes are allowed; the command compares
the module files immediately before and after `go mod tidy`.

### Coverage

- Run all tests with coverage reporting
```bash
make coverage
```
Run from: repo root  
Prerequisites: Go 1.27.0+, `make tools` has been run
Notes: Same concise output and coverage logs as `make test`. Coverage is diagnostic evidence, not a pass/fail target. `make ci` routes through this target so regressions remain visible without incentivizing tests that exist only to execute implementation branches.

### Dev

- Fast local formatting and lint loop
```bash
make dev
```
Run from: repo root
Prerequisites: Go 1.27.0+, `make tools` has been run
Notes: Formats Go source and runs golangci-lint. Does not run tests, coverage, or the full CI suite. Use `make test` as the test gate, `make coverage` for diagnostic reporting, and `make ci` as the complete local/pre-PR verification command (GitHub Actions also runs `make ci`).

- Run al subcommands against this repo's own .agent-layer using the source tree
```bash
make al-upgrade   # al upgrade
make al-sync      # al sync
make al-wizard    # al wizard
make al-doctor    # al doctor
make al-claude    # al claude
make al-codex     # al codex
make al-agy       # al agy
make al-copilot   # al copilot
make al-grok      # al grok
make al-muse      # al muse
```
Run from: repo root
Prerequisites: Go 1.27.0+
Notes: These wrappers use this repo's own `.agent-layer/` config. They atomically build the development binary printed by `make -s al-dev-path` and select it explicitly for this repository, including generated MCP launchers whose parent has no development environment. The replaceable dev-bin executable is on `PATH`, so child and nested `al dispatch` calls can use a rebuilt dev executable. A snapshotted MCP server and its detached workers keep using that server's original content-addressed snapshot. An unchanged rebuild keeps the existing executable, so MCP servers already running it need no reconnect. After successful startup verification, snapshotted MCP servers keep accepting provider work across rebuilds while the selected dev path remains a regular executable; reconnect to run the current build. If that path is missing or unusable, options still reports the change, but start/continue refuse before sync so they cannot rewrite restored launchers or hooks to a broken path. Restore the executable, or restore projections and reconnect, to resume provider work. Servers that could not snapshot run in place and still refuse new provider work after replacement until reconnected; wait, inspect, output and cancel remain available. Always use these wrappers instead of a globally installed `al` in this repo: this repo's `.agent-layer/config.toml` tracks the unreleased schema, so a released `al` rejects it as unrecognized keys.

- Run the Antigravity capability probe
```bash
go run ./cmd/al probe agy
```
Run from: repo root
Prerequisites: Antigravity (`agy`) installed on PATH
Notes: Prints JSON describing the current `agy` permissions and MCP behavior observed in a repo-local probe workspace. The contained `agy --print` process receives probe-only `--dangerously-skip-permissions` and `--sandbox`; stdout-derived visibility and tool-invocation results are measured under that diagnostic mode, not default headless permission prompting. The workspace is seeded with a real stdio MCP server (this binary's hidden `__probe-mcp-fixture` subcommand exposing one `probe_ping` tool), so `capabilities.mcp_runtime_discovery` and `capabilities.mcp_tool_invoked` report `agy` behavior rather than a fixture defect. `timed_out` reports the probe's own 45-second bound separately from a failed run. Do not claim live Antigravity MCP support unless both MCP capability flags are true.

- Run the Grok capability probe
```bash
go run ./cmd/al probe grok
```
Run from: repo root
Prerequisites: Grok Build CLI (`grok`) installed on PATH
Notes: Prints JSON describing a contained `grok` run in the reported probe workspace. The probe sets `GROK_HOME` to a disposable home, copies only an existing `auth.json` into it for the provider process and removes that copy immediately afterward, seeds folder trust, uses the workspace sandbox, and registers the same `__probe-mcp-fixture` server. `capabilities.mcp_tool_invoked` is true only when Grok actually called `probe_ping`. `timed_out` reports the probe's own 45-second bound separately from a failed run.

### CI

- Run CI checks locally (complete pre-PR verification gate)
```bash
make ci
```
Run from: repo root
Prerequisites: Go 1.27.0+, `make tools` has been run
Notes: The complete local/pre-PR verification command; GitHub Actions runs the same target. Includes `make check-project-paths`, `make tidy-check`, `make fmt-check`, `make lint`, `make shell-syntax-check`, `make benchmark-boundary-check`, `make dead-code`, `make ci-test` (runs every package once with full coverage, with `-race` enabled on all 10 concurrency-critical packages), `make test-muse-fixture`, `make test-deepswe-planner`, `make test-swe-rebench-planner`, `make test-release`, `make test-e2e-harness`, `make test-e2e-ci` (online e2e with required upgrade scenarios, host-only build), and `make docs-cta-check`. Hosted Linux CI also runs `AL_VERSION=ci DIST_DIR=dist ./scripts/build-release.sh` followed by `make release-vuln-check DIST_DIR=dist`.
GitHub Actions also runs a separate website build job using `make website-build-check` against `conn-castle/agent-layer-web`.

- Run local CI with an isolated temp directory when ancestor root markers interfere
```bash
(
    ci_tmp_dir="$(mktemp -d /var/tmp/agent-layer-ci.XXXXXX)" || exit 1
    printf 'CI TMPDIR: %s\n' "$ci_tmp_dir"
    trap 'rmdir -- "$ci_tmp_dir" 2>/dev/null || true' EXIT
    TMPDIR="$ci_tmp_dir" make ci
)
```
Run from: repo root
Prerequisites: Same as `make ci`; writable `/var/tmp` with no ancestor `go.mod` or `.agent-layer` marker
Notes: Local interference observed on 2026-10-04: another session's `/tmp/go.mod` makes `cmd/publish-site`'s `TestRun_RepoRootMissing` find a false repo root; `$HOME/.agent-layer` can make `cmd/al` init tests find an ancestor installation when temporary directories are under home. Preserve both shared paths and use the isolated `TMPDIR` above. It passed the complete `make ci` gate (900/900 e2e). The trap removes the new directory only if empty; inspect any retained contents at the printed path. Preserve existing scratch and recovery directories.

### Release

Approval gate: before changing release-versioned files, creating or pushing a release tag, dispatching a release workflow, or publishing, obtain the user's explicit approval of the exact `vX.Y.Z` version in the current conversation. A general request such as "release" authorizes readiness assessment only; do not infer major, minor, or patch.

- Install the pinned release vulnerability scanner
```bash
make release-tools
```
Run from: repo root
Prerequisites: Go 1.27.0+, network access
Notes: Installs the `govulncheck` version pinned in `go.mod` into `.tools/bin`. This tool is release-only and is not installed by `make tools`.

- Scan all four built release executables for known vulnerable symbols (in parallel)
```bash
make release-vuln-check DIST_DIR=dist
```
Run from: repo root
Prerequisites: `make release-tools`, all four release binaries in `DIST_DIR`, network access to the Go vulnerability database
Notes: Uses `govulncheck -mode=binary` in parallel across all four binaries and fails on a missing binary, known vulnerable symbol finding, scanner failure, or database failure. Enforced in Linux PR/push CI (`ci.yml`), `make release-preflight`, and `release.yml` before notarization or publication.

- Generate an embedded template ownership manifest for a release version
```bash
./scripts/generate-template-manifest.sh --tag vX.Y.Z
```
Run from: repo root
Prerequisites: Go 1.27.0+ (reads from the working tree, no git tag required)
Notes: Writes `internal/templates/manifests/X.Y.Z.json`. Run for each new release version and commit the generated manifest. After a version is tagged, do not regenerate or edit its manifest for later work; create the next version's manifest instead.

- Run parallel live Agent Dispatch release compatibility probes
```bash
make release-probe
```
Run from: repo root
Prerequisites: Installed/authenticated locally enabled providers, Python 3, Go 1.27.0+
Notes: Builds a scratch candidate executable (`make al-dev-build AL_DEV_BIN_DIR=<scratch>`), probes all locally enabled available providers concurrently (fresh start + continuation), restores local projections (`make al-sync`), removes scratch, validates pass criteria including Antigravity structured ACP evidence, and prints a Markdown evidence table.

- Fast fail-fast release artifact and vulnerability preflight (~10–15s)
```bash
make release-preflight RELEASE_TAG=vX.Y.Z
```
Run from: repo root
Prerequisites: Go 1.27.0+, `make release-tools` has been run, `rg` (ripgrep) available on PATH, both manifests present
Notes: Validates the tag and upgrade-contract docs, checks `govulncheck`, cross-compiles unsigned four-platform release binaries + native smoke test in parallel into a unique retained `release-preflight/` directory, and scans all four binaries in parallel with `govulncheck`. Does not re-run local `make ci` (full CI runs on the Release PR). Does not sign or notarize; hosted signing, notarization, Linux smoke test, and scanning in `release.yml` remain the authoritative publication gate.

- Publish a release from clean, pushed `main` (single-run atomic workflow)
```bash
make release AL_VERSION=vX.Y.Z
```
Run from: repo root on `main`, after merging the Release PR and pulling `origin/main`
Prerequisites: Explicit user approval of the exact stable release version, GitHub CLI authentication (authorized in `RELEASE_ACTORS`), clean working tree, `HEAD == origin/main`
Notes: Verifies full CI passed (exact-commit `push` CI on `main` OR clean-merge exact-tree same-repo PR CI—zero post-merge CI wait on clean merges), verifies `refs/tags/vX.Y.Z` does not exist, and dispatches `release.yml` (`rehearsal=false`). The workflow builds/signs/scans/notarizes and builds/validates the website in parallel, runs a Linux smoke test and formula check, and only then creates the annotated tag, publishes an immutable GitHub Release, pushes the website, and opens the Homebrew tap PR.

- Run optional nonpublishing signed release dry-run
```bash
make release-rehearsal AL_VERSION=vX.Y.Z
# Compatibility alias:
make release-certify AL_VERSION=vX.Y.Z
```
Run from: repo root on `main`
Prerequisites: Same as `make release`
Notes: Runs the full `release.yml` pipeline with `rehearsal=true` (signing, scanning, notarization, website build/asset checks, Linux smoke test, App-token issuance, formula validation) without creating the tag or performing external writes. Optional—primarily for testing changes to `release.yml` or release scripts.

Release order: run `make release-probe` (when dispatch changed), prepare manifests/changelog/upgrade row, run `make release-preflight RELEASE_TAG=vX.Y.Z`, open and merge the Release PR after full PR CI + review, pull `main`, and run `make release AL_VERSION=vX.Y.Z`.

- Validate upgrade-contract docs for a target release tag
```bash
make docs-upgrade-check RELEASE_TAG=vX.Y.Z
```
Run from: repo root
Prerequisites: `site/docs/upgrades.mdx` and `CHANGELOG.md` include the target release tag; `rg` (ripgrep) available on PATH
Notes: Also runs upgrade CTA syntax checks across core docs/message surfaces.

- Validate upgrade CTA syntax drift in core docs/messages
```bash
make docs-cta-check
```
Run from: repo root
Prerequisites: `rg` (ripgrep) available on PATH
Notes: Fails on removed/invalid upgrade command surfaces (for example `--force` or `upgrade plan --json`) and on `al upgrade --yes` guidance that omits required apply flags.

- Build the published website in a local `agent-layer-web` checkout
```bash
make website-build-check SITE_BUILD_TAG=vX.Y.Z WEBSITE_REPO_DIR=/path/to/agent-layer-web
```
Run from: repo root
Prerequisites: Go 1.27.0+, Node 22+, npm, Python 3.9+, and a local `conn-castle/agent-layer-web` git checkout
Notes: Installs website dependencies, publishes this repo's `site/` content into `WEBSITE_REPO_DIR`, snapshots docs for `SITE_BUILD_TAG`, then runs `npm run build`, the asset checker's fixture tests, and local HTML asset validation. The checkout is mutated; use a temporary clone for release previews.

- Refresh the versioned website DeepSWE planner snapshot
```bash
make refresh-deepswe-planner-data
```
Run from: repo root
Prerequisites: Node 22+, curl, and network access
Notes: Downloads the official DeepSWE v1.1 trials/tasks JSON files into the project cache, validates required source fields, excludes unusable trials visibly, precomputes deterministic one-run task-correlation distributions and per-task OLS calibrations, and writes the versioned browser snapshot. Review the printed source URL and SHA-256 before accepting a changed snapshot. The generated `site/static/deepswe-planner/app/data.js` intentionally exceeds the general 500 KB pre-commit limit because it is the planner's reviewable, reproducible evidence snapshot.

- Verify the website task-correlation evidence
```bash
make test-deepswe-planner
```
Run from: repo root
Prerequisites: Node 22+
Notes: Verifies deterministic build-time correlations and OLS calibrations, incomplete-cell exclusion, conservative sorting, inverse residual-variance weights, budget highlighting, deterministic score/price simulation, and comparison-allocation reuse.

- Verify the SWE-rebench V2 DeltaSelect snapshot and selector CLI
```bash
make test-swe-rebench-planner
```
Run from: repo root
Prerequisites: Node 22+
Notes: Dependency-free offline tests for `scripts/swe-rebench-deltaselect.js` covering pricing boundaries, pinned 9-shard verification, strict 111×16×5 population validation, cost provenance, row-order determinism, and selection budget allocation.

- Build release artifacts locally (cross-compile)
```bash
make release-dist AL_VERSION=dev DIST_DIR=dist
```
Run from: repo root
Prerequisites: Go 1.27.0+, git, gzip, tar, `sha256sum` or `shasum`
Notes: Runs `test-release` first to validate release scripts. Local builds stay unsigned unless `AL_CODESIGN_IDENTITY` is set on macOS; `AL_REQUIRE_CODESIGN=1` fails if signing cannot run.

### Instruction imports

- `al instructions status --all`: inspect local import state offline.
- `al instructions add <repository> <path.md> --order N --yes`: add one exact Markdown file with globally unique numeric order.
- `al instructions diff <filename.md> [--from base|local|upstream|destination] [--to ...]`: compare instruction trees.
- `al instructions pull`: fetch and merge imports; `resolve <filename.md>` commits the resolved workspace index.
- `al instructions reset <filename.md> --yes`, `remove <repository> <path.md> --yes`, `push --yes`: explicit destructive or upstream operations using the skills policies.

### Agent Layer skill A/B benchmark

- Create, validate, and run a website-selected study
```bash
go run ./cmd/al benchmark init selection.json --directory benchmark-study
go run ./cmd/al benchmark readiness --study benchmark-study/study.toml
go run ./cmd/al benchmark run benchmark-study/study.toml --dry-run
go run ./cmd/al benchmark run benchmark-study/study.toml --recover-only
go run ./cmd/al benchmark run benchmark-study/study.toml
```
Run from: repo root
Prerequisites: Go, Git, Docker, `uvx`, provider authentication, and a website-exported `deepswe-benchmark-selection` JSON.

Generated workflow: `benchmark init` freezes the benchmark-safe rules and official workflow skills from their shared upstream Git commit, and preserves the project's instructions and installed skills separately for auditability. It requires `plan-reviewer`, `implementer`, and `code-reviewer` dispatches for the Agent Layer arm and supplies the exact named provider/model/reasoning targets plus the exact `role` value each `dispatch_start` call must record. Every run prints the effective workflow before inference. An explicit custom `required_dispatch_roles = []` remains supported but is visibly labeled as allowing single-agent execution; the official scaffold never creates that contract.

Notes: `benchmark init` creates a self-contained bare-versus-Agent-Layer study using the selection's model/reasoning, a generated benchmark-safe provider config, external rules and development skills frozen at one genuine Git commit. Current configured local/imported instructions are retained as an unreferenced audit snapshot with numeric ordering, alongside current projected skills. It excludes host-only statusline settings and project memory; declared instructions that reference excluded project-state documents or persona guides fail before inference. Readiness and run choose safe concurrency automatically, print stage/percentage progress, check Docker capacity before pulling, and reclaim certification-only task images by default. Paid execution is serialized by safety policy unless `--task-concurrency` explicitly overrides it. Paid cells additionally report environment/provider/verifier phase, phase elapsed time, the applicable attempt allowance, and the configured timeout budget without mislabeling cleanup overhead as a hard deadline. The pinned adapter removes Pier 0.3.1's unconditional verifier-timeout retry, so each task-declared verifier timeout receives one attempt. Before Pier starts, run records a durable staging checkpoint; provider adapters mark validated provider completion before artifact export and verification. Post-launch failures retain and print their stage and block another paid call. A failed cell stops new scheduling but does not cancel already-running sibling cells, which finish and persist before the invocation returns. When retained evidence proves clean provider completion and an interrupted or infrastructure verifier failure, an identical invocation replays only the verifier from the retained patch. When retained evidence instead proves the verifier test process exhausted its timeout—either at Pier's execution boundary or in preserved structured framework output—the cell is finalized without replay as an explicit zero-score `test_timeout` outcome. Go compiler events are preserved before reporter filtering. `readiness --study` certifies only the study's selected tasks and never invokes a provider. See `docs/BENCHMARK.md` for the operator guide and fail-closed recovery procedure.

`study.toml` is the full reproducibility boundary. It names the selection and one or more experiments, each with explicit `model` and `reasoning`. Every referenced path must be relative to, and remain within, the directory containing `study.toml`; place the study at or above all declared inputs. Agent Layer experiments explicitly name `config`, `instructions`, and/or `skills` paths relative to the study; skill experiments also name a nonempty `entry_prompt` containing exactly one `{{task}}` placeholder and an explicit `required_dispatch_roles` list. That list is the source of truth for required external Agent Dispatch roles (`plan-reviewer`, `implementer`, `code-reviewer`); omit the field only when the experiment has no skills. An explicit `required_dispatch_roles = []` is a valid unconstrained skills contract: the invoked skill may take a direct path with no external dispatch, and the experiment keeps the same identity as today's unconstrained cells. A nonempty list is part of experiment and treatment identity, so a constrained study cannot reuse older unconstrained results. A bare experiment declares none of those paths. The runner accepts historical selection schema v1 and v2 and treats v3 (manual exclusions plus per-task pinned published sample variance) as canonical. It content-addresses effective input bytes and applies the same versioned 4× agent-timeout resource contract to every arm. `--task` is repeatable invocation scoping only; it never changes study membership or identity.

When no completed-report candidate exists, missing-cell runs check each selected provider's repo-local credentials before treatment bundle staging, DeepSWE checkout, and task preparation. Duplicate experiments that share an adapter run one check. Codex is validated with the provider-native non-billing command `codex login status` under `CODEX_HOME=<repo>/.codex`. Claude selections fail closed before task setup: `claude auth status --json` accepts an invalid `CLAUDE_CODE_OAUTH_TOKEN`. This adapter limitation is separate from credential storage: current Claude Code keys its macOS Keychain service to the configuration directory. Grok uses the same subscription credential as `al grok`: a nonempty JSON `.grok-config/auth.json` boundary whose presence is recorded because Grok has no trustworthy non-billing validity command. Antigravity uses the same Google subscription OAuth profile as `al antigravity`, checking `.agy/antigravity-cli/antigravity-oauth-token-unified` first, then the legacy `antigravity-oauth-token` in the same directory, then the native keyring entry (`service=gemini`, `username=antigravity`). Only the decoded OAuth profile is staged at the CLI's headless fallback path; account caches, conversations, keyring metadata, and raw credentials never enter a bundle, receipt, report, or command line. The container preflight runs the non-inference `agy models` command and requires the selected exact Gemini slug, such as `gemini-3.5-flash-low`; the required study reasoning must match its `-low`, `-medium`, or `-high` suffix. Grok uses exact `grok-4.5`/`grok-4.6` IDs and its documented effort vocabulary. Successful checks record sanitized `authentication_preflight` provenance on that experiment in canonical `report/report.json` (provider, check, normalized authentication method, UTC timestamp) without tokens, account identifiers, credential bytes, or raw provider output. Authentication is invocation provenance and does not affect study, arm, or treatment identity.

Antigravity 1.5.18 and Grok 1.0.25 run through pinned Linux/amd64 adapters for both bare and treatment arms. Antigravity usage is normalized from its documented terminal `event: "result"` envelope; cached input is a subset of its reported input total. Immediately before each paid Grok cell, Agent Layer requires the canonical repo-local OAuth credential to retain more than 30 minutes of lifetime. An expiring credential fails before provider inference with the exact repo-local login command, avoiding a paid in-container authentication failure. Grok's terminal `total_cost_usd` is authoritative for each coordinator or dispatched session, with request usage retained for invocation counts and token evidence. If an older Grok stream lacks that total, the normalizer falls back to the pinned pricing table and marks uncertain context-tier pricing as a range. Adapter-owned provider homes, Agent Layer projections, and task-image untracked files are excluded from submitted task patches in both arms.

Every provider and arm receives the same headless-autonomy prefix before the raw task text. Every arm also temporarily strips the repository instruction files before execution and restores them before patch export. See the [benchmark starting baseline](../BENCHMARK.md#starting-baseline).

A completed study whose immutable manifest uniquely matches the current selection, experiments, and treatments regenerates `report/report.json` without provider authentication, DeepSWE checkout, or inference. Treatment hashes are verified only after a cheap completed-report match, which may stage the current treatment without authentication. If that verification misses, the missing-cell path authenticates and continues. Expired Codex credentials and Claude's fail-closed limitation therefore cannot block report regeneration. Missing cells never take that path: they still authenticate before costly task and environment setup. More than one completed historical match is an error rather than a guessed study.

`--dry-run` validates the study and computes missing work. If any selected cell is missing, it performs the same readiness/dependency preflight, including provider authentication status checks. It never performs provider inference. A normal `benchmark run` is authorization for all missing paid calls: it does not prompt or require `--yes`. The disclosure distinguishes the bare arm's published-data estimate from actual Agent Layer cost, which cannot be estimated reliably in advance. Immutable evidence permits interruption-safe resume; completed studies regenerate their report without calls. An incomplete paid event is different from a missing cell: its durable checkpoint blocks a second provider call. If the evidence proves the provider boundary, resume performs verifier-only replay under pinned Pier while preserving the original stream, patch, cost, duration, and event identity; otherwise it fails closed for operator review. Observed Welch inference is used when every required task has at least two completed repetitions in both arms; schema-v3 selections may use labeled `published_proxy` inference at one repetition from pinned published sample variance, while schema-v2 selections without that evidence remain descriptive. Three observed repetitions are preferable for stability. Comparisons apply to the fixed selection, not the full DeepSWE population; calibration also has a small part-whole correlation limitation.

Example study manifest:

```toml
selection = "selection.json"

[[experiments]]
name = "bare"
model = "luna"
reasoning = "low"

[[experiments]]
name = "agent-layer"
model = "luna"
reasoning = "low"
config = "treatment/config.toml"
instructions = "treatment/official-instructions"
skills = "treatment/official-skills"
entry_prompt = "treatment/prompt.md" # exactly one {{task}}
required_dispatch_roles = ["plan-reviewer", "implementer", "code-reviewer"]
```

The canonical `report/report.json` records exactly those declared experiments and every selected task/repetition, including missing cells. It contains the immutable projected bundle manifest and hashes, certified task environments, resource contract, task checksums, observed provider/runtime/worker provenance, normalized authentication preflight evidence, costs, calibrated means and contributions, and the complete Holm family. Arm identity includes the shared Pier adapter hash and the pinned provider-client version. The report records the client version as evidence. Updating the embedded adapter gives every bare and treatment arm a new identity, including Codex and Claude arms. A normal `al benchmark run` then computes a new study identity and can run cells again and incur provider charges. Use `--recover-only` to regenerate compatible historical reports or finalize evidence-backed terminal test timeouts without inference. Authentication preflight is invocation provenance. Inputs are staged as a secret-free projection: the pinned `.env` is an empty marker, while only credential names referenced by the effective config are read from the invoking project's `.agent-layer/.env` (or process environment) and injected through Pier's child environment immediately before in-container sync. Literal credentials are never bundled, placed in Pier arguments, or retained in evidence.

Captured Agent Dispatch lifecycle evidence is retained with the candidate score, cost, receipt, and artifacts. A skills run is workflow-noncompliant when the completed fresh-root dispatches do not match the declared role contract one-to-one on the exact `RunRecord.role` plus the configured agent, model, and reasoning effort. Records that omit the role cannot fill a nonempty role contract; role-like prompt text is not attribution. Native-subagent substitution with no dispatch records is noncompliant. Noncompliance does not delete evidence or suppress experiment-level scores. Any statistical comparison involving a noncompliant experiment is unavailable and states why. Conformant and explicitly unconstrained experiments keep the existing comparison behavior. Holm adjustment continues over only the remaining available family.

For an available pair, observed inference uses the fixed-selection score difference and variance `sum((weight*slope)^2 * (sA²/nA + sB²/nB))` with Welch-Satterthwaite degrees of freedom. `published_proxy` instead shares the pinned published variance as `sum((weight*slope)^2 * s² * (1/rL + 1/rR))` and adds `combined²/(n-1)` once per task. Raw two-sided Student-t p-values are adjusted by Holm step-down: sort the available unique pairs, multiply each raw p-value by the remaining family size, cap at one, and take the cumulative maximum. Report JSON records `inference_source` as `observed` or `published_proxy`. Historical selection-based matrix evidence is considered only when its immutable manifest, target, inputs, resources, task/environment receipts, and verifier evidence exactly match; eligible old normalized scores are atomically canonicalized. Private campaign evidence is never scanned or modified.

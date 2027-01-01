# DeltaSelect Benchmark Guide

The optional `al-benchmark` companion compares a bare coding agent with the same agent using your project's Agent Layer instructions and skills. It handles study scaffolding, task readiness, Docker capacity checks, safe concurrency, image cleanup, resumable execution, and report generation. Core Agent Layer installation and releases do not require benchmark images or ECR access.

## Before you start

You need:

- an initialized Agent Layer project;
- the optional `al-benchmark` executable on `PATH` (installation below);
- Git, Docker, and `uvx` on `PATH`;
- the provider CLI and authentication required by the selected model;
- a `selection.json` exported from [DeltaSelect](https://agent-layer.dev/deltaselect-tool) for DeepSWE or SWE-rebench V2.

Run all commands from the project root.

### Install the companion

Use Go 1.27.5 or later for the security fixes in the release toolchain. Run `al --version` in your project and replace `vX.Y.Z` with the reported release tag.

```bash
go install github.com/conn-castle/agent-layer/cmd/al-benchmark@vX.Y.Z
al-benchmark --version
```

Ensure Go's binary installation directory (`GOBIN`, or `$(go env GOPATH)/bin` when unset) is on `PATH`. For development, run `make benchmark-install` from the Agent Layer source checkout, and rerun it after changing benchmark engine or companion code: rebuilding only the core CLI does not refresh the installed companion. This compiles the companion; it does not download Docker images or start an evaluation. `al update` updates the core CLI; update the companion explicitly with a matching versioned `go install` command.

The existing `al benchmark ...` commands forward to `al-benchmark ...`; both accept the same study arguments and flags. Missing companions produce installation guidance without downloading anything. Before handoff, the core CLI checks `al-benchmark --version` against its active version (including repository version dispatch); mismatches stop with the exact matching install command. Development core builds require a development companion; any build from a source checkout, including a clean tagged checkout, reports `dev`, while a versioned `go install` reports its release. Existing study files, readiness receipts, reports, and retained evidence under `.agent-layer/state/benchmarks/` need no data migration. Keep the core CLI installed for project setup and Agent Dispatch. Released treatments use the companion's exact release version to select the matching verified core binary.

New experiment model identities may use `<provider>/<model>` (for example,
`codex/<native-model-id>`), with `reasoning` supplied separately. The provider
is `claude`, `codex`, `grok`, or `antigravity`. This avoids a maintained runtime
model allowlist. Historical short names remain readable solely to preserve old
study identities; parsing an identity does not verify current model support.
Published comparison evidence must still correspond to the selected identity.

Antigravity and Grok runtime preflights capture model lists from the pinned
harness inside the benchmark container. The host validates those bytes using
the same Go parsers as Wizard, Doctor, and Dispatch, including authentication
failure detection. Container transport does not maintain a separate model
parser or fallback list. These checks run during runtime preflight, not on
every paid task invocation.

## Recommended workflow

### 1. Create the study

```bash
al benchmark init selection.json --directory benchmark-study
```

This creates an otherwise-empty `benchmark-study/` directory containing:

- `selection.json`, copied without changing the selected tasks;
- `study.toml`, with bare and Agent Layer experiments using the selection's model and reasoning;
- `treatment/config.toml`, a minimal benchmark-safe config for the selected provider;
- `treatment/project-instructions/` and `treatment/project-skills/`, with numeric order and origin recorded in `project-instructions-order.json`;
- `treatment/prompt.md` for projects with skills, with the required `{{task}}` placeholder.

`al benchmark init` snapshots local and imported Project Config instructions and skills offline, preserving instruction order. It excludes machine-level User Config, even after a composed sync. Initialization rejects instructions that reference excluded project files such as `CONTEXT.md`. Review the snapshot for other project-specific dependencies before running. Existing studies with `skills_source` keep their offline provenance checks. Empty instruction and skill directories are omitted from the manifest. Only treatments with skills include an entry prompt and `required_dispatch_roles = []`. To require dispatch, list the roles your workflow uses in `study.toml` and describe the workflow in `treatment/prompt.md`. The destination must be empty.

### 2. Certify only this study's tasks

```bash
al benchmark readiness --study benchmark-study/study.toml
```

Readiness performs static task validation and Docker environment certification without invoking a provider model. Successful certifications are stored as content-addressed receipts, so later commands can reuse them even after task images are removed.

This step is optional because `benchmark run` performs the same required task preparation. Running it separately is useful when you want to isolate Docker or task-environment problems before provider authentication and paid execution.

### 3. Validate the complete study

```bash
al benchmark run benchmark-study/study.toml --dry-run
```

The dry run validates and snapshots all declared inputs, checks tools and provider authentication, prepares the treatment, certifies missing task environments, and reports cached versus missing cells. When the host and Docker daemon are `amd64`, dry-run runtime preflight scales automatically up to `min(NumCPU/4, 4)` concurrent image-disjoint task groups (running in parallel on hosts with at least 8 CPUs) and automatically scales down if available Docker disk is below that concurrency budget, while reclaiming each task's images when finished (running tasks that share a base image serially within one worker); on non-`amd64` Docker daemons or emulated architectures it stays serial. Pass `--task` to scope runtime preflight to specific task(s) without changing study identity. Successful task-and-experiment runtime preflights are stored as content-addressed receipts and reused by later identical dry runs. It never performs provider inference.

Pier preflight errors report the failure phase, exit status, cleanup failures and recognized exception types when available. Preflight omits raw Pier and Docker output, trial exception messages and file paths supplied by Pier or Docker because they can contain credentials. Before showing a submission failure excerpt, preflight redacts launch credentials and replacements available when Pier exits, including refreshed tokens in the staged Antigravity profile. If you see only an exit status, check that `uvx` can resolve the pinned Pier version and that Docker is running, then retry the affected task with `--dry-run --task <task>`.

### 4. Run or resume

```bash
al benchmark run benchmark-study/study.toml
```

This command authorizes paid provider calls for missing cells. Completed cells are immutable and reused on the next invocation, so rerunning the same command safely resumes interrupted work. When the study completes, the CLI prints the canonical JSON report path; an HTML report is generated beside it.

## Safety defaults

The ordinary workflow requires no tuning:

- Provider cells run serially. This avoids multiplying provider rate-limit pressure and lets the CLI retain one task image across its arms and repetitions, then reclaim it once the task's durable results are written.
- Readiness uses one worker when automatic image reclamation is enabled.
- Before pulling, the CLI checks Docker storage using a conservative 4 GiB budget per simultaneously retained task image. If the plan cannot fit, it stops with required-versus-available capacity instead of filling Docker's disk.
- Certification-only images are removed automatically; durable readiness receipts remain.
- Successful runtime preflight receipts are recorded after any required task-image reclamation succeeds and reused when the Docker host architecture, pinned Pier version, task environment, provider client, adapter, model, reasoning, and treatment inputs still match. Authentication is checked on every invocation.
- DeepSWE task containers are certified for `linux/amd64`. On a non-amd64 host, the CLI warns that Docker must emulate them and that initial pulls, builds, and preflights can take 30 minutes or longer.
- Grok runs inside Pier's disposable task container with Grok's built-in `devbox` sandbox profile, avoiding a host Bubblewrap dependency while retaining the container boundary. Dry-run and paid command construction use the same profile. Before each paid cell, Agent Layer requires the canonical repo-local OAuth credential to retain more than 30 minutes of lifetime; an expiring credential pauses before inference with an actionable login command instead of failing after paid work starts.
- Before Pier starts a paid cell, Agent Layer records its restricted staging directory in durable study state. Pier places provider logs and `model.patch` in that host directory before starting a separate verifier. If verification, cleanup, or artifact promotion fails, the CLI retains and prints the staging path and refuses another provider call for that cell.
- All arms collect submissions from the main checkout and linked Git worktrees based on the pinned task commit. Git history and tree comparisons distinguish follow-up edits from competing submissions. Divergent candidates, including an integrated change reverted in one checkout, stop the cell and keep both patches. Bare arms keep edits to tracked provider files. Initial untracked task-image files are excluded because the verifier already has them. Docker preflight exercises Python 3 and Git submission export. The runner checks the exported patch against the collected changes before scoring.
- An update to the submission adapter or pinned provider client gives each affected arm a new identity. Running an older study with the updated runtime can perform new preflights and paid runs, including bare cells. Use `--recover-only` to finalize evidence-backed terminal test timeouts or regenerate reports for compatible completed studies without paid calls.
- When the checkpoint proves that provider execution completed cleanly and failure began in the verifier, a later identical run replays only the verifier from the retained `model.patch`; the original provider event remains the canonical cost, duration, and stream evidence, and its receipt records verifier-replay provenance. A timeout is finalized as an explicit zero-score `test_timeout` outcome when retained evidence proves Pier was executing the task-owned verifier test script or when preserved structured framework output proves that the candidate suite exhausted its own test timeout. Once the task-owned script starts, its setup, base-test, and candidate-test work share the task's test-execution timeout attribution. The generic `VerifierTimeoutError` is insufficient because it also covers environment setup and artifact transfer. Setup, build, interrupted, and otherwise unclassified verifier failures keep the checkpoint and retained stage for verifier-only replay instead of becoming a failed receipt. Agent-phase failures are never eligible for verifier replay. Go verifier contexts also preserve their unfiltered structured build events before reporter compatibility filters, so compiler diagnostics remain actionable without changing reporter input.
- The byte-exact provider patch is preserved at `<stage>/agent-layer-replay/model.patch` before any sanitization pass. Sanitization rewrites only evidence copies, replay applies the exact copy, and that replay input is never promoted into study evidence. Provider completion is proven from the final stage after Pier exits; the live progress watcher only reports phases.
- A cell failure stops assignment of new paid work, but it does not cancel sibling cells that were already running. Those cells finish and persist their evidence before the invocation reports the failure.
- Readiness prints task percentages. Study runs print preparation stages, task/arm preflight and cell percentages, cumulative observed cost, and the active environment/provider/verifier phase with its configured timeout budget. The pinned Pier adapter permits one verifier attempt: verifier environment startup and tests share that task-declared timeout, so a deterministic candidate timeout is not run twice. Infrastructure failures remain eligible for a later verifier-only replay, while evidence-backed candidate test timeouts finalize at zero. Pier cleanup overhead is not a bounded task timeout, so the CLI does not mislabel this budget as a hard deadline or ETA. During a silent long-running operation, the CLI prints one heartbeat after 60 seconds of inactivity and at most once per additional silent minute; heartbeats include phase elapsed time, and genuine progress resets the timer.
- Before paid inference, every experiment prints its effective workflow. Constrained skills experiments list each mandatory role and exact provider/model/reasoning target. An explicitly unconstrained custom skills study is labeled `single-agent execution is allowed`; the official scaffold never creates that contract.
- Cancellation allows Pier two minutes to run its shielded teardown. On Linux, fallback cleanup repairs `/logs` ownership for each attributed container before removing it, through `docker exec` for a running container and through a temporary root container that mounts the stopped container's volumes for a stopped one, so verifier-owned files remain readable for sanitization and promotion.
- Docker disk exhaustion is identified explicitly in both the task result and final error.

## Advanced controls

If an interrupted event cannot prove clean provider completion (for example, its staging directory is missing or incomplete), Agent Layer fails closed and prints the checkpoint and staging path. After archiving that evidence, an operator who deliberately authorizes a new paid call can remove only that event's `execution-checkpoint.json`; do not remove another event directory or the study root. The next run then follows the ordinary immutable-receipt rules.

Use these only when you have a specific reason:

```bash
# Certify selected catalog tasks without a study manifest.
al benchmark readiness --task first-task --task second-task

# Retain readiness images. Capacity preflight scales with every selected task.
al benchmark readiness --study benchmark-study/study.toml --remove-task-images=false

# Run only one task from the immutable study membership.
al benchmark run benchmark-study/study.toml --task first-task

# Canonicalize retained terminal test timeouts or regenerate a completed report
# without provider or verifier execution.
al benchmark run benchmark-study/study.toml --recover-only

# Override the automatic worker choice.
al benchmark run benchmark-study/study.toml --task-concurrency 2
```

`--recover-only` first inspects retained checkpoints and finalizes only evidence-backed terminal candidate test timeouts; it skips every ordinary missing cell and every replayable infrastructure/interrupted verifier state. It can also regenerate a report for a compatible completed study from that study's immutable manifest, treatment pins, and cell evidence without restaging current treatment inputs. If neither kind of compatible retained study exists, the command fails instead of certifying task images or creating a new study. `--task` and worker count affect only the current invocation (scoping runtime preflight and cell execution); they do not change study identity or report membership. A paid run concurrency greater than one is an explicit throughput override and disables task-image reclamation because concurrent cells may still be using the same image.

Readiness also supports deterministic sharding and per-task timeouts:

```bash
al benchmark readiness \
  --study benchmark-study/study.toml \
  --task-shard-index 1 \
  --task-shard-count 4 \
  --task-timeout 10m
```

Do not combine `--study` with `--task`. Use `al benchmark <command> --help` for the complete current flag list.

## Common failures

### Insufficient Docker disk

The error reports estimated required capacity and detected Docker capacity before pulling. Keep automatic image removal enabled, reduce the study/task scope, or free/increase Docker storage.

### Provider authentication fails during a dry run

Dry runs verify authentication because a successful dry run is meant to prove that paid execution can start. Fix the provider's repo-local authentication, then rerun the same command.

### Study directory already contains files

Choose a new `--directory` or deliberately move the existing study. `benchmark init` does not merge with or overwrite an existing non-empty directory.

### A task fails readiness

The task line distinguishes a task-specific failure from Docker capacity, registry limits, or timeout failures. Fix the named cause and rerun; already certified tasks reuse their receipts.

## Reproducibility boundary

`study.toml` and every path it references must remain within the study directory. The runner snapshots those bytes before staging or execution, then content-addresses the selection, experiments, task trees, certified environments, treatment bundle, and evidence. Editing the study or its declared inputs intentionally creates a different experiment identity rather than mutating prior results.

Use `${NAME}` placeholders for MCP credentials. The runner checks for literal credentials before staging, including in disabled servers and fields the selected transport ignores. Remove secrets from TOML comments too. Comments can reach the bundle and the field checks do not inspect them.

Treatment bundles include only the declared inputs. Keep instructions self-contained. References to excluded project-state files or paths under `guides/` fail validation before provider execution.

## Starting baseline

Every provider and arm receives the same prefix immediately before the raw task text. SWE-rebench V2 tasks are GitHub issue reports, and some task repositories include disclaimers that ask the agent to wait for a human response.

> Implement the requested fix directly in this repository and verify it with appropriate tests. You are running in a non-interactive environment: work autonomously without asking for user confirmation, input, or acknowledgment of informational disclaimers.

The instructions-and-skills arm uses the prefixed task in both the workflow's `{{task}}` placeholder and its `spec.md`. The custom-runner arm passes the same prefixed task through `$AL_BENCHMARK_TASK_FILE`.

Before execution, every arm saves and removes the task repository's top-level instruction files (`AGENTS.md`, `AGENTS.override.md`, `CLAUDE.md`, `CLAUDE.local.md`, `.claude/CLAUDE.md`, `GEMINI.md`, and `.github/copilot-instructions.md`) and marks tracked removals `skip-worktree` so `git status` stays clean. The bare arm starts with those paths absent. Treatment arms then project their declared Agent Layer instructions. Before exporting `model.patch`, the adapter restores the original files and symlinks, clears `skip-worktree`, and removes any new files at paths that were originally absent. Changes to these paths are excluded from all submissions and rejected by the host-side normalizer as a fail-closed backstop.

## Custom runner arms

An experiment in `study.toml` may declare `runner = "<relative-dir>"` to benchmark an external orchestrator or workflow engine that drives the study's locked provider through `al dispatch` inside the DeepSWE container:

```toml
[[experiments]]
name = "custom-orchestrator"
model = "codex/gpt-5.6-luna"
reasoning = "low"
config = "treatment/config.toml"
instructions = "treatment/project-instructions" # optional
runner = "runner"
```

Mode and input rules:

- `runner` selects treatment mode `custom-runner`, requires `config`, allows optional `instructions`, and rejects `skills`, `skills_source`, `entry_prompt`, and `required_dispatch_roles`.
- The directory must remain within the study directory, contain only regular files within the 4 MiB total uncompressed size cap whose deterministic `tar.gz` archive fits within the Dockerfile install chunk ceiling (3,072,000 Base64 characters across 50 chunks; install large binaries or dependencies inside `runner/setup`), include a non-empty `run` entry file, and may include an optional non-empty `setup` entry file alongside sibling lockfiles or helper files. Runner study identity hashes the deterministic `runner.tar.gz` archive (file contents, execute bits, and empty directories, so preserve empty directories across copies or Git checkouts).

Build-time installation and pinning expectations:

- During Docker image build (before runtime egress proxy lockdown), `runner/` is materialized into root-owned, non-agent-writable `/opt/agent-layer-benchmark-runner` with executable permissions on `run` (and `setup` when present).
- When `setup` is present, Pier runs it as `root` from `/opt/agent-layer-benchmark-runner` during image build without secrets (`credential_names` are never passed into build steps, and the generated Dockerfile is retained in trial artifacts).
- Pin every tool, interpreter, and dependency version installed by `setup` (using exact versions, lockfiles, and digests) so image builds remain reproducible across runs.

Runtime execution, container `PATH`, and accounting:

- At runtime, the adapter stages provider credentials, writes the task with the shared headless-autonomy prefix outside the repository to `$AL_BENCHMARK_TASK_FILE`, and executes `/opt/agent-layer-benchmark-runner/run` via Pier's container agent user (`exec_as_agent`, matching all other benchmark arms) in the task repository (default `/app` for DeepSWE; dynamically resolved for SWE-rebench V2). All non-bare benchmark treatments export `AL_BENCHMARK_WORKSPACE` both in the process environment and through the root-owned `/usr/local/bin/al` launcher (which disables provider-side Codex web search without modifying project configs); custom runners also receive `AL_BENCHMARK_TASK_FILE`, `AL_BENCHMARK_AGENT`, `AL_BENCHMARK_MODEL`, and `AL_BENCHMARK_REASONING_EFFORT`.
- For DeepSWE, Pier forces `PATH=/home/dev/.local/bin:/usr/local/bin:/usr/bin:/bin` via `--agent-env` (with `~/.nvm` sourced for Codex and `$HOME/.local/bin` prepended for Claude). For SWE-rebench V2, the container's native `PATH` is preserved. Install runner executables into `/usr/local/bin` during `setup` or invoke them via explicit paths inside `run`.
- `al` inside the container exports the root-owned locked target policy (`AL_BENCHMARK_DISPATCH_TARGETS`) to the Go runtime, so `al dispatch options` and `al dispatch start` (including leading root flags, duplicate flags, and `--reservation`) enforce the exact study target and return real availability, reservation, and quota capabilities. The `pricing.models` list in `options` still describes the full provider pricing table even when policy restricts model suggestions.
- Runner stdout/stderr are captured as bounded diagnostic artifacts (`custom-runner.stdout`, `custom-runner.stderr`, truncated on overflow rather than failing the process). On teardown, the adapter terminates the runner's process group before cancelling straggler dispatches, removes staged credentials, and collects dispatch evidence, provider sessions, and workspace patches.
- Before recording provider completion, the adapter requires at least one completed dispatch record and zero non-completed records. Cost accounting attributes all billed provider sessions to dispatched children (zero coordinator cost), and conformance requires at least one completed fresh top-level dispatch on the locked target, all dispatch records completed, and all model-bearing records on the locked target.
- `--dry-run` preflight runs build-time `setup`, provider credential staging, Antigravity/Grok `model-discovery.txt` capture, configured MCP transport preflight, and `al dispatch options` without invoking `runner/run` or provider-coordinator MCP checks.

## SWE-rebench V2 source

Select **SWE-rebench V2** in DeltaSelect to plan a study on the pinned Harbor dataset `ibragim-badertdinov/swe-rebench-07-2026@2026-07-r4`. The tool shows task languages and repositories, labels published and token-estimated costs, and exports `swe-rebench-benchmark-selection` v1 for runnable configurations. Set a budget, one to five repetitions per task, and minimum headroom as a percentage. The script's `select --min-headroom` takes the equivalent fraction from 0 to 1.

The web planner and the `select` subcommand share the same selection logic. To rebuild the checked-in planner asset from the nine pinned Hugging Face Parquet shards, run the following command from the Agent Layer source checkout. Use the same retrieval timestamp and checked-in pricing to reproduce the current bundle.

```bash
node scripts/swe-rebench-deltaselect.js build-snapshot \
  --retrieved-at 2026-12-04T15:59:54.745Z \
  --output .agent-layer/cache/swe-rebench-snapshot.json \
  --planner-output site/static/deepswe-planner/app/swe-rebench-data.js
```

SWE-rebench V2 studies keep their cache, readiness receipts, pins, and reports under `.agent-layer/state/benchmarks/swe-rebench/`, resolve each container's Git repository dynamically (`remote_workspace=auto`), export only `/logs/artifacts/model.patch` to a separate no-network verifier container, and score binary `resolved` outcomes.

## Registry availability and verification

DeepSWE execution still depends on its upstream digest-pinned ECR images. Readiness and execution preflight the selected study tasks; `--task` can narrow an explicit audit. An unfiltered `al-benchmark readiness` audits the full catalog and can download many gigabytes. Run it only deliberately on a host with sufficient Docker disk. Cached receipts do not guarantee that a later cold image pull will succeed.

Registry quota, unavailable images, Docker capacity, and provider authentication are reported as distinct infrastructure failures. Repeated retries do not establish durable availability. Preserve completed cells and receipts, then resolve the reported cause before resuming. Agent Layer does not mirror the catalog, provision AWS credentials, or rotate network addresses automatically.

Core releases require verified full CI (exact-commit `push` CI on `main` or clean-merge exact-tree same-repo PR CI) and pass signing, vulnerability scanning, notarization, and website/formula validation before tagging, with no live catalog workflow, scheduled catalog sweep, or ECR prerequisite. Mandatory CI checks the core executable's transitive dependencies and runs offline engine/CLI fixtures, including study identity, recovery, readiness failures, and reporting. A separate companion CI job runs the pinned Pier contracts against controlled Python fixtures using `make benchmark-contract-check`; it does not pull images or call providers. These tests protect our integration behavior, while actual study preflight establishes external readiness for that study at execution time.

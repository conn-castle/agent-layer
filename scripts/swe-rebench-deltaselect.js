#!/usr/bin/env node
"use strict";

const childProcess = require("node:child_process");
const crypto = require("node:crypto");
const fs = require("node:fs");
const path = require("node:path");
const { parseArgs } = require("node:util");
const { serializePlannerSnapshot } = require("./deltaselect-planner-data.js");
const {
  CORRELATION_SAMPLES, calculateTaskCalibration, calculateTaskCorrelation, mean, sampleVariance,
} = require("./deltaselect-core.js");
const {
  BENCHMARK_SOURCE, DATASET, SOURCE_URL, COMPLETE_CELL_RUNS, OFFLINE_UNGRADABLE_TASKS,
  SNAPSHOT_SCHEMA, SNAPSHOT_SCHEMA_VERSION, SELECTION_SCHEMA, SELECTION_SCHEMA_VERSION,
  COST_SOURCE_PUBLISHED, COST_SOURCE_ESTIMATED, CLAUDE_UNAVAILABLE_REASON,
  buildSWERebenchSelection,
} = require("./swe-rebench-selection.js");

const HF_DATASET_REVISION = "ed7fa382d5a6bbdd1524a0fde184f76fc88982e8";
const PINNED_PARQUET_SHARDS = Object.freeze([
  { filename: "train-00000-of-00009.parquet", sha256: "9f6f2b18a795380c67ce35f13a4a3a4885f96dd4f4f7241b39c690deeb2438fe" },
  { filename: "train-00001-of-00009.parquet", sha256: "1f14cadb6fd6dc0b1cd11624d666b520998494f56ab763a0ab7287a69839c9ca" },
  { filename: "train-00002-of-00009.parquet", sha256: "87da2f64f7257560af6cffa00e437f36560d8b22e4d551d713617cd3f7fa1cf6" },
  { filename: "train-00003-of-00009.parquet", sha256: "97bea838e0ea9f553abc852ce7d00dfc17de93ddab21e75e51a7f0200f1466e2" },
  { filename: "train-00004-of-00009.parquet", sha256: "fc1dfef9e95b453c0a0fe96b745c66200623ca0a4365053f0bc42e698ce20284" },
  { filename: "train-00005-of-00009.parquet", sha256: "cd6d4e2b9a69a93f1744e050da4a307b3f4861112b9e70f8514b8b57f6cc7f92" },
  { filename: "train-00006-of-00009.parquet", sha256: "8e6f5f0c16def9a04a156b79aa78bf9f827d525be362b13c066e0458a9f2d9ad" },
  { filename: "train-00007-of-00009.parquet", sha256: "c417597e69b38e054963581b5d1e707b55007ab732fec979cda26ff5b8382697" },
  { filename: "train-00008-of-00009.parquet", sha256: "555969d3cc01037da83408a47846443f3dcc60fbb9d3d455f739aec3aec99bb3" },
]);
const EXPECTED_TASK_COUNT = 111;
const EXPECTED_TASK_SET_SHA256 = "34fbeaa82b022acac9b89f2780bd569e4e910532855e0274b772adc00d8f3336";
const EXPECTED_CONFIG_IDS = Object.freeze([
  "claude-code", "codex", "cursor", "deepseek-v4-pro", "fable-5", "glm-5.2",
  "gpt-5.6-luna", "gpt-5.6-sol", "grok-4.5", "mimo-v2.5-pro", "minimax-m3",
  "opus-5", "qwen3.5-35b-a3b", "qwen3.6-27b", "qwen3.6-35b-a3b", "sonnet-5",
]);
const DEFAULT_PRICING_PATH = path.resolve(__dirname, "../internal/pricing/pricing.yaml");
const DEFAULT_CACHE_DIR = path.resolve(__dirname, "../.agent-layer/cache/swe-rebench-hf/multilingual_2026_07");
const REQUIRED_RATE_KEYS = ["uncached_input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens", "output_tokens"];

const PARQUET_EXTRACTOR_PYTHON = `
import json, re, sys, pyarrow.parquet as pq
paths = sys.argv[1:]
if not paths:
    raise SystemExit("No .parquet files provided")
COLUMNS = ["trajectory_id", "instance_id", "repo", "programming_language", "agent_config_id", "canonical_model", "company", "scaffold", "reasoning_effort", "run_index", "resolved", "exit_status", "trajectory"]
def extract_effort(events):
    for ev in (events[:5] if isinstance(events, list) else ()):
        for arg in ((ev.get("invocation") or {}).get("arguments") or [] if isinstance(ev, dict) else ()):
            m = re.match(r"^--effort=([A-Za-z0-9._-]+)$", str(arg)) or re.search(r"model_reasoning_effort=['\\"]?([A-Za-z0-9._-]+)['\\"]?", str(arg))
            if m: return m.group(1)
    return None
for shard in paths:
    table = pq.read_table(shard, columns=COLUMNS)
    for tid, iid, repo, lang, cfg, model, company, scaffold, effort, run_idx, resolved, exit_status, traj in zip(*(table.column(c).to_pylist() for c in COLUMNS)):
        payload = json.loads(traj) if traj else {}
        usage = payload.get("usage") if isinstance(payload, dict) and isinstance(payload.get("usage"), dict) else {}
        if effort is None and isinstance(payload, dict):
            effort = extract_effort(payload.get("events"))
        raw_tok = usage.get("tokens")
        tokens = {k: raw_tok.get(k) for k in ("input", "cached_input", "cache_creation", "output", "total")} if isinstance(raw_tok, dict) else None
        sys.stdout.write(json.dumps({
            "trajectory_id": tid, "instance_id": iid, "repo": repo, "programming_language": lang,
            "agent_config_id": cfg, "canonical_model": model, "company": company, "scaffold": scaffold,
            "reasoning_effort": effort, "run_index": run_idx, "resolved": resolved,
            "exit_status": exit_status, "cost_usd": usage.get("cost_usd"), "tokens": tokens,
        }, separators=(",", ":")) + "\\n")
`;

const compareCodeUnits = (a, b) => (a < b ? -1 : a > b ? 1 : 0);
const sha256Hex = (data) => crypto.createHash("sha256").update(data).digest("hex");
const isValidTaskId = (id) => typeof id === "string" && id.length > 0 && id.length <= 160 && /^[A-Za-z0-9][A-Za-z0-9_-]*$/.test(id);

function requireString(value, context) {
  if (typeof value !== "string" || value.trim() === "") {
    throw new Error(`${context} must be a non-empty string.`);
  }
  return value.trim();
}

function parsePricingYaml(yamlText) {
  const root = {};
  const stack = [{ indent: -1, obj: root }];
  for (const rawLine of yamlText.split(/\r?\n/)) {
    const clean = rawLine.replace(/\s+#.*$/, "");
    if (!clean.trim() || clean.trim().startsWith("#")) continue;
    const indent = clean.length - clean.trimStart().length;
    const line = clean.trim();
    const colon = line.indexOf(":");
    if (colon === -1) throw new Error(`Invalid pricing YAML line: ${rawLine}`);
    const key = line.slice(0, colon).trim();
    const val = line.slice(colon + 1).trim();
    while (stack.length > 1 && stack[stack.length - 1].indent >= indent) stack.pop();
    const parent = stack[stack.length - 1].obj;
    if (val === "") {
      parent[key] = {};
      stack.push({ indent, obj: parent[key] });
    } else {
      const num = Number(val);
      parent[key] = Number.isFinite(num) ? num : val;
    }
  }
  if (!Number.isInteger(root.unit_tokens) || root.unit_tokens <= 0) {
    throw new Error("Pricing YAML is missing a valid positive unit_tokens.");
  }
  const providers = {};
  for (const [provider, models] of Object.entries(root.providers ?? {})) {
    providers[provider] = {};
    for (const [model, raw] of Object.entries(models ?? {})) {
      const short = raw?.rates?.short_context;
      if (!short || !REQUIRED_RATE_KEYS.every((k) => Number.isFinite(short[k]) && short[k] >= 0)) {
        throw new Error(`Pricing entry ${provider}/${model} is missing complete short_context rates.`);
      }
      providers[provider][model] = { rates: { short_context: short } };
    }
  }
  return { unitTokens: root.unit_tokens, providers };
}

function lookupPricingModel(pricing, canonicalModel, scaffold = "") {
  let provider = null;
  if (scaffold === "claude-code" || canonicalModel.startsWith("claude-")) return null;
  if (scaffold === "codex" || scaffold === "grok" || scaffold === "antigravity") provider = scaffold;
  else if (canonicalModel.startsWith("gpt-")) provider = "codex";
  else if (canonicalModel.startsWith("grok-")) provider = "grok";
  else if (canonicalModel.startsWith("gemini-")) provider = "antigravity";
  const entry = provider ? pricing.providers[provider]?.[canonicalModel] : null;
  return entry ? { provider, modelKey: canonicalModel, entry } : null;
}

function estimateTrialCostFromTokens(tokens, pricingEntry, unitTokens) {
  if (!tokens || typeof tokens !== "object") return null;
  const input = tokens.input;
  const output = tokens.output;
  const cached = tokens.cached_input ?? 0;
  const creation = tokens.cache_creation ?? 0;
  if ([input, output, cached, creation].some((n) => !Number.isFinite(n) || n < 0)) return null;
  if (input === 0 && cached === 0 && creation === 0 && output === 0) return null;

  let uncached;
  if (Number.isFinite(tokens.total) && tokens.total === input + cached + creation + output) {
    uncached = input;
  } else if (input >= cached + creation) {
    uncached = input - cached - creation;
  } else {
    throw new Error(`Inconsistent token counts (input=${input}, cached_input=${cached}, cache_creation=${creation}, output=${output}, total=${tokens.total}).`);
  }
  const r = pricingEntry.rates.short_context;
  const cost =
    (uncached * r.uncached_input_tokens +
      creation * r.cache_creation_input_tokens +
      cached * r.cache_read_input_tokens +
      output * r.output_tokens) /
    unitTokens;
  return Number.isFinite(cost) && cost > 0 ? cost : null;
}

function resolveSelectorIdentity(canonicalModel, scaffold, reasoning, pricingMatch) {
  const selectorReasoning = reasoning === "n/a" ? "none" : reasoning;
  let selectorModel = null;
  if (pricingMatch) selectorModel = `${pricingMatch.provider}/${pricingMatch.modelKey}`;
  else if (scaffold === "claude-code" || canonicalModel.startsWith("claude-")) selectorModel = `claude/${canonicalModel}`;
  else if (scaffold === "codex" || scaffold === "grok" || scaffold === "antigravity") selectorModel = `${scaffold}/${canonicalModel}`;

  if (!selectorModel) {
    return { selectorModel: null, selectorReasoning: null, runnable: false, unavailableReason: "no supported al-benchmark provider/model mapping" };
  }
  if (selectorModel.startsWith("claude/")) {
    return { selectorModel, selectorReasoning, runnable: false, unavailableReason: CLAUDE_UNAVAILABLE_REASON };
  }
  return { selectorModel, selectorReasoning, runnable: true, unavailableReason: null };
}

function buildSWERebenchSnapshot(rows, pricing, provenance, options = {}) {
  const validatePinnedPopulation = options.validatePinnedPopulation !== false;
  if (!Array.isArray(rows) || rows.length === 0) {
    throw new Error("SWE-rebench snapshot requires a non-empty rows array.");
  }
  const tasksMap = new Map();
  const configsMap = new Map();
  const cellsMap = new Map();
  const seenTrialKeys = new Set();

  for (const row of rows) {
    if (!row || typeof row !== "object" || Array.isArray(row)) {
      throw new Error("Every SWE-rebench trial row must be an object.");
    }
    const trialId = requireString(row.trajectory_id, "row.trajectory_id");
    const taskId = requireString(row.instance_id, `${trialId}.instance_id`);
    if (!isValidTaskId(taskId)) throw new Error(`${trialId}.instance_id ${JSON.stringify(taskId)} is invalid.`);
    const repo = requireString(row.repo, `${trialId}.repo`);
    const language = requireString(row.programming_language, `${trialId}.programming_language`);
    const configId = requireString(row.agent_config_id, `${trialId}.agent_config_id`);
    const canonicalModel = requireString(row.canonical_model, `${trialId}.canonical_model`);
    const company = requireString(row.company, `${trialId}.company`);
    const scaffold = requireString(row.scaffold, `${trialId}.scaffold`);
    const reasoning = typeof row.reasoning_effort === "string" && row.reasoning_effort.trim() ? row.reasoning_effort.trim() : "n/a";
    if (typeof row.run_index !== "number" || !Number.isInteger(row.run_index) || row.run_index < 0 || row.run_index >= COMPLETE_CELL_RUNS) {
      throw new Error(`${trialId}.run_index must be an integer from 0 through ${COMPLETE_CELL_RUNS - 1}.`);
    }
    const runIndex = row.run_index;
    const score = typeof row.resolved === "boolean" ? (row.resolved ? 1 : 0) : row.resolved === 0 || row.resolved === 1 ? row.resolved : null;
    if (score === null) throw new Error(`${trialId}.resolved must be a boolean or 0/1.`);

    const dedupKey = `${taskId}\0${configId}\0${runIndex}`;
    if (seenTrialKeys.has(dedupKey)) throw new Error(`Duplicate trial for task=${taskId}, config=${configId}, run_index=${runIndex}.`);
    seenTrialKeys.add(dedupKey);

    const existingTask = tasksMap.get(taskId);
    if (!existingTask) {
      tasksMap.set(taskId, { id: taskId, language, repository: repo, repositoryUrl: `https://github.com/${repo}` });
    } else if (existingTask.repository !== repo || existingTask.language !== language) {
      throw new Error(`Conflicting metadata for task ${taskId}.`);
    }

    const pricingMatch = lookupPricingModel(pricing, canonicalModel, scaffold);
    let cost = null;
    let trialCostSource = null;
    if (typeof row.cost_usd === "number" && Number.isFinite(row.cost_usd) && row.cost_usd > 0) {
      cost = row.cost_usd;
      trialCostSource = COST_SOURCE_PUBLISHED;
    } else if (pricingMatch) {
      const estimated = estimateTrialCostFromTokens(row.tokens, pricingMatch.entry, pricing.unitTokens);
      if (estimated !== null) {
        cost = estimated;
        trialCostSource = COST_SOURCE_ESTIMATED;
      }
    }

    let config = configsMap.get(configId);
    if (!config) {
      config = {
        id: configId, model: canonicalModel, reasoning, scaffold, company,
        pricingMatch, costSources: new Set(), trialCount: 0, taskCount: 0, completeCostTaskCount: 0,
      };
      configsMap.set(configId, config);
    } else if (config.model !== canonicalModel || config.scaffold !== scaffold || config.reasoning !== reasoning || config.company !== company) {
      throw new Error(`Configuration ${configId} has inconsistent model/scaffold/reasoning/company across rows.`);
    }
    config.trialCount += 1;
    if (trialCostSource) config.costSources.add(trialCostSource);

    const cellId = `${taskId}\0${configId}`;
    if (!cellsMap.has(cellId)) cellsMap.set(cellId, []);
    cellsMap.get(cellId).push({ id: trialId, runIndex, score, cost, costSource: trialCostSource });
  }

  const sortedTaskIds = [...tasksMap.keys()].sort(compareCodeUnits);
  const sortedConfigIds = [...configsMap.keys()].sort(compareCodeUnits);
  if (validatePinnedPopulation) {
    if (sortedConfigIds.length !== EXPECTED_CONFIG_IDS.length || sortedConfigIds.some((id, i) => id !== EXPECTED_CONFIG_IDS[i])) {
      throw new Error(`SWE-rebench V2 snapshot requires all ${EXPECTED_CONFIG_IDS.length} pinned configurations (${EXPECTED_CONFIG_IDS.join(", ")}), found ${sortedConfigIds.length}.`);
    }
    const taskSetSha = sha256Hex(`${sortedTaskIds.join("\n")}\n`);
    if (sortedTaskIds.length !== EXPECTED_TASK_COUNT || taskSetSha !== EXPECTED_TASK_SET_SHA256) {
      throw new Error(`SWE-rebench V2 snapshot requires all ${EXPECTED_TASK_COUNT} pinned tasks (digest ${EXPECTED_TASK_SET_SHA256}), found ${sortedTaskIds.length} tasks (digest ${taskSetSha}).`);
    }
  }

  const taskCells = new Map();
  const canonicalConfigScores = new Map(sortedConfigIds.map((id) => [id, []]));
  for (const taskId of sortedTaskIds) {
    const cellsForTask = {};
    taskCells.set(taskId, cellsForTask);
    for (const configId of sortedConfigIds) {
      const trials = cellsMap.get(`${taskId}\0${configId}`);
      if (!trials || trials.length !== COMPLETE_CELL_RUNS) {
        throw new Error(`Incomplete SWE-rebench corpus: cell (${taskId}, ${configId}) has ${trials ? trials.length : 0} runs, expected ${COMPLETE_CELL_RUNS} (run_index 0..${COMPLETE_CELL_RUNS - 1}).`);
      }
      const sorted = [...trials].sort((a, b) => a.runIndex - b.runIndex || compareCodeUnits(a.id, b.id));
      for (let i = 0; i < COMPLETE_CELL_RUNS; i += 1) {
        if (sorted[i].runIndex !== i) {
          throw new Error(`Incomplete repeat indexes for cell (${taskId}, ${configId}): got [${sorted.map((t) => t.runIndex).join(", ")}].`);
        }
      }
      const scores = sorted.map((t) => t.score);
      canonicalConfigScores.get(configId).push(...scores);
      const variance = sampleVariance(scores);
      const priced = sorted.filter((t) => Number.isFinite(t.cost) && t.cost > 0);
      const costComplete = priced.length === sorted.length;
      const cellSources = [...new Set(priced.map((t) => t.costSource).filter(Boolean))].sort(compareCodeUnits);
      if (cellSources.length > 1) throw new Error(`Cell ${taskId}/${configId} mixes cost sources: ${cellSources.join(", ")}.`);
      const costs = costComplete ? priced.map((t) => t.cost) : null;
      cellsForTask[configId] = {
        n: sorted.length, mean: mean(scores), variance, sd: Math.sqrt(variance),
        costSource: cellSources[0] ?? null, costComplete, pricedTrialCount: priced.length,
        meanCost: costs ? mean(costs) : null, minCost: costs ? Math.min(...costs) : null, maxCost: costs ? Math.max(...costs) : null,
        trials: sorted.map(({ id, runIndex, score, cost }) => ({ id, runIndex, score, cost })),
      };
      const config = configsMap.get(configId);
      config.taskCount += 1;
      if (costComplete) config.completeCostTaskCount += 1;
    }
  }

  const configurations = sortedConfigIds.map((configId) => {
    const c = configsMap.get(configId);
    const sources = [...c.costSources].sort(compareCodeUnits);
    if (sources.length > 1) throw new Error(`Configuration ${c.id} mixes cost sources: ${sources.join(", ")}.`);
    const costSource = sources[0] ?? null;
    const selector = costSource
      ? resolveSelectorIdentity(c.model, c.scaffold, c.reasoning, c.pricingMatch)
      : { selectorModel: null, selectorReasoning: null, runnable: false, unavailableReason: "no published or token-estimated pricing" };
    return {
      id: c.id, model: c.model, reasoning: c.reasoning, scaffold: c.scaffold, company: c.company,
      selectorModel: selector.selectorModel, selectorReasoning: selector.selectorReasoning,
      runnable: selector.runnable, unavailableReason: selector.unavailableReason, costSource,
      pricingProvider: costSource === COST_SOURCE_ESTIMATED && c.pricingMatch ? c.pricingMatch.provider : null,
      pricingModel: costSource === COST_SOURCE_ESTIMATED && c.pricingMatch ? c.pricingMatch.modelKey : null,
      trialCount: c.trialCount, taskCount: c.taskCount, completeCostTaskCount: c.completeCostTaskCount,
      resolvedScore: mean(canonicalConfigScores.get(c.id)),
    };
  });

  const fullScores = new Map(configurations.map((c) => [c.id, c.resolvedScore]));
  const tasks = sortedTaskIds.map((taskId) => {
    const task = { ...tasksMap.get(taskId), cells: taskCells.get(taskId) ?? {} };
    return {
      ...task,
      correlation: calculateTaskCorrelation(task, fullScores, provenance.sourceSha256, COMPLETE_CELL_RUNS),
      calibration: calculateTaskCalibration(task, fullScores, COMPLETE_CELL_RUNS),
    };
  });

  const isLocalJsonl = provenance.provenanceKind === "local-jsonl";
  const localUrl = isLocalJsonl
    ? (typeof provenance.sourceUrl === "string" && provenance.sourceUrl.trim()
      ? provenance.sourceUrl.trim()
      : (typeof provenance.localPath === "string" && provenance.localPath.trim()
        ? `local-jsonl://${path.basename(provenance.localPath.trim())}`
        : requireString(provenance.sourceUrl, "provenance.sourceUrl")))
    : null;
  const sourceMetadata = {
    provenance: isLocalJsonl ? "local-jsonl" : "verified-parquet-shards",
    url: isLocalJsonl ? localUrl : (provenance.sourceUrl ?? SOURCE_URL),
    revision: isLocalJsonl ? null : (provenance.revision ?? HF_DATASET_REVISION),
    ...(isLocalJsonl && provenance.localPath ? { localPath: provenance.localPath } : {}),
    retrievedAt: provenance.retrievedAt, sha256: provenance.sourceSha256, pricingSha256: provenance.pricingSha256,
    sourceTrialCount: rows.length, usableTrialCount: rows.length,
    modelCount: new Set(configurations.map((c) => c.model)).size,
    configurationCount: configurations.length,
    pricedConfigurationCount: configurations.filter((c) => c.costSource !== null).length,
    runnableConfigurationCount: configurations.filter((c) => c.runnable === true).length,
    taskCount: tasks.length,
  };
  return {
    schema: SNAPSHOT_SCHEMA,
    schemaVersion: SNAPSHOT_SCHEMA_VERSION,
    benchmarkSource: BENCHMARK_SOURCE,
    dataset: DATASET,
    source: sourceMetadata,
    configurations,
    tasks,
    correlationMethod: {
      id: "one-run-pearson-monte-carlo-v1", samples: CORRELATION_SAMPLES, completeCellRuns: COMPLETE_CELL_RUNS,
      seed: "sha256(snapshot-sha256 + NUL + task-id), first uint32 little-endian",
      rankingStatistic: "p05", interval: ["p05", "p95"],
      fixedScore: "mean binary resolved score across all trials per configuration",
    },
    calibrationMethod: {
      id: "task-ols-inverse-residual-variance-v1",
      predictor: "mean binary resolved score for each complete five-run configuration cell",
      target: "fixed full SWE-rebench V2 configuration resolved score",
      fit: "ordinary least squares with intercept",
      residualVariance: "residual sum of squares divided by configuration count minus two",
      combination: "normalized inverse residual-variance weighted mean",
    },
    pricingMethod: {
      published: "usage.cost_usd reported directly in trajectory row",
      estimated_from_tokens: "API-equivalent cost from aggregate usage.tokens multiplied by short_context rates in internal/pricing/pricing.yaml",
      unpriced: "null costSource retained for all-configuration correlation, OLS calibration, and score comparison",
    },
  };
}

function resolveVerifiedParquetShards(parquetDir) {
  const entries = fs.readdirSync(parquetDir).filter((n) => n.endsWith(".parquet")).sort(compareCodeUnits);
  if (entries.length !== PINNED_PARQUET_SHARDS.length) {
    throw new Error(`Parquet directory ${parquetDir} has ${entries.length} shard(s); expected all ${PINNED_PARQUET_SHARDS.length} pinned shards for revision ${HF_DATASET_REVISION}.`);
  }
  const bySha = new Map(PINNED_PARQUET_SHARDS.map((shard, index) => [shard.sha256, index]));
  const orderedPaths = new Array(PINNED_PARQUET_SHARDS.length).fill(null);
  for (const name of entries) {
    const filePath = path.join(parquetDir, name);
    const digest = sha256Hex(fs.readFileSync(filePath));
    const idx = bySha.get(digest);
    if (idx === undefined) throw new Error(`Parquet shard ${name} digest ${digest} does not match any pinned shard of revision ${HF_DATASET_REVISION}.`);
    if (orderedPaths[idx] !== null) throw new Error(`Duplicate pinned parquet shard digest ${digest} (${name}).`);
    orderedPaths[idx] = filePath;
  }
  const hash = crypto.createHash("sha256");
  for (const shard of PINNED_PARQUET_SHARDS) hash.update(`${shard.filename}\0${shard.sha256}\n`);
  return { sha256: hash.digest("hex"), orderedPaths };
}

function extractParquetRows(parquetPaths) {
  const result = childProcess.spawnSync(
    "uvx",
    ["--from", "pyarrow", "python", "-c", PARQUET_EXTRACTOR_PYTHON, ...parquetPaths],
    { encoding: "utf8", maxBuffer: 256 * 1024 * 1024 },
  );
  if (result.error) throw new Error(`Failed to execute uvx pyarrow extractor: ${result.error.message}`);
  if (result.status !== 0) throw new Error(`Parquet extraction failed (exit ${result.status}): ${(result.stderr || "").trim()}`);
  return result.stdout.split(/\r?\n/).filter((l) => l.trim() !== "").map((l) => JSON.parse(l));
}

async function ensureDownloadedParquetShards(cacheDir) {
  fs.mkdirSync(cacheDir, { recursive: true });
  for (const shard of PINNED_PARQUET_SHARDS) {
    const target = path.join(cacheDir, shard.filename);
    if (fs.existsSync(target) && sha256Hex(fs.readFileSync(target)) === shard.sha256) continue;
    const url = `https://huggingface.co/datasets/nebius/SWE-rebench-leaderboard-trajectories/resolve/${HF_DATASET_REVISION}/data/multilingual_2026_07/${shard.filename}`;
    const res = await fetch(url);
    if (!res.ok) throw new Error(`Failed to download pinned parquet shard ${url} (${res.status} ${res.statusText}).`);
    const bytes = Buffer.from(await res.arrayBuffer());
    const actual = sha256Hex(bytes);
    if (actual !== shard.sha256) throw new Error(`Downloaded parquet shard ${shard.filename} digest ${actual} does not match pinned ${shard.sha256}.`);
    const tmp = `${target}.tmp.${process.pid}`;
    fs.writeFileSync(tmp, bytes);
    fs.renameSync(tmp, target);
  }
  return cacheDir;
}

const usageText = () => [
  "Usage:",
  "  swe-rebench-deltaselect.js build-snapshot [--parquet-dir DIR | --trials-jsonl PATH | --cache-dir DIR] [--pricing PATH] --output PATH [--retrieved-at ISO_UTC] [--planner-output PATH]",
  "  swe-rebench-deltaselect.js select --snapshot PATH --config ID --budget USD --repetitions 1..5 [--min-headroom 0..1] [--exclude TASK]... [--output PATH]",
].join("\n");

function parseCliArgs(argv) {
  const [command, ...rest] = argv;
  if (!command || command === "--help" || command === "-h") return { command: "help" };
  const s = { type: "string" };
  if (command === "build-snapshot") {
    const { values: v } = parseArgs({
      args: rest, strict: true, allowPositionals: false,
      options: { "parquet-dir": s, "trials-jsonl": s, "cache-dir": s, pricing: s, output: s, "retrieved-at": s, "planner-output": s },
    });
    if (!v.output) throw new Error(`Missing required argument --output.\n${usageText()}`);
    if (v["parquet-dir"] && v["trials-jsonl"]) throw new Error("Specify at most one of --parquet-dir or --trials-jsonl.");
    if (v["planner-output"] !== undefined &&
      (!v["planner-output"] || v["trials-jsonl"] || path.resolve(v["planner-output"]) === path.resolve(v.output))) {
      throw new Error("--planner-output needs a distinct output path and verified Parquet input.");
    }
    const retrievedAt = v["retrieved-at"] ?? new Date().toISOString();
    const parsed = new Date(retrievedAt);
    if (!Number.isFinite(parsed.getTime()) || parsed.toISOString() !== retrievedAt) {
      throw new Error("--retrieved-at must be an exact ISO-8601 UTC timestamp.");
    }
    return {
      command, parquetDir: v["parquet-dir"] ?? null, trialsJsonlPath: v["trials-jsonl"] ?? null,
      cacheDir: v["cache-dir"] ?? DEFAULT_CACHE_DIR, pricingPath: v.pricing ?? DEFAULT_PRICING_PATH,
      outputPath: v.output, plannerOutputPath: v["planner-output"], retrievedAt,
    };
  }
  if (command === "select") {
    const { values: v } = parseArgs({
      args: rest, strict: true, allowPositionals: false,
      options: { snapshot: s, config: s, budget: s, repetitions: s, "min-headroom": s, exclude: { type: "string", multiple: true }, output: s },
    });
    for (const req of ["snapshot", "config", "budget", "repetitions"]) {
      if (!v[req] || v[req].trim() === "") throw new Error(`Missing required argument --${req}.\n${usageText()}`);
    }
    let minHeadroom;
    if (v["min-headroom"] !== undefined) {
      if (v["min-headroom"].trim() === "") {
        throw new Error("--min-headroom must be a number between 0 and 1.");
      }
      minHeadroom = Number(v["min-headroom"]);
    }
    return {
      command, snapshotPath: v.snapshot, configId: v.config,
      budgetUsd: Number(v.budget), repetitions: Number(v.repetitions),
      minHeadroom,
      manualExclusions: (v.exclude ?? []).flatMap((x) => x.split(",")).map((x) => x.trim()).filter(Boolean),
      outputPath: v.output ?? null,
    };
  }
  throw new Error(`Unknown subcommand ${JSON.stringify(command)}.\n${usageText()}`);
}

// Embed the same CommonJS sources in a classic script for the standalone app.
function buildSWERebenchPlannerAsset(snapshot) {
  const source = (filename) => fs.readFileSync(path.join(__dirname, filename), "utf8").trim();
  return `// Generated by scripts/swe-rebench-deltaselect.js build-snapshot --planner-output. Do not edit.
"use strict";
window.__DELTASELECT_PLANNER__ = (() => {
  function loadModule(filename, factory) {
    const module = { exports: {} };
    factory(module, (id) => {
      if (id === "./deltaselect-core.js") return core;
      throw new Error("Module " + id + " is unavailable in " + filename + " in the browser.");
    });
    return module.exports;
  }
  const core = loadModule("deltaselect-core.js", (module, require) => {
${source("deltaselect-core.js")}
  });
  const sweRebench = loadModule("swe-rebench-selection.js", (module, require) => {
${source("swe-rebench-selection.js")}
  });
  const snapshot = ${serializePlannerSnapshot(snapshot, ["id", "runIndex", "score", "cost"])};
  return { core, sweRebench, snapshot };
})();
`;
}

async function main(argv) {
  const args = parseCliArgs(argv);
  if (args.command === "help") {
    console.log(usageText());
    return;
  }
  if (args.command === "build-snapshot") {
    const pricingBytes = fs.readFileSync(args.pricingPath);
    const pricing = parsePricingYaml(pricingBytes.toString("utf8"));
    let rows, sourceSha256, provenance;
    if (args.trialsJsonlPath) {
      const resolvedPath = path.resolve(args.trialsJsonlPath);
      const rawBytes = fs.readFileSync(resolvedPath);
      sourceSha256 = sha256Hex(rawBytes);
      rows = rawBytes.toString("utf8").split(/\r?\n/).filter((l) => l.trim() !== "").map((l) => JSON.parse(l));
      provenance = {
        provenanceKind: "local-jsonl",
        sourceUrl: `local-jsonl://${path.basename(resolvedPath)}`,
        localPath: resolvedPath,
        revision: null,
        sourceSha256,
        pricingSha256: sha256Hex(pricingBytes),
        retrievedAt: args.retrievedAt,
      };
    } else {
      const verified = resolveVerifiedParquetShards(args.parquetDir ?? (await ensureDownloadedParquetShards(args.cacheDir)));
      sourceSha256 = verified.sha256;
      rows = extractParquetRows(verified.orderedPaths);
      provenance = {
        provenanceKind: "verified-parquet-shards",
        sourceUrl: SOURCE_URL,
        revision: HF_DATASET_REVISION,
        sourceSha256,
        pricingSha256: sha256Hex(pricingBytes),
        retrievedAt: args.retrievedAt,
      };
    }
    const snapshot = buildSWERebenchSnapshot(rows, pricing, provenance);
    const serialized = `${JSON.stringify(snapshot)}\n`;
    fs.mkdirSync(path.dirname(path.resolve(args.outputPath)), { recursive: true });
    fs.writeFileSync(args.outputPath, serialized);
    if (args.plannerOutputPath) {
      fs.mkdirSync(path.dirname(path.resolve(args.plannerOutputPath)), { recursive: true });
      fs.writeFileSync(args.plannerOutputPath, buildSWERebenchPlannerAsset(snapshot));
    }
    console.log(JSON.stringify({
      output: args.outputPath,
      source: snapshot.source,
      pricedConfigurations: snapshot.configurations.filter((c) => c.costSource !== null).map(({ id, selectorModel, selectorReasoning, runnable, unavailableReason, costSource, completeCostTaskCount, resolvedScore }) => ({ id, selectorModel, selectorReasoning, runnable, unavailableReason, costSource, completeCostTaskCount, resolvedScore })),
      bytes: Buffer.byteLength(serialized, "utf8"),
    }));
    return;
  }

  const snapshot = JSON.parse(fs.readFileSync(args.snapshotPath, "utf8"));
  const result = buildSWERebenchSelection(snapshot, args);
  const serialized = `${JSON.stringify(result.document, null, 2)}\n`;
  if (args.outputPath) {
    fs.mkdirSync(path.dirname(path.resolve(args.outputPath)), { recursive: true });
    fs.writeFileSync(args.outputPath, serialized);
    console.log(JSON.stringify({
      output: args.outputPath,
      config: args.configId,
      selector: result.document.selector,
      selectedTasks: result.selectedCount,
      eligibleTasks: result.eligibleCount,
      estimatedPublishedSpendUsd: result.document.estimatedPublishedSpendUsd,
      baselineEstimate: result.baselineEstimate,
    }));
  } else {
    process.stdout.write(serialized);
  }
}

if (require.main === module) {
  main(process.argv.slice(2)).catch((error) => {
    console.error(`Error: ${error.message}`);
    process.exit(1);
  });
}

module.exports = {
  BENCHMARK_SOURCE, COMPLETE_CELL_RUNS, COST_SOURCE_ESTIMATED, COST_SOURCE_PUBLISHED,
  DATASET, DEFAULT_PRICING_PATH, EXPECTED_CONFIG_IDS, EXPECTED_TASK_COUNT,
  EXPECTED_TASK_SET_SHA256, HF_DATASET_REVISION, OFFLINE_UNGRADABLE_TASKS, PINNED_PARQUET_SHARDS,
  SELECTION_SCHEMA, SELECTION_SCHEMA_VERSION, SNAPSHOT_SCHEMA, SNAPSHOT_SCHEMA_VERSION, SOURCE_URL,
  buildSWERebenchPlannerAsset, buildSWERebenchSelection, buildSWERebenchSnapshot, estimateTrialCostFromTokens,
  lookupPricingModel, parseCliArgs, parsePricingYaml, resolveSelectorIdentity,
  resolveVerifiedParquetShards,
};

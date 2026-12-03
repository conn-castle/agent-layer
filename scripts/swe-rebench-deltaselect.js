#!/usr/bin/env node
"use strict";

const childProcess = require("node:child_process");
const crypto = require("node:crypto");
const fs = require("node:fs");
const path = require("node:path");
const {
  CORRELATION_SAMPLES,
  PUBLISHED_VARIANCE_DENOMINATOR,
  PUBLISHED_VARIANCE_ESTIMATOR,
  buildRows,
  calculateTaskCalibration,
  calculateTaskCorrelation,
  mean,
  sampleVariance,
  selectRowsWithinBudget,
  simulateBaseline,
} = require("./deltaselect-core.js");

const BENCHMARK_SOURCE = "swe-rebench-v2";
const DATASET = "ibragim-badertdinov/swe-rebench-07-2026@2026-07-r4";
const SOURCE_URL =
  "https://huggingface.co/datasets/nebius/SWE-rebench-leaderboard-trajectories/tree/main/data/multilingual_2026_07";
const PARQUET_API_URL =
  "https://huggingface.co/api/datasets/nebius/SWE-rebench-leaderboard-trajectories/parquet/multilingual_2026_07/train";
const COMPLETE_CELL_RUNS = 5;
const SNAPSHOT_SCHEMA = "swe-rebench-deltaselect-snapshot";
const SNAPSHOT_SCHEMA_VERSION = 1;
const SELECTION_SCHEMA = "swe-rebench-benchmark-selection";
const SELECTION_SCHEMA_VERSION = 1;
const COST_SOURCE_PUBLISHED = "published";
const COST_SOURCE_ESTIMATED = "estimated_from_tokens";
const DEFAULT_PRICING_PATH = path.resolve(
  __dirname,
  "../internal/benchmark/assets/pricing.yaml",
);
const DEFAULT_CACHE_DIR = path.resolve(
  __dirname,
  "../.agent-layer/cache/swe-rebench-hf/multilingual_2026_07",
);
const REQUIRED_RATE_KEYS = [
  "uncached_input_tokens",
  "cache_creation_input_tokens",
  "cache_read_input_tokens",
  "output_tokens",
];

const PARQUET_EXTRACTOR_PYTHON = `
import glob, json, os, re, sys
import pyarrow.parquet as pq

parquet_dir = sys.argv[1]
paths = sorted(glob.glob(os.path.join(parquet_dir, "*.parquet")))
if not paths:
    raise SystemExit(f"No .parquet files found in {parquet_dir}")

COLUMNS = [
    "trajectory_id",
    "instance_id",
    "repo",
    "programming_language",
    "agent_config_id",
    "canonical_model",
    "company",
    "scaffold",
    "reasoning_effort",
    "run_index",
    "resolved",
    "exit_status",
    "trajectory",
]

def extract_invocation_effort(events):
    if not isinstance(events, list):
        return None
    for event in events[:5]:
        if not isinstance(event, dict):
            continue
        invocation = event.get("invocation")
        if not isinstance(invocation, dict):
            continue
        arguments = invocation.get("arguments")
        if not isinstance(arguments, list):
            continue
        for arg in arguments:
            text = str(arg)
            match = re.match(r"^--effort=([A-Za-z0-9._-]+)$", text)
            if match:
                return match.group(1)
            match = re.search(r"model_reasoning_effort=['\\"]?([A-Za-z0-9._-]+)['\\"]?", text)
            if match:
                return match.group(1)
    return None

out = sys.stdout
for shard in paths:
    table = pq.read_table(shard, columns=COLUMNS)
    columns = [table.column(name).to_pylist() for name in COLUMNS]
    for (
        trajectory_id,
        instance_id,
        repo,
        language,
        agent_config_id,
        canonical_model,
        company,
        scaffold,
        reasoning_effort,
        run_index,
        resolved,
        exit_status,
        trajectory_json,
    ) in zip(*columns):
        usage = {}
        inferred_effort = reasoning_effort
        if trajectory_json:
            payload = json.loads(trajectory_json)
            if isinstance(payload, dict):
                raw_usage = payload.get("usage")
                if isinstance(raw_usage, dict):
                    usage = raw_usage
                if inferred_effort is None:
                    inferred_effort = extract_invocation_effort(payload.get("events"))
        tokens = usage.get("tokens") if isinstance(usage.get("tokens"), dict) else None
        compact_tokens = None
        if tokens is not None:
            compact_tokens = {
                "input": tokens.get("input"),
                "cached_input": tokens.get("cached_input"),
                "cache_creation": tokens.get("cache_creation"),
                "output": tokens.get("output"),
                "total": tokens.get("total"),
            }
        record = {
            "trajectory_id": trajectory_id,
            "instance_id": instance_id,
            "repo": repo,
            "programming_language": language,
            "agent_config_id": agent_config_id,
            "canonical_model": canonical_model,
            "company": company,
            "scaffold": scaffold,
            "reasoning_effort": inferred_effort,
            "run_index": run_index,
            "resolved": resolved,
            "exit_status": exit_status,
            "cost_usd": usage.get("cost_usd"),
            "tokens": compact_tokens,
        }
        out.write(json.dumps(record, separators=(",", ":")) + "\\n")
`;

/**
 * Require a non-empty string field.
 * @param {unknown} value candidate value
 * @param {string} context field context for errors
 * @returns {string} validated string
 */
function requireString(value, context) {
  if (typeof value !== "string" || value.trim() === "") {
    throw new Error(`${context} must be a non-empty string.`);
  }
  return value.trim();
}

/**
 * Parse internal/benchmark/assets/pricing.yaml without third-party dependencies.
 * @param {string} yamlText pricing YAML document
 * @returns {{unitTokens:number,providers:Record<string,Record<string,{longContextThresholdTokens:number,rates:Record<string,Record<string,number>>}>>}}
 */
function parsePricingYaml(yamlText) {
  let unitTokens = null;
  const providers = {};
  let inProviders = false;
  let currentProvider = null;
  let currentModel = null;
  let inRates = false;
  let currentBand = null;

  for (const rawLine of yamlText.split(/\r?\n/)) {
    const commentFree = rawLine.replace(/\s+#.*$/, "");
    if (commentFree.trim() === "" || commentFree.trim().startsWith("#")) {
      continue;
    }
    const indent = commentFree.length - commentFree.trimStart().length;
    const trimmed = commentFree.trim();
    const colon = trimmed.indexOf(":");
    if (colon === -1) {
      throw new Error(`Invalid pricing YAML line: ${rawLine}`);
    }
    const key = trimmed.slice(0, colon).trim();
    const rawValue = trimmed.slice(colon + 1).trim();

    if (indent === 0) {
      inProviders = key === "providers";
      currentProvider = null;
      currentModel = null;
      inRates = false;
      currentBand = null;
      if (key === "unit_tokens") {
        const parsed = Number(rawValue);
        if (!Number.isInteger(parsed) || parsed <= 0) {
          throw new Error(`Invalid pricing unit_tokens: ${rawValue}`);
        }
        unitTokens = parsed;
      }
      continue;
    }

    if (!inProviders) continue;

    if (indent === 2) {
      currentProvider = key;
      providers[currentProvider] = providers[currentProvider] ?? {};
      currentModel = null;
      inRates = false;
      currentBand = null;
    } else if (indent === 4 && currentProvider) {
      currentModel = key;
      providers[currentProvider][currentModel] = {
        longContextThresholdTokens: 0,
        rates: {},
      };
      inRates = false;
      currentBand = null;
    } else if (indent === 6 && currentProvider && currentModel) {
      if (key === "rates") {
        inRates = true;
        currentBand = null;
      } else {
        inRates = false;
        currentBand = null;
        if (key === "long_context_threshold_tokens") {
          const parsed = Number(rawValue);
          if (!Number.isFinite(parsed) || parsed < 0) {
            throw new Error(
              `Invalid long_context_threshold_tokens for ${currentProvider}/${currentModel}: ${rawValue}`,
            );
          }
          providers[currentProvider][currentModel].longContextThresholdTokens =
            parsed;
        }
      }
    } else if (indent === 8 && inRates && currentProvider && currentModel) {
      currentBand = key;
      providers[currentProvider][currentModel].rates[currentBand] = {};
    } else if (
      indent === 10 &&
      inRates &&
      currentBand &&
      currentProvider &&
      currentModel
    ) {
      const parsed = Number(rawValue);
      if (!Number.isFinite(parsed) || parsed < 0) {
        throw new Error(
          `Invalid rate ${key} for ${currentProvider}/${currentModel}.${currentBand}: ${rawValue}`,
        );
      }
      providers[currentProvider][currentModel].rates[currentBand][key] = parsed;
    }
  }

  if (!Number.isInteger(unitTokens) || unitTokens <= 0) {
    throw new Error("Pricing YAML is missing a valid positive unit_tokens.");
  }
  for (const [provider, models] of Object.entries(providers)) {
    for (const [model, entry] of Object.entries(models)) {
      const shortContext = entry.rates.short_context;
      if (
        !shortContext ||
        !REQUIRED_RATE_KEYS.every((rateKey) =>
          Number.isFinite(shortContext[rateKey]),
        )
      ) {
        throw new Error(
          `Pricing entry ${provider}/${model} is missing complete short_context rates.`,
        );
      }
    }
  }
  return { unitTokens, providers };
}

/**
 * Look up a canonical model in pricing.yaml.
 * @param {{unitTokens:number,providers:Record<string,Record<string,object>>}} pricing parsed pricing
 * @param {string} canonicalModel canonical model identifier
 * @param {string} reasoning normalized reasoning effort
 * @returns {{provider:string,modelKey:string,entry:object}|null} matched pricing entry
 */
function lookupPricingModel(pricing, canonicalModel, reasoning) {
  const providerOrder = ["codex", "grok", "antigravity"];
  for (const provider of providerOrder) {
    const models = pricing.providers[provider];
    if (!models) continue;
    if (Object.hasOwn(models, canonicalModel)) {
      return {
        provider,
        modelKey: canonicalModel,
        entry: models[canonicalModel],
      };
    }
    if (reasoning && reasoning !== "n/a") {
      const suffixed = `${canonicalModel}-${reasoning}`;
      if (Object.hasOwn(models, suffixed)) {
        return {
          provider,
          modelKey: suffixed,
          entry: models[suffixed],
        };
      }
    }
  }
  return null;
}

/**
 * Estimate API-equivalent USD cost from aggregate trajectory token usage using
 * short_context rates from internal/benchmark/assets/pricing.yaml.
 * @param {Record<string, unknown>|null|undefined} tokens trajectory usage.tokens object
 * @param {{rates:{short_context:Record<string,number>}}} pricingEntry matched pricing entry
 * @param {number} unitTokens pricing unit denominator (1,000,000)
 * @returns {number|null} estimated USD cost, or null when token counts are absent/incomplete
 */
function estimateTrialCostFromTokens(tokens, pricingEntry, unitTokens) {
  if (!tokens || typeof tokens !== "object") return null;
  const input = tokens.input;
  const output = tokens.output;
  if (
    !Number.isFinite(input) ||
    input < 0 ||
    !Number.isFinite(output) ||
    output < 0
  ) {
    return null;
  }
  const cachedInput =
    tokens.cached_input === null || tokens.cached_input === undefined
      ? 0
      : tokens.cached_input;
  const cacheCreation =
    tokens.cache_creation === null || tokens.cache_creation === undefined
      ? 0
      : tokens.cache_creation;
  if (
    !Number.isFinite(cachedInput) ||
    cachedInput < 0 ||
    !Number.isFinite(cacheCreation) ||
    cacheCreation < 0
  ) {
    return null;
  }
  if (input === 0 && cachedInput === 0 && cacheCreation === 0 && output === 0) {
    return null;
  }

  let uncachedInput;
  const total = tokens.total;
  if (
    Number.isFinite(total) &&
    total === input + cachedInput + cacheCreation + output
  ) {
    // Separate-counter convention (e.g. Claude): input already excludes cached/creation tokens.
    uncachedInput = input;
  } else if (
    Number.isFinite(total) &&
    total === input + output &&
    input >= cachedInput + cacheCreation
  ) {
    // Inclusive-input convention (e.g. OpenAI/Codex/Grok): input includes cached/creation tokens.
    uncachedInput = input - cachedInput - cacheCreation;
  } else if (input >= cachedInput + cacheCreation) {
    uncachedInput = input - cachedInput - cacheCreation;
  } else {
    throw new Error(
      `Inconsistent token counts (input=${input}, cached_input=${cachedInput}, cache_creation=${cacheCreation}, output=${output}, total=${total}).`,
    );
  }

  const rates = pricingEntry.rates.short_context;
  const cost =
    (uncachedInput * rates.uncached_input_tokens +
      cacheCreation * rates.cache_creation_input_tokens +
      cachedInput * rates.cache_read_input_tokens +
      output * rates.output_tokens) /
    unitTokens;
  return Number.isFinite(cost) && cost > 0 ? cost : null;
}

/**
 * Resolve the al-benchmark selector model/reasoning pair for a configuration.
 * @param {string} canonicalModel canonical model name
 * @param {string} scaffold published scaffold name
 * @param {string} reasoning normalized published reasoning effort
 * @param {{provider:string,modelKey:string}|null} pricingMatch matched pricing.yaml entry
 * @returns {{selectorModel:string|null,selectorReasoning:string|null}}
 */
function resolveSelectorIdentity(
  canonicalModel,
  scaffold,
  reasoning,
  pricingMatch,
) {
  const selectorReasoning = reasoning === "n/a" ? "none" : reasoning;
  if (pricingMatch) {
    return {
      selectorModel: `${pricingMatch.provider}/${pricingMatch.modelKey}`,
      selectorReasoning,
    };
  }
  if (scaffold === "claude-code" || canonicalModel.startsWith("claude-")) {
    return {
      selectorModel: `claude/${canonicalModel}`,
      selectorReasoning,
    };
  }
  return { selectorModel: null, selectorReasoning: null };
}

/**
 * Validate a SWE-rebench task identifier (matching Go validTaskNameForSource).
 * @param {string} task candidate task ID
 * @returns {boolean} true when valid
 */
function isValidSWERebenchTaskId(task) {
  return (
    typeof task === "string" &&
    task.length > 0 &&
    task.length <= 160 &&
    /^[A-Za-z0-9][A-Za-z0-9_-]*$/.test(task)
  );
}

/**
 * Build the compact, reproducible SWE-rebench V2 DeltaSelect snapshot.
 * @param {Record<string, unknown>[]} rows extracted HF trajectory rows
 * @param {{unitTokens:number,providers:Record<string,Record<string,object>>}} pricing parsed pricing.yaml
 * @param {{sourceSha256:string,pricingSha256:string,retrievedAt:string,sourceUrl?:string}} provenance source provenance
 * @returns {Record<string, unknown>} generated snapshot
 */
function buildSWERebenchSnapshot(rows, pricing, provenance) {
  if (!Array.isArray(rows) || rows.length === 0) {
    throw new Error("SWE-rebench snapshot requires a non-empty rows array.");
  }
  const sourceUrl = provenance.sourceUrl ?? SOURCE_URL;
  const tasksMap = new Map();
  const configsMap = new Map();
  const fullScoreTrials = new Map();
  const cellsMap = new Map();
  const seenTrialKeys = new Set();

  for (const row of rows) {
    if (!row || typeof row !== "object" || Array.isArray(row)) {
      throw new Error("Every SWE-rebench trial row must be an object.");
    }
    const trialId = requireString(row.trajectory_id, "row.trajectory_id");
    const taskId = requireString(row.instance_id, `${trialId}.instance_id`);
    if (!isValidSWERebenchTaskId(taskId)) {
      throw new Error(`${trialId}.instance_id ${JSON.stringify(taskId)} is invalid.`);
    }
    const repo = requireString(row.repo, `${trialId}.repo`);
    const language = requireString(
      row.programming_language,
      `${trialId}.programming_language`,
    );
    const configId = requireString(
      row.agent_config_id,
      `${trialId}.agent_config_id`,
    );
    const canonicalModel = requireString(
      row.canonical_model,
      `${trialId}.canonical_model`,
    );
    const company = requireString(row.company, `${trialId}.company`);
    const scaffold = requireString(row.scaffold, `${trialId}.scaffold`);
    const reasoning =
      typeof row.reasoning_effort === "string" &&
      row.reasoning_effort.trim() !== ""
        ? row.reasoning_effort.trim()
        : "n/a";
    const runIndex = Number(row.run_index);
    if (!Number.isInteger(runIndex) || runIndex < 0) {
      throw new Error(`${trialId}.run_index must be a non-negative integer.`);
    }
    let score;
    if (typeof row.resolved === "boolean") {
      score = row.resolved ? 1 : 0;
    } else if (row.resolved === 0 || row.resolved === 1) {
      score = row.resolved;
    } else {
      throw new Error(`${trialId}.resolved must be a boolean or 0/1.`);
    }

    const dedupKey = `${taskId}\u0000${configId}\u0000${runIndex}`;
    if (seenTrialKeys.has(dedupKey)) {
      throw new Error(
        `Duplicate trial for task=${taskId}, config=${configId}, run_index=${runIndex}.`,
      );
    }
    seenTrialKeys.add(dedupKey);

    if (!tasksMap.has(taskId)) {
      tasksMap.set(taskId, {
        id: taskId,
        language,
        repository: repo,
        repositoryUrl: `https://github.com/${repo}`,
      });
    } else {
      const existing = tasksMap.get(taskId);
      if (existing.repository !== repo || existing.language !== language) {
        throw new Error(`Conflicting metadata for task ${taskId}.`);
      }
    }

    const pricingMatch = lookupPricingModel(pricing, canonicalModel, reasoning);
    let cost = null;
    let trialCostSource = null;
    if (
      typeof row.cost_usd === "number" &&
      Number.isFinite(row.cost_usd) &&
      row.cost_usd > 0
    ) {
      cost = row.cost_usd;
      trialCostSource = COST_SOURCE_PUBLISHED;
    } else if (pricingMatch) {
      const estimated = estimateTrialCostFromTokens(
        row.tokens,
        pricingMatch.entry,
        pricing.unitTokens,
      );
      if (estimated !== null) {
        cost = estimated;
        trialCostSource = COST_SOURCE_ESTIMATED;
      }
    }

    if (!configsMap.has(configId)) {
      configsMap.set(configId, {
        id: configId,
        model: canonicalModel,
        reasoning,
        scaffold,
        company,
        pricingMatch,
        costSources: new Set(),
        trialCount: 0,
        taskCount: 0,
        completeCostTaskCount: 0,
      });
    } else {
      const config = configsMap.get(configId);
      if (
        config.model !== canonicalModel ||
        config.scaffold !== scaffold ||
        config.reasoning !== reasoning
      ) {
        throw new Error(
          `Configuration ${configId} has inconsistent model/scaffold/reasoning across rows.`,
        );
      }
    }
    const config = configsMap.get(configId);
    config.trialCount += 1;
    if (trialCostSource) config.costSources.add(trialCostSource);

    if (!fullScoreTrials.has(configId)) fullScoreTrials.set(configId, []);
    fullScoreTrials.get(configId).push(score);

    const cellId = `${taskId}\u0000${configId}`;
    if (!cellsMap.has(cellId)) cellsMap.set(cellId, []);
    cellsMap.get(cellId).push({
      id: trialId,
      runIndex,
      score,
      cost,
      costSource: trialCostSource,
    });
  }

  const taskCells = new Map();
  for (const [cellId, trials] of cellsMap.entries()) {
    const separator = cellId.indexOf("\u0000");
    const taskId = cellId.slice(0, separator);
    const configId = cellId.slice(separator + 1);
    const sortedTrials = [...trials].sort((left, right) =>
      left.id.localeCompare(right.id),
    );
    const scores = sortedTrials.map((trial) => trial.score);
    const variance = sortedTrials.length >= 2 ? sampleVariance(scores) : null;
    const pricedTrials = sortedTrials.filter(
      (trial) => Number.isFinite(trial.cost) && trial.cost > 0,
    );
    const costComplete = pricedTrials.length === sortedTrials.length;
    const cellCostSources = [
      ...new Set(pricedTrials.map((trial) => trial.costSource).filter(Boolean)),
    ];
    if (cellCostSources.length > 1) {
      throw new Error(
        `Cell ${taskId}/${configId} mixes cost sources: ${cellCostSources.join(", ")}.`,
      );
    }
    const cellCostSource = cellCostSources[0] ?? null;
    const costs = costComplete ? pricedTrials.map((trial) => trial.cost) : null;
    if (!taskCells.has(taskId)) taskCells.set(taskId, {});
    taskCells.get(taskId)[configId] = {
      n: sortedTrials.length,
      mean: mean(scores),
      variance,
      sd: variance === null ? null : Math.sqrt(variance),
      costSource: cellCostSource,
      costComplete,
      pricedTrialCount: pricedTrials.length,
      meanCost: costs ? mean(costs) : null,
      minCost: costs ? Math.min(...costs) : null,
      maxCost: costs ? Math.max(...costs) : null,
      trials: sortedTrials.map(({ id, runIndex, score, cost }) => ({
        id,
        runIndex,
        score,
        cost,
      })),
    };
    const config = configsMap.get(configId);
    config.taskCount += 1;
    if (sortedTrials.length === COMPLETE_CELL_RUNS && costComplete) {
      config.completeCostTaskCount += 1;
    }
  }

  const configurations = [...configsMap.values()]
    .sort((left, right) => left.id.localeCompare(right.id))
    .map((config) => {
      const sources = [...config.costSources];
      if (sources.length > 1) {
        throw new Error(
          `Configuration ${config.id} mixes cost sources: ${sources.join(", ")}.`,
        );
      }
      const costSource = sources[0] ?? null;
      const selector = costSource
        ? resolveSelectorIdentity(
            config.model,
            config.scaffold,
            config.reasoning,
            costSource === COST_SOURCE_ESTIMATED ? config.pricingMatch : null,
          )
        : { selectorModel: null, selectorReasoning: null };
      return {
        id: config.id,
        model: config.model,
        reasoning: config.reasoning,
        scaffold: config.scaffold,
        company: config.company,
        selectorModel: selector.selectorModel,
        selectorReasoning: selector.selectorReasoning,
        costSource,
        pricingProvider:
          costSource === COST_SOURCE_ESTIMATED
            ? config.pricingMatch.provider
            : null,
        pricingModel:
          costSource === COST_SOURCE_ESTIMATED
            ? config.pricingMatch.modelKey
            : null,
        trialCount: config.trialCount,
        taskCount: config.taskCount,
        completeCostTaskCount: config.completeCostTaskCount,
        resolvedScore: mean(fullScoreTrials.get(config.id)),
      };
    });

  const fullScores = new Map(
    configurations.map((config) => [config.id, config.resolvedScore]),
  );

  const tasks = [...tasksMap.values()]
    .sort((left, right) => left.id.localeCompare(right.id))
    .map((task) => ({ ...task, cells: taskCells.get(task.id) ?? {} }))
    .map((task) => ({
      ...task,
      correlation: calculateTaskCorrelation(
        task,
        fullScores,
        provenance.sourceSha256,
        COMPLETE_CELL_RUNS,
      ),
      calibration: calculateTaskCalibration(
        task,
        fullScores,
        COMPLETE_CELL_RUNS,
      ),
    }));

  const pricedConfigurationCount = configurations.filter(
    (config) => config.costSource !== null,
  ).length;
  const modelCount = new Set(configurations.map((config) => config.model)).size;

  return {
    schema: SNAPSHOT_SCHEMA,
    schemaVersion: SNAPSHOT_SCHEMA_VERSION,
    benchmarkSource: BENCHMARK_SOURCE,
    dataset: DATASET,
    source: {
      url: sourceUrl,
      retrievedAt: provenance.retrievedAt,
      sha256: provenance.sourceSha256,
      pricingSha256: provenance.pricingSha256,
      sourceTrialCount: rows.length,
      usableTrialCount: rows.length,
      modelCount,
      configurationCount: configurations.length,
      pricedConfigurationCount,
      taskCount: tasks.length,
    },
    configurations,
    tasks,
    correlationMethod: {
      id: "one-run-pearson-monte-carlo-v1",
      samples: CORRELATION_SAMPLES,
      completeCellRuns: COMPLETE_CELL_RUNS,
      seed: "sha256(snapshot-sha256 + NUL + task-id), first uint32 little-endian",
      rankingStatistic: "p05",
      interval: ["p05", "p95"],
      fixedScore:
        "mean binary resolved score across all trials per configuration",
    },
    calibrationMethod: {
      id: "task-ols-inverse-residual-variance-v1",
      predictor:
        "mean binary resolved score for each complete five-run configuration cell",
      target: "fixed full SWE-rebench V2 configuration resolved score",
      fit: "ordinary least squares with intercept",
      residualVariance:
        "residual sum of squares divided by configuration count minus two",
      combination: "normalized inverse residual-variance weighted mean",
    },
    pricingMethod: {
      published: "usage.cost_usd reported directly in trajectory row",
      estimated_from_tokens:
        "API-equivalent cost from aggregate usage.tokens multiplied by short_context rates in internal/benchmark/assets/pricing.yaml",
      unpriced:
        "null costSource retained for all-configuration correlation, OLS calibration, and score comparison",
    },
  };
}

/**
 * Validate a generated SWE-rebench selection document against al-benchmark invariants.
 * @param {Record<string, unknown>} selection selection document
 * @returns {void}
 */
function validateSWERebenchSelection(selection) {
  if (!selection || typeof selection !== "object") {
    throw new Error("Selection must be an object.");
  }
  if (
    selection.schema !== SELECTION_SCHEMA ||
    selection.schemaVersion !== SELECTION_SCHEMA_VERSION ||
    selection.dataset !== DATASET ||
    selection.snapshot?.url !== SOURCE_URL ||
    typeof selection.snapshot?.sha256 !== "string" ||
    !/^[0-9a-f]{64}$/.test(selection.snapshot.sha256)
  ) {
    throw new Error("Selection metadata does not match SWE-rebench V2 contract.");
  }
  const selector = selection.selector;
  if (
    !selector ||
    typeof selector.model !== "string" ||
    !selector.model.includes("/") ||
    typeof selector.reasoning !== "string" ||
    selector.reasoning.trim() === "" ||
    !Number.isFinite(selector.budgetUsd) ||
    selector.budgetUsd <= 0 ||
    !Number.isInteger(selector.iterationsPerTask) ||
    selector.iterationsPerTask < 1 ||
    selector.iterationsPerTask > COMPLETE_CELL_RUNS ||
    (selector.costSource !== COST_SOURCE_PUBLISHED &&
      selector.costSource !== COST_SOURCE_ESTIMATED)
  ) {
    throw new Error("Selection selector fields are invalid.");
  }
  if (
    !Number.isFinite(selection.estimatedPublishedSpendUsd) ||
    selection.estimatedPublishedSpendUsd <= 0 ||
    selection.estimatedPublishedSpendUsd - selector.budgetUsd > 1e-9
  ) {
    throw new Error("Selection estimated spend exceeds budget or is invalid.");
  }
  if (!Array.isArray(selection.tasks) || selection.tasks.length === 0) {
    throw new Error("Selection must include at least one task.");
  }
  const excluded = new Set();
  for (const taskId of selection.manualExclusions ?? []) {
    if (!isValidSWERebenchTaskId(taskId) || excluded.has(taskId)) {
      throw new Error(`Invalid or duplicate manual exclusion: ${taskId}`);
    }
    excluded.add(taskId);
  }
  const seen = new Set();
  let weightSum = 0;
  let costSum = 0;
  let configId = null;
  for (const task of selection.tasks) {
    if (
      !isValidSWERebenchTaskId(task.id) ||
      seen.has(task.id) ||
      excluded.has(task.id) ||
      task.repetitions !== selector.iterationsPerTask ||
      !Number.isFinite(task.weight) ||
      task.weight <= 0 ||
      !Number.isFinite(task.calibration?.intercept) ||
      !Number.isFinite(task.calibration?.slope) ||
      !Number.isFinite(task.publishedMeanCostUsd) ||
      task.publishedMeanCostUsd <= 0
    ) {
      throw new Error(`Invalid task allocation for ${task?.id}.`);
    }
    const pv = task.publishedVariance;
    if (
      !pv ||
      !Number.isInteger(pv.sampleSize) ||
      pv.sampleSize < 2 ||
      !Number.isFinite(pv.sampleVariance) ||
      pv.sampleVariance < 0 ||
      typeof pv.configurationId !== "string" ||
      pv.configurationId.trim() === "" ||
      typeof pv.publishedModel !== "string" ||
      pv.publishedModel.trim() === "" ||
      typeof pv.publishedReasoning !== "string" ||
      pv.publishedReasoning.trim() === "" ||
      pv.varianceEstimator !== PUBLISHED_VARIANCE_ESTIMATOR ||
      pv.varianceDenominator !== PUBLISHED_VARIANCE_DENOMINATOR
    ) {
      throw new Error(`Invalid publishedVariance for task ${task.id}.`);
    }
    if (configId === null) configId = pv.configurationId;
    else if (pv.configurationId !== configId) {
      throw new Error(
        `Selection mixes published configuration IDs ${configId} and ${pv.configurationId}.`,
      );
    }
    seen.add(task.id);
    weightSum += task.weight;
    costSum += task.publishedMeanCostUsd * task.repetitions;
  }
  if (
    Math.abs(weightSum - 1) > 1e-9 ||
    Math.abs(costSum - selection.estimatedPublishedSpendUsd) > 1e-9
  ) {
    throw new Error("Selection weights or costs do not reconcile.");
  }
}

/**
 * Build a validated SWE-rebench V2 selection.json document from a snapshot.
 * @param {Record<string, unknown>} snapshot SWE-rebench snapshot
 * @param {{configId:string,budgetUsd:number,repetitions:number,minHeadroom?:number,manualExclusions?:Iterable<string>}} options selector options
 * @returns {{document:Record<string,unknown>,baselineEstimate:object|null,selectedCount:number,eligibleCount:number}}
 */
function buildSWERebenchSelection(snapshot, options) {
  if (
    !snapshot ||
    snapshot.schema !== SNAPSHOT_SCHEMA ||
    snapshot.schemaVersion !== SNAPSHOT_SCHEMA_VERSION ||
    snapshot.dataset !== DATASET ||
    !Array.isArray(snapshot.configurations) ||
    !Array.isArray(snapshot.tasks)
  ) {
    throw new Error("Snapshot is missing or incompatible with SWE-rebench V2.");
  }
  const config = snapshot.configurations.find(
    (candidate) => candidate.id === options.configId,
  );
  const pricedIds = snapshot.configurations
    .filter((candidate) => candidate.costSource !== null)
    .map((candidate) => candidate.id);
  if (!config) {
    throw new Error(
      `Unknown configuration ${JSON.stringify(options.configId)}. Available priced configurations: ${pricedIds.join(", ")}.`,
    );
  }
  if (!config.costSource || !config.selectorModel || !config.selectorReasoning) {
    throw new Error(
      `Configuration ${JSON.stringify(config.id)} has no published or token-estimated pricing (costSource=null) and cannot be budget-selected. Priced configurations: ${pricedIds.join(", ")}.`,
    );
  }
  const budgetUsd = Number(options.budgetUsd);
  const repetitions = Number(options.repetitions);
  const minHeadroom =
    options.minHeadroom === undefined ? 0 : Number(options.minHeadroom);
  if (!Number.isFinite(budgetUsd) || budgetUsd <= 0) {
    throw new Error("--budget must be a positive finite USD amount.");
  }
  if (
    !Number.isInteger(repetitions) ||
    repetitions < 1 ||
    repetitions > COMPLETE_CELL_RUNS
  ) {
    throw new Error(
      `--repetitions must be an integer from 1 through ${COMPLETE_CELL_RUNS}.`,
    );
  }
  if (!Number.isFinite(minHeadroom) || minHeadroom < 0 || minHeadroom > 1) {
    throw new Error("--min-headroom must be between 0 and 1.");
  }

  const taskIds = new Set(snapshot.tasks.map((task) => task.id));
  const manualExclusions = new Set();
  for (const rawTaskId of options.manualExclusions ?? []) {
    const taskId = String(rawTaskId).trim();
    if (!taskId) continue;
    if (!taskIds.has(taskId)) {
      throw new Error(`Excluded task ${JSON.stringify(taskId)} is not in the snapshot.`);
    }
    manualExclusions.add(taskId);
  }

  const rows = buildRows(snapshot, config.id, COMPLETE_CELL_RUNS);
  const selected = selectRowsWithinBudget(
    rows,
    budgetUsd,
    repetitions,
    minHeadroom,
    manualExclusions,
  );
  const selectedRows = selected.rows.filter((row) => row.selected);
  if (selectedRows.length === 0) {
    throw new Error(
      `Budget $${budgetUsd} with ${repetitions} repetition(s) and min-headroom ${minHeadroom} selects 0 tasks for ${config.id}.`,
    );
  }

  const tasks = selectedRows.map((row) => {
    if (
      !row.cell ||
      row.cell.n < 2 ||
      !Number.isFinite(row.cell.variance) ||
      !row.cell.costComplete ||
      !Number.isFinite(row.cell.meanCost)
    ) {
      throw new Error(
        `Selected task ${row.id} is missing complete variance or cost evidence for ${config.id}.`,
      );
    }
    return {
      id: row.id,
      repetitions,
      weight: row.normalizedWeight,
      calibration: {
        intercept: row.calibration.intercept,
        slope: row.calibration.slope,
      },
      publishedMeanCostUsd: row.cell.meanCost,
      publishedVariance: {
        configurationId: config.id,
        publishedModel: config.model,
        publishedReasoning: config.reasoning,
        sampleSize: row.cell.n,
        sampleVariance: row.cell.variance,
        varianceEstimator: PUBLISHED_VARIANCE_ESTIMATOR,
        varianceDenominator: PUBLISHED_VARIANCE_DENOMINATOR,
      },
    };
  });

  const estimatedPublishedSpendUsd = tasks.reduce(
    (sum, task) => sum + task.publishedMeanCostUsd * task.repetitions,
    0,
  );
  const document = {
    schema: SELECTION_SCHEMA,
    schemaVersion: SELECTION_SCHEMA_VERSION,
    dataset: DATASET,
    snapshot: {
      url: snapshot.source.url,
      sha256: snapshot.source.sha256,
    },
    selector: {
      model: config.selectorModel,
      reasoning: config.selectorReasoning,
      budgetUsd,
      iterationsPerTask: repetitions,
      costSource: config.costSource,
    },
    estimatedPublishedSpendUsd,
    manualExclusions: [...manualExclusions].sort(),
    tasks,
  };
  validateSWERebenchSelection(document);

  const baselineEstimate = simulateBaseline(
    selected.rows,
    repetitions,
    [
      snapshot.source.sha256,
      config.id,
      repetitions,
      selectedRows.map((row) => row.id).join("\u0000"),
    ].join("\u0000"),
  );

  return {
    document,
    baselineEstimate,
    selectedCount: selectedRows.length,
    eligibleCount: rows.length - manualExclusions.size,
  };
}

/**
 * Compute deterministic SHA-256 over sorted parquet shards in a directory.
 * @param {string} parquetDir directory containing *.parquet files
 * @returns {string} lowercase 64-hex SHA-256 digest
 */
function hashParquetDirectory(parquetDir) {
  const entries = fs
    .readdirSync(parquetDir)
    .filter((name) => name.endsWith(".parquet"))
    .sort();
  if (entries.length === 0) {
    throw new Error(`No .parquet files found in ${parquetDir}.`);
  }
  const hash = crypto.createHash("sha256");
  for (const name of entries) {
    hash.update(name);
    hash.update("\u0000");
    hash.update(fs.readFileSync(path.join(parquetDir, name)));
  }
  return hash.digest("hex");
}

/**
 * Extract compact trial rows from parquet shards using uvx + pyarrow.
 * @param {string} parquetDir directory containing *.parquet files
 * @returns {Record<string, unknown>[]} extracted rows
 */
function extractParquetRows(parquetDir) {
  const result = childProcess.spawnSync(
    "uvx",
    ["--with", "pyarrow", "python3", "-c", PARQUET_EXTRACTOR_PYTHON, parquetDir],
    { encoding: "utf8", maxBuffer: 256 * 1024 * 1024 },
  );
  if (result.error) {
    throw new Error(`Failed to execute uvx pyarrow extractor: ${result.error.message}`);
  }
  if (result.status !== 0) {
    throw new Error(
      `Parquet extraction failed (exit ${result.status}): ${(result.stderr || "").trim()}`,
    );
  }
  return result.stdout
    .split(/\r?\n/)
    .filter((line) => line.trim() !== "")
    .map((line) => JSON.parse(line));
}

/**
 * Download HF parquet shards for multilingual_2026_07 into cacheDir if absent.
 * @param {string} cacheDir destination directory for parquet shards
 * @returns {Promise<string>} populated parquet directory
 */
async function ensureDownloadedParquetShards(cacheDir) {
  fs.mkdirSync(cacheDir, { recursive: true });
  const response = await fetch(PARQUET_API_URL);
  if (!response.ok) {
    throw new Error(
      `Failed to list HuggingFace parquet shards (${response.status} ${response.statusText}) from ${PARQUET_API_URL}.`,
    );
  }
  const shardUrls = await response.json();
  if (!Array.isArray(shardUrls) || shardUrls.length === 0) {
    throw new Error(`Unexpected parquet shard listing from ${PARQUET_API_URL}.`);
  }
  for (const shardUrl of shardUrls) {
    const filename = path.basename(new URL(shardUrl).pathname);
    if (!filename.endsWith(".parquet")) {
      throw new Error(`Unexpected shard URL: ${shardUrl}`);
    }
    const targetPath = path.join(cacheDir, filename);
    if (fs.existsSync(targetPath) && fs.statSync(targetPath).size > 0) {
      continue;
    }
    const shardResponse = await fetch(shardUrl);
    if (!shardResponse.ok) {
      throw new Error(
        `Failed to download parquet shard ${shardUrl} (${shardResponse.status} ${shardResponse.statusText}).`,
      );
    }
    const tempPath = `${targetPath}.tmp.${process.pid}`;
    const bytes = Buffer.from(await shardResponse.arrayBuffer());
    fs.writeFileSync(tempPath, bytes);
    fs.renameSync(tempPath, targetPath);
  }
  return cacheDir;
}

function usageText() {
  return [
    "Usage:",
    "  swe-rebench-deltaselect.js build-snapshot [--parquet-dir DIR | --trials-jsonl PATH | --cache-dir DIR] [--pricing PATH] --output PATH [--retrieved-at ISO_UTC]",
    "  swe-rebench-deltaselect.js select --snapshot PATH --config ID --budget USD --repetitions 1..5 [--min-headroom 0..1] [--exclude TASK]... [--output PATH]",
  ].join("\n");
}

/**
 * Parse CLI arguments for build-snapshot or select subcommands.
 * @param {string[]} argv process.argv.slice(2)
 * @returns {Record<string, unknown>} parsed command options
 */
function parseCliArgs(argv) {
  const command = argv[0];
  if (!command || command === "--help" || command === "-h") {
    return { command: "help" };
  }
  if (command !== "build-snapshot" && command !== "select") {
    throw new Error(`Unknown subcommand ${JSON.stringify(command)}.\n${usageText()}`);
  }
  const allowed =
    command === "build-snapshot"
      ? new Set([
          "--parquet-dir",
          "--trials-jsonl",
          "--cache-dir",
          "--pricing",
          "--output",
          "--retrieved-at",
        ])
      : new Set([
          "--snapshot",
          "--config",
          "--budget",
          "--repetitions",
          "--min-headroom",
          "--exclude",
          "--output",
        ]);
  const values = new Map();
  const excludes = [];
  for (let index = 1; index < argv.length; index += 2) {
    const flag = argv[index];
    const value = argv[index + 1];
    if (!flag?.startsWith("--") || value === undefined) {
      throw new Error(`Invalid arguments near ${flag ?? "(end)"}.\n${usageText()}`);
    }
    if (!allowed.has(flag)) {
      throw new Error(`Unknown argument ${flag} for ${command}.\n${usageText()}`);
    }
    if (flag === "--exclude") {
      for (const item of value.split(",")) {
        if (item.trim() !== "") excludes.push(item.trim());
      }
    } else {
      values.set(flag, value);
    }
  }

  if (command === "build-snapshot") {
    if (!values.has("--output")) {
      throw new Error(`Missing required argument --output.\n${usageText()}`);
    }
    if (values.has("--parquet-dir") && values.has("--trials-jsonl")) {
      throw new Error("Specify at most one of --parquet-dir or --trials-jsonl.");
    }
    const retrievedAt = values.get("--retrieved-at") ?? new Date().toISOString();
    const parsedDate = new Date(retrievedAt);
    if (
      !Number.isFinite(parsedDate.getTime()) ||
      parsedDate.toISOString() !== retrievedAt
    ) {
      throw new Error("--retrieved-at must be an exact ISO-8601 UTC timestamp.");
    }
    return {
      command,
      parquetDir: values.get("--parquet-dir") ?? null,
      trialsJsonlPath: values.get("--trials-jsonl") ?? null,
      cacheDir: values.get("--cache-dir") ?? DEFAULT_CACHE_DIR,
      pricingPath: values.get("--pricing") ?? DEFAULT_PRICING_PATH,
      outputPath: values.get("--output"),
      retrievedAt,
    };
  }

  for (const required of ["--snapshot", "--config", "--budget", "--repetitions"]) {
    if (!values.has(required)) {
      throw new Error(`Missing required argument ${required}.\n${usageText()}`);
    }
  }
  return {
    command,
    snapshotPath: values.get("--snapshot"),
    configId: values.get("--config"),
    budgetUsd: Number(values.get("--budget")),
    repetitions: Number(values.get("--repetitions")),
    minHeadroom: values.has("--min-headroom")
      ? Number(values.get("--min-headroom"))
      : 0,
    manualExclusions: excludes,
    outputPath: values.get("--output") ?? null,
  };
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
    const pricingSha256 = crypto
      .createHash("sha256")
      .update(pricingBytes)
      .digest("hex");

    let rows;
    let sourceSha256;
    if (args.trialsJsonlPath) {
      const rawBytes = fs.readFileSync(args.trialsJsonlPath);
      sourceSha256 = crypto.createHash("sha256").update(rawBytes).digest("hex");
      rows = rawBytes
        .toString("utf8")
        .split(/\r?\n/)
        .filter((line) => line.trim() !== "")
        .map((line) => JSON.parse(line));
    } else {
      const parquetDir =
        args.parquetDir ?? (await ensureDownloadedParquetShards(args.cacheDir));
      sourceSha256 = hashParquetDirectory(parquetDir);
      rows = extractParquetRows(parquetDir);
    }

    const snapshot = buildSWERebenchSnapshot(rows, pricing, {
      sourceSha256,
      pricingSha256,
      retrievedAt: args.retrievedAt,
    });
    fs.mkdirSync(path.dirname(path.resolve(args.outputPath)), {
      recursive: true,
    });
    const serialized = `${JSON.stringify(snapshot)}\n`;
    fs.writeFileSync(args.outputPath, serialized);
    console.log(
      JSON.stringify({
        output: args.outputPath,
        source: snapshot.source,
        pricedConfigurations: snapshot.configurations
          .filter((config) => config.costSource !== null)
          .map((config) => ({
            id: config.id,
            selectorModel: config.selectorModel,
            selectorReasoning: config.selectorReasoning,
            costSource: config.costSource,
            completeCostTaskCount: config.completeCostTaskCount,
            resolvedScore: config.resolvedScore,
          })),
        bytes: Buffer.byteLength(serialized, "utf8"),
      }),
    );
    return;
  }

  const snapshot = JSON.parse(fs.readFileSync(args.snapshotPath, "utf8"));
  const result = buildSWERebenchSelection(snapshot, {
    configId: args.configId,
    budgetUsd: args.budgetUsd,
    repetitions: args.repetitions,
    minHeadroom: args.minHeadroom,
    manualExclusions: args.manualExclusions,
  });
  const serialized = `${JSON.stringify(result.document, null, 2)}\n`;
  if (args.outputPath) {
    fs.mkdirSync(path.dirname(path.resolve(args.outputPath)), {
      recursive: true,
    });
    fs.writeFileSync(args.outputPath, serialized);
    console.log(
      JSON.stringify({
        output: args.outputPath,
        config: args.configId,
        selector: result.document.selector,
        selectedTasks: result.selectedCount,
        eligibleTasks: result.eligibleCount,
        estimatedPublishedSpendUsd: result.document.estimatedPublishedSpendUsd,
        baselineEstimate: result.baselineEstimate,
      }),
    );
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
  BENCHMARK_SOURCE,
  COMPLETE_CELL_RUNS,
  COST_SOURCE_ESTIMATED,
  COST_SOURCE_PUBLISHED,
  DATASET,
  DEFAULT_PRICING_PATH,
  SELECTION_SCHEMA,
  SELECTION_SCHEMA_VERSION,
  SNAPSHOT_SCHEMA,
  SNAPSHOT_SCHEMA_VERSION,
  SOURCE_URL,
  buildSWERebenchSelection,
  buildSWERebenchSnapshot,
  estimateTrialCostFromTokens,
  lookupPricingModel,
  parseCliArgs,
  parsePricingYaml,
  validateSWERebenchSelection,
};

"use strict";

const {
  PUBLISHED_VARIANCE_DENOMINATOR, PUBLISHED_VARIANCE_ESTIMATOR,
  buildRows, selectRowsWithinBudget, simulateBaseline,
} = require("./deltaselect-core.js");

const BENCHMARK_SOURCE = "swe-rebench-v2";
const DATASET = "ibragim-badertdinov/swe-rebench-07-2026@2026-07-r4";
const SOURCE_URL =
  "https://huggingface.co/datasets/nebius/SWE-rebench-leaderboard-trajectories/tree/main/data/multilingual_2026_07";
const COMPLETE_CELL_RUNS = 5;
const OFFLINE_UNGRADABLE_TASKS = Object.freeze([
  "livekit__agents-5944",
  "mvanhorn__cli-printing-press-2002",
  "ubugeeei-prod__vize-1508",
]);
const SNAPSHOT_SCHEMA = "swe-rebench-deltaselect-snapshot";
const SNAPSHOT_SCHEMA_VERSION = 1;
const SELECTION_SCHEMA = "swe-rebench-benchmark-selection";
const SELECTION_SCHEMA_VERSION = 1;
const COST_SOURCE_PUBLISHED = "published";
const COST_SOURCE_ESTIMATED = "estimated_from_tokens";
const CLAUDE_UNAVAILABLE_REASON =
  "al-benchmark fails closed on Claude OAuth authentication preflight (no non-billing token verification command)";

function isSWERebenchSnapshot(snapshot) {
  return snapshot?.schema === SNAPSHOT_SCHEMA &&
    snapshot.schemaVersion === SNAPSHOT_SCHEMA_VERSION &&
    snapshot.dataset === DATASET &&
    Array.isArray(snapshot.configurations) &&
    Array.isArray(snapshot.tasks);
}

function buildSWERebenchPlan(snapshot, options) {
  if (!isSWERebenchSnapshot(snapshot)) {
    throw new Error("Snapshot is missing or incompatible with SWE-rebench V2.");
  }
  if (snapshot.source?.provenance === "local-jsonl" || snapshot.source?.url !== SOURCE_URL) {
    throw new Error(
      `Cannot generate an al-benchmark selection from unverified snapshot source ${JSON.stringify(snapshot.source?.url ?? null)}; rebuild the snapshot from the verified pinned Parquet shards.`,
    );
  }
  const runnableIds = snapshot.configurations
    .filter((c) => c.costSource !== null && c.selectorModel && !c.selectorModel.startsWith("claude/") && c.runnable !== false)
    .map((c) => c.id);
  const config = snapshot.configurations.find((c) => c.id === options.configId);
  if (!config) throw new Error(`Unknown configuration ${JSON.stringify(options.configId)}. Runnable configurations: ${runnableIds.join(", ")}.`);
  if (!config.costSource) throw new Error(`Configuration ${JSON.stringify(config.id)} has no published or token-estimated pricing (costSource=null) and cannot be budget-selected. Runnable configurations: ${runnableIds.join(", ")}.`);
  if (!config.selectorModel || !config.selectorReasoning) throw new Error(`Configuration ${JSON.stringify(config.id)} has pricing (costSource=${config.costSource}) but no supported al-benchmark provider/model mapping. Runnable configurations: ${runnableIds.join(", ")}.`);
  if (config.runnable === false || config.selectorModel.startsWith("claude/")) {
    throw new Error(`Configuration ${JSON.stringify(config.id)} (${config.selectorModel}:${config.selectorReasoning}) is unavailable for al-benchmark execution: ${config.unavailableReason || CLAUDE_UNAVAILABLE_REASON}. Runnable configurations: ${runnableIds.join(", ")}.`);
  }

  const budgetUsd = Number(options.budgetUsd);
  const repetitions = Number(options.repetitions);
  const minHeadroom = options.minHeadroom === undefined ? 0 : Number(options.minHeadroom);
  if (!Number.isFinite(budgetUsd) || budgetUsd <= 0) throw new Error("--budget must be a positive finite USD amount.");
  if (!Number.isInteger(repetitions) || repetitions < 1 || repetitions > COMPLETE_CELL_RUNS) {
    throw new Error(`--repetitions must be an integer from 1 through ${COMPLETE_CELL_RUNS}.`);
  }
  if (!Number.isFinite(minHeadroom) || minHeadroom < 0 || minHeadroom > 1) {
    throw new Error("--min-headroom must be between 0 and 1.");
  }

  const taskIds = new Set(snapshot.tasks.map((t) => t.id));
  const manualExclusions = new Set();
  for (const raw of options.manualExclusions ?? []) {
    const id = String(raw).trim();
    if (!id) continue;
    if (!taskIds.has(id)) throw new Error(`Excluded task ${JSON.stringify(id)} is not in the snapshot.`);
    manualExclusions.add(id);
  }

  const rows = buildRows(snapshot, config.id, COMPLETE_CELL_RUNS);
  const effectiveExclusions = new Set([...manualExclusions, ...OFFLINE_UNGRADABLE_TASKS]);
  const selected = selectRowsWithinBudget(rows, budgetUsd, repetitions, minHeadroom, effectiveExclusions);
  const selectedRows = selected.rows.filter((r) => r.selected);
  if (selectedRows.length === 0) {
    return { ...selected, document: null, baselineEstimate: null };
  }

  const tasks = selectedRows.map((row) => {
    if (!row.cell || row.cell.n < 2 || !Number.isFinite(row.cell.variance) || !row.cell.costComplete || !Number.isFinite(row.cell.meanCost)) {
      throw new Error(`Selected task ${row.id} is missing complete variance or cost evidence for ${config.id}.`);
    }
    return {
      id: row.id,
      repetitions,
      weight: row.normalizedWeight,
      calibration: { intercept: row.calibration.intercept, slope: row.calibration.slope },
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

  const document = {
    schema: SELECTION_SCHEMA,
    schemaVersion: SELECTION_SCHEMA_VERSION,
    dataset: DATASET,
    snapshot: { url: snapshot.source.url, sha256: snapshot.source.sha256 },
    selector: {
      model: config.selectorModel,
      reasoning: config.selectorReasoning,
      budgetUsd,
      iterationsPerTask: repetitions,
      costSource: config.costSource,
    },
    estimatedPublishedSpendUsd: selected.estimatedSpend,
    manualExclusions: [...manualExclusions].sort(),
    tasks,
  };
  const estimateBaseline = options.estimateBaseline ?? simulateBaseline;
  const baselineEstimate = estimateBaseline(
    selected.rows,
    repetitions,
    [snapshot.source.sha256, config.id, repetitions, selectedRows.map((r) => r.id).join("\0")].join("\0"),
  );
  return { ...selected, document, baselineEstimate };
}

function buildSWERebenchSelection(snapshot, options) {
  const { document, baselineEstimate, selectedCount, eligibleCount } = buildSWERebenchPlan(snapshot, options);
  if (!document) {
    const { budgetUsd, repetitions, minHeadroom = 0, configId } = options;
    throw new Error(`Budget $${Number(budgetUsd)} with ${Number(repetitions)} repetition(s) and min-headroom ${Number(minHeadroom)} selects 0 tasks for ${configId}.`);
  }
  return { document, baselineEstimate, selectedCount, eligibleCount };
}

module.exports = {
  BENCHMARK_SOURCE, DATASET, SOURCE_URL, COMPLETE_CELL_RUNS, OFFLINE_UNGRADABLE_TASKS,
  SNAPSHOT_SCHEMA, SNAPSHOT_SCHEMA_VERSION, SELECTION_SCHEMA, SELECTION_SCHEMA_VERSION,
  COST_SOURCE_PUBLISHED, COST_SOURCE_ESTIMATED, CLAUDE_UNAVAILABLE_REASON,
  buildSWERebenchPlan, buildSWERebenchSelection, isSWERebenchSnapshot,
};

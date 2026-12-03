#!/usr/bin/env node
"use strict";

const assert = require("node:assert/strict");
const childProcess = require("node:child_process");
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const test = require("node:test");

const {
  COMPLETE_CELL_RUNS,
  COST_SOURCE_ESTIMATED,
  COST_SOURCE_PUBLISHED,
  DATASET,
  DEFAULT_PRICING_PATH,
  SELECTION_SCHEMA,
  SNAPSHOT_SCHEMA,
  SOURCE_URL,
  buildSWERebenchSelection,
  buildSWERebenchSnapshot,
  estimateTrialCostFromTokens,
  lookupPricingModel,
  parsePricingYaml,
  validateSWERebenchSelection,
} = require("./swe-rebench-deltaselect.js");

function makeFixtureRows() {
  const configs = [
    {
      id: "claude-code",
      model: "claude-fable-5",
      scaffold: "claude-code",
      company: "Anthropic",
      reasoning: "high",
      kind: "published",
      bias: 0.9,
    },
    {
      id: "codex",
      model: "gpt-5.6-sol",
      scaffold: "codex",
      company: "OpenAI",
      reasoning: "medium",
      kind: "tokens-inclusive",
      bias: 0.7,
    },
    {
      id: "grok-4.5",
      model: "grok-4.5",
      scaffold: "swelike",
      company: "xAI",
      reasoning: null,
      kind: "tokens-inclusive",
      bias: 0.45,
    },
    {
      id: "unpriced-model",
      model: "glm-5.2",
      scaffold: "swelike",
      company: "Z.ai",
      reasoning: null,
      kind: "unpriced",
      bias: 0.2,
    },
  ];
  const tasks = [
    { id: "org__repo-1", repo: "org/repo", language: "Go", difficulty: [1, 1, 0, 0] },
    { id: "org__repo-2", repo: "org/repo", language: "Python", difficulty: [1, 1, 1, 0] },
    { id: "org__repo-3", repo: "org/repo", language: "Rust", difficulty: [1, 0, 0, 0] },
    { id: "org__partial-cost-4", repo: "org/repo", language: "Java", difficulty: [1, 1, 0, 0] },
  ];
  const rows = [];
  for (const task of tasks) {
    for (let cIndex = 0; cIndex < configs.length; cIndex += 1) {
      const cfg = configs[cIndex];
      for (let run = 0; run < COMPLETE_CELL_RUNS; run += 1) {
        // Produce varied binary outcomes across configs so every task has non-zero OLS slope and residual variance.
        const threshold = (run + 0.5) / COMPLETE_CELL_RUNS;
        const p = Math.max(0.05, Math.min(0.95, cfg.bias - 0.1 * (tasks.indexOf(task) % 3) + 0.05 * task.difficulty[cIndex]));
        const resolved = threshold <= p;
        const missingClaudeCost =
          cfg.id === "claude-code" && task.id === "org__partial-cost-4" && run === 4;
        let costUsd = null;
        let tokens = null;
        if (cfg.kind === "published" && !missingClaudeCost) {
          costUsd = 1.0 + 0.1 * run + 0.25 * tasks.indexOf(task);
          tokens = { input: 50, cached_input: 100000, cache_creation: 5000, output: 2000, total: 107050 };
        } else if (cfg.kind === "tokens-inclusive") {
          const cached = 400000 + run * 10000;
          const input = cached + 80000 + tasks.indexOf(task) * 10000;
          const output = 5000 + run * 500;
          tokens = { input, cached_input: cached, cache_creation: null, output, total: input + output };
        }
        rows.push({
          trajectory_id: `${cfg.id}__run-${run}__${task.id}`,
          instance_id: task.id,
          repo: task.repo,
          programming_language: task.language,
          agent_config_id: cfg.id,
          canonical_model: cfg.model,
          company: cfg.company,
          scaffold: cfg.scaffold,
          reasoning_effort: cfg.reasoning,
          run_index: run,
          resolved,
          exit_status: "submitted",
          cost_usd: costUsd,
          tokens,
        });
      }
    }
  }
  return rows;
}

test("pricing.yaml parsing and token-cost estimation match both counter conventions", () => {
  const pricing = parsePricingYaml(fs.readFileSync(DEFAULT_PRICING_PATH, "utf8"));
  assert.equal(pricing.unitTokens, 1_000_000);

  const sol = lookupPricingModel(pricing, "gpt-5.6-sol", "medium");
  assert.ok(sol);
  assert.equal(sol.provider, "codex");
  // Inclusive-input convention (OpenAI/Codex/Grok): input=500k includes cached=400k => uncached=100k.
  // Cost = (100k*5 + 400k*0.5 + 10k*30) / 1e6 = (0.5 + 0.2 + 0.3) = 1.00 USD.
  const inclusiveCost = estimateTrialCostFromTokens(
    { input: 500_000, cached_input: 400_000, cache_creation: null, output: 10_000, total: 510_000 },
    sol.entry,
    pricing.unitTokens,
  );
  assert.ok(Math.abs(inclusiveCost - 1.0) < 1e-12);

  // Separate-counter convention (Claude): total = input + cached + cache_creation + output => uncached=input.
  const separateCost = estimateTrialCostFromTokens(
    { input: 100_000, cached_input: 400_000, cache_creation: 40_000, output: 10_000, total: 550_000 },
    sol.entry,
    pricing.unitTokens,
  );
  // Cost = (100k*5 + 40k*6.25 + 400k*0.5 + 10k*30) / 1e6 = 0.5 + 0.25 + 0.2 + 0.3 = 1.25 USD.
  assert.ok(Math.abs(separateCost - 1.25) < 1e-12);

  const grok = lookupPricingModel(pricing, "grok-4.5", "n/a");
  assert.ok(grok);
  assert.equal(grok.provider, "grok");
  assert.equal(lookupPricingModel(pricing, "glm-5.2", "n/a"), null);
  assert.equal(estimateTrialCostFromTokens(null, sol.entry, pricing.unitTokens), null);
  assert.throws(
    () =>
      parsePricingYaml(
        "unit_tokens: 1000000\nproviders:\n  codex:\n    broken:\n      rates:\n        short_context:\n          uncached_input_tokens: 1\n",
      ),
    /missing complete short_context rates/,
  );
});

test("snapshot builder is deterministic, uses all configs for calibration, and records cost provenance", () => {
  const pricing = parsePricingYaml(fs.readFileSync(DEFAULT_PRICING_PATH, "utf8"));
  const rows = makeFixtureRows();
  const provenance = {
    sourceSha256: "b".repeat(64),
    pricingSha256: "c".repeat(64),
    retrievedAt: "2026-12-03T00:00:00.000Z",
  };

  const first = buildSWERebenchSnapshot(rows, pricing, provenance);
  const second = buildSWERebenchSnapshot(rows, pricing, provenance);
  assert.deepEqual(first, second);
  assert.equal(first.schema, SNAPSHOT_SCHEMA);
  assert.equal(first.dataset, DATASET);
  assert.equal(first.source.configurationCount, 4);
  assert.equal(first.source.pricedConfigurationCount, 3);
  assert.equal(first.correlationMethod.completeCellRuns, 5);

  const byConfig = new Map(first.configurations.map((c) => [c.id, c]));
  assert.equal(byConfig.get("claude-code").costSource, COST_SOURCE_PUBLISHED);
  assert.equal(byConfig.get("claude-code").selectorModel, "claude/claude-fable-5");
  assert.equal(byConfig.get("claude-code").completeCostTaskCount, 3);
  assert.equal(byConfig.get("codex").costSource, COST_SOURCE_ESTIMATED);
  assert.equal(byConfig.get("codex").selectorModel, "codex/gpt-5.6-sol");
  assert.equal(byConfig.get("codex").completeCostTaskCount, 4);
  assert.equal(byConfig.get("grok-4.5").costSource, COST_SOURCE_ESTIMATED);
  assert.equal(byConfig.get("grok-4.5").selectorModel, "grok/grok-4.5");
  assert.equal(byConfig.get("grok-4.5").selectorReasoning, "none");
  assert.equal(byConfig.get("unpriced-model").costSource, null);
  assert.equal(byConfig.get("unpriced-model").selectorModel, null);

  // All 4 configs (including unpriced) contribute to correlation and OLS calibration.
  for (const task of first.tasks) {
    assert.equal(task.correlation.completeConfigurationCount, 4);
    assert.ok(task.calibration);
    assert.equal(task.calibration.configurationCount, 4);
  }
  const partialTask = first.tasks.find((t) => t.id === "org__partial-cost-4");
  assert.equal(partialTask.cells["claude-code"].costComplete, false);
  assert.equal(partialTask.cells["claude-code"].pricedTrialCount, 4);
  assert.equal(partialTask.cells["claude-code"].meanCost, null);
});

test("selector emits validated SWE-rebench selection, skips partial-cost cells, and rejects unpriced configs", () => {
  const pricing = parsePricingYaml(fs.readFileSync(DEFAULT_PRICING_PATH, "utf8"));
  const snapshot = buildSWERebenchSnapshot(makeFixtureRows(), pricing, {
    sourceSha256: "d".repeat(64),
    pricingSha256: "e".repeat(64),
    retrievedAt: "2026-12-03T00:00:00.000Z",
  });

  // Published config selection skips partial-cost cell and supports exclusions.
  const claude = buildSWERebenchSelection(snapshot, {
    configId: "claude-code",
    budgetUsd: 100,
    repetitions: 2,
    manualExclusions: ["org__repo-1"],
  });
  validateSWERebenchSelection(claude.document);
  assert.equal(claude.document.schema, SELECTION_SCHEMA);
  assert.equal(claude.document.dataset, DATASET);
  assert.equal(claude.document.snapshot.url, SOURCE_URL);
  assert.equal(claude.document.selector.costSource, COST_SOURCE_PUBLISHED);
  assert.deepEqual(claude.document.manualExclusions, ["org__repo-1"]);
  assert.ok(!claude.document.tasks.some((t) => t.id === "org__partial-cost-4"));
  assert.ok(!claude.document.tasks.some((t) => t.id === "org__repo-1"));
  assert.equal(claude.document.tasks.length, 2);
  assert.ok(claude.baselineEstimate.price.mean > 0);

  // Token-estimated Grok config maps reasoning n/a -> none while pinning publishedReasoning n/a.
  const grok = buildSWERebenchSelection(snapshot, {
    configId: "grok-4.5",
    budgetUsd: 100,
    repetitions: 5,
    minHeadroom: 0.1,
  });
  validateSWERebenchSelection(grok.document);
  assert.equal(grok.document.selector.model, "grok/grok-4.5");
  assert.equal(grok.document.selector.reasoning, "none");
  assert.equal(grok.document.selector.costSource, COST_SOURCE_ESTIMATED);
  assert.equal(grok.document.tasks[0].publishedVariance.publishedReasoning, "n/a");
  assert.equal(grok.document.tasks[0].publishedVariance.sampleSize, 5);

  // Unpriced config is rejected for budget selection.
  assert.throws(
    () =>
      buildSWERebenchSelection(snapshot, {
        configId: "unpriced-model",
        budgetUsd: 50,
        repetitions: 1,
      }),
    /costSource=null/,
  );
  assert.throws(
    () =>
      buildSWERebenchSelection(snapshot, {
        configId: "codex",
        budgetUsd: 50,
        repetitions: 6,
      }),
    /--repetitions must be an integer from 1 through 5/,
  );
});

test("CLI build-snapshot and select subcommands work end-to-end from trials JSONL", () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "swe-rebench-cli-"));
  try {
    const jsonlPath = path.join(tmpDir, "trials.jsonl");
    const snapshotPath = path.join(tmpDir, "snapshot.json");
    const selectionPath = path.join(tmpDir, "selection.json");
    fs.writeFileSync(
      jsonlPath,
      `${makeFixtureRows().map((row) => JSON.stringify(row)).join("\n")}\n`,
    );

    const scriptPath = path.join(__dirname, "swe-rebench-deltaselect.js");
    const buildOut = childProcess.execFileSync(
      process.execPath,
      [
        scriptPath,
        "build-snapshot",
        "--trials-jsonl",
        jsonlPath,
        "--output",
        snapshotPath,
        "--retrieved-at",
        "2026-12-03T00:00:00.000Z",
      ],
      { encoding: "utf8" },
    );
    assert.equal(JSON.parse(buildOut).source.configurationCount, 4);

    const selectOut = childProcess.execFileSync(
      process.execPath,
      [
        scriptPath,
        "select",
        "--snapshot",
        snapshotPath,
        "--config",
        "codex",
        "--budget",
        "50",
        "--repetitions",
        "2",
        "--output",
        selectionPath,
      ],
      { encoding: "utf8" },
    );
    const summary = JSON.parse(selectOut);
    assert.equal(summary.selector.costSource, COST_SOURCE_ESTIMATED);
    const written = JSON.parse(fs.readFileSync(selectionPath, "utf8"));
    validateSWERebenchSelection(written);
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

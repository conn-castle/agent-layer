#!/usr/bin/env node
"use strict";

const assert = require("node:assert/strict");
const childProcess = require("node:child_process");
const { createHash } = require("node:crypto");
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const test = require("node:test");
const vm = require("node:vm");

const {
  COMPLETE_CELL_RUNS,
  COST_SOURCE_ESTIMATED,
  COST_SOURCE_PUBLISHED,
  DATASET,
  DEFAULT_PRICING_PATH,
  EXPECTED_CONFIG_IDS,
  EXPECTED_TASK_SET_SHA256,
  HF_DATASET_REVISION,
  OFFLINE_UNGRADABLE_TASKS,
  PINNED_PARQUET_SHARDS,
  SELECTION_SCHEMA,
  SNAPSHOT_SCHEMA,
  SOURCE_URL,
  buildSWERebenchPlannerAsset,
  buildSWERebenchSelection,
  buildSWERebenchSnapshot,
  estimateTrialCostFromTokens,
  lookupPricingModel,
  parseCliArgs,
  parsePricingYaml,
  resolveSelectorIdentity,
  resolveVerifiedParquetShards,
} = require("./swe-rebench-deltaselect.js");
const { calculateTaskCalibration } = require("./deltaselect-core.js");
const { loadPlanner } = require("./deltaselect-test-browser.js");

function makeFixtureRows({ publishedNonClaude = false } = {}) {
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
      kind: publishedNonClaude ? "published" : "tokens-inclusive",
      bias: 0.7,
    },
    {
      id: "grok-4.5",
      model: "grok-4.5",
      scaffold: "swelike",
      company: "xAI",
      reasoning: null,
      kind: publishedNonClaude ? "published" : "tokens-inclusive",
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
        const threshold = (run + 0.5) / COMPLETE_CELL_RUNS;
        const p = Math.max(
          0.05,
          Math.min(
            0.95,
            cfg.bias - 0.1 * (tasks.indexOf(task) % 3) + 0.05 * task.difficulty[cIndex],
          ),
        );
        const resolved = threshold <= p ? 1 : 0;
        const missingCost =
          cfg.id === "codex" && task.id === "org__partial-cost-4" && run === 4;
        let costUsd = null;
        let tokens = null;
        if (cfg.kind === "published" && !missingCost) {
          costUsd = 1.0 + 0.1 * run + 0.25 * tasks.indexOf(task);
          tokens = { input: 50, cached_input: 100000, cache_creation: 5000, output: 2000, total: 107050 };
        } else if (cfg.kind === "tokens-inclusive" && !missingCost) {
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

test("pricing lookup enforces exact provider/model boundaries and token math matches both conventions", () => {
  const pricing = parsePricingYaml(fs.readFileSync(DEFAULT_PRICING_PATH, "utf8"));
  assert.equal(pricing.unitTokens, 1_000_000);

  const sol = lookupPricingModel(pricing, "gpt-5.6-sol", "codex");
  assert.ok(sol && sol.provider === "codex" && sol.modelKey === "gpt-5.6-sol");
  const inclusiveCost = estimateTrialCostFromTokens(
    { input: 500_000, cached_input: 400_000, cache_creation: null, output: 10_000, total: 510_000 },
    sol.entry,
    pricing.unitTokens,
  );
  assert.ok(Math.abs(inclusiveCost - 1.0) < 1e-12);
  const separateCost = estimateTrialCostFromTokens(
    { input: 100_000, cached_input: 400_000, cache_creation: 40_000, output: 10_000, total: 550_000 },
    sol.entry,
    pricing.unitTokens,
  );
  assert.ok(Math.abs(separateCost - 1.25) < 1e-12);

  // Never cross-route claude-opus-5-5 into antigravity or mutate gemini-3.5-flash into a suffixed key.
  assert.equal(lookupPricingModel(pricing, "claude-opus-5-5", "claude-code"), null);
  assert.equal(lookupPricingModel(pricing, "gemini-3.5-flash", "swelike"), null);
  const exactGemini = lookupPricingModel(pricing, "gemini-3.5-flash-high", "antigravity");
  assert.ok(exactGemini && exactGemini.provider === "antigravity" && exactGemini.modelKey === "gemini-3.5-flash-high");

  const claudeSel = resolveSelectorIdentity("claude-opus-5-5", "claude-code", "high", null);
  assert.equal(claudeSel.selectorModel, "claude/claude-opus-5-5");
  assert.equal(claudeSel.runnable, false);
});

test("snapshot builder records provenance, rejects partial population by default, and handles published non-Claude configs", () => {
  const pricing = parsePricingYaml(fs.readFileSync(DEFAULT_PRICING_PATH, "utf8"));
  const provenance = {
    sourceSha256: "b".repeat(64),
    pricingSha256: "c".repeat(64),
    retrievedAt: "2026-12-03T00:00:00.000Z",
  };

  // Default strict population validation rejects partial corpora (fewer than 111x16x5).
  assert.throws(
    () => buildSWERebenchSnapshot(makeFixtureRows(), pricing, provenance),
    /requires all 16 pinned configurations/,
  );

  // Missing repeat index is rejected even for synthetic fixtures.
  const incompleteRepeatRows = makeFixtureRows().filter(
    (row) => !(row.agent_config_id === "codex" && row.instance_id === "org__repo-1" && row.run_index === 4),
  );
  assert.throws(
    () =>
      buildSWERebenchSnapshot(incompleteRepeatRows, pricing, provenance, {
        validatePinnedPopulation: false,
      }),
    /Incomplete SWE-rebench corpus/,
  );

  // Published-cost non-Claude configs resolve selectorModel via pricingMatch and select cleanly.
  const pubSnapshot = buildSWERebenchSnapshot(
    makeFixtureRows({ publishedNonClaude: true }),
    pricing,
    provenance,
    { validatePinnedPopulation: false },
  );
  const window = {};
  vm.runInNewContext(buildSWERebenchPlannerAsset(pubSnapshot), { window });
  assert.equal(JSON.stringify(window.__DELTASELECT_PLANNER__.snapshot), JSON.stringify(pubSnapshot));
  const byCfg = new Map(pubSnapshot.configurations.map((c) => [c.id, c]));
  assert.equal(byCfg.get("codex").costSource, COST_SOURCE_PUBLISHED);
  assert.equal(byCfg.get("codex").selectorModel, "codex/gpt-5.6-sol");
  assert.equal(byCfg.get("codex").runnable, true);
  assert.equal(byCfg.get("grok-4.5").costSource, COST_SOURCE_PUBLISHED);
  assert.equal(byCfg.get("grok-4.5").selectorModel, "grok/grok-4.5");
  assert.equal(byCfg.get("grok-4.5").runnable, true);
  assert.equal(byCfg.get("claude-code").costSource, COST_SOURCE_PUBLISHED);
  assert.equal(byCfg.get("claude-code").runnable, false);
  assert.equal(byCfg.get("unpriced-model").costSource, null);

  const grokPub = buildSWERebenchSelection(pubSnapshot, {
    configId: "grok-4.5",
    budgetUsd: 100,
    repetitions: 2,
  });
  assert.equal(grokPub.document.selector.model, "grok/grok-4.5");
  assert.equal(grokPub.document.selector.reasoning, "none");
  assert.equal(grokPub.document.selector.costSource, COST_SOURCE_PUBLISHED);

  // Reversing/shuffling input rows produces bit-for-bit identical snapshot and selection bytes.
  const reversedRows = [...makeFixtureRows({ publishedNonClaude: true })].reverse();
  const reversedSnapshot = buildSWERebenchSnapshot(reversedRows, pricing, provenance, {
    validatePinnedPopulation: false,
  });
  assert.equal(JSON.stringify(reversedSnapshot), JSON.stringify(pubSnapshot));
  const reversedCodex = buildSWERebenchSelection(reversedSnapshot, {
    configId: "codex",
    budgetUsd: 100,
    repetitions: 2,
  });
  const forwardCodex = buildSWERebenchSelection(pubSnapshot, {
    configId: "codex",
    budgetUsd: 100,
    repetitions: 2,
  });
  assert.equal(
    JSON.stringify(reversedCodex.document),
    JSON.stringify(forwardCodex.document),
  );
});

test("selector validates model coherence, skips partial-cost cells, and rejects unavailable/unpriced configs", () => {
  const pricing = parsePricingYaml(fs.readFileSync(DEFAULT_PRICING_PATH, "utf8"));
  const snapshot = buildSWERebenchSnapshot(
    makeFixtureRows(),
    pricing,
    {
      sourceSha256: "d".repeat(64),
      pricingSha256: "e".repeat(64),
      retrievedAt: "2026-12-03T00:00:00.000Z",
    },
    { validatePinnedPopulation: false },
  );

  // Token-estimated codex skips partial-cost task and honors exclusions.
  const codex = buildSWERebenchSelection(snapshot, {
    configId: "codex",
    budgetUsd: 100,
    repetitions: 2,
    manualExclusions: ["org__repo-1"],
  });
  assert.equal(codex.document.schema, SELECTION_SCHEMA);
  assert.equal(codex.document.dataset, DATASET);
  assert.equal(codex.document.snapshot.url, SOURCE_URL);
  assert.equal(codex.document.selector.costSource, COST_SOURCE_ESTIMATED);
  assert.ok(!codex.document.tasks.some((t) => t.id === "org__partial-cost-4"));
  assert.ok(!codex.document.tasks.some((t) => t.id === "org__repo-1"));
  assert.equal(codex.document.tasks.length, 2);
  assert.equal(codex.eligibleCount, 2);

  // Offline-ungradable tasks are excluded from both selection and eligibleCount.
  const offlineRows = makeFixtureRows().map((row) =>
    row.instance_id === "org__repo-2"
      ? { ...row, instance_id: OFFLINE_UNGRADABLE_TASKS[0], trajectory_id: row.trajectory_id.replace("org__repo-2", OFFLINE_UNGRADABLE_TASKS[0]) }
      : row,
  );
  const offlineSnapshot = buildSWERebenchSnapshot(
    offlineRows,
    pricing,
    { sourceSha256: "d".repeat(64), pricingSha256: "e".repeat(64), retrievedAt: "2026-12-03T00:00:00.000Z" },
    { validatePinnedPopulation: false },
  );
  const offlineCodex = buildSWERebenchSelection(offlineSnapshot, { configId: "codex", budgetUsd: 100, repetitions: 2 });
  assert.ok(!offlineCodex.document.tasks.some((t) => t.id === OFFLINE_UNGRADABLE_TASKS[0]));
  assert.equal(offlineCodex.eligibleCount, 2);

  // Reject null run_index, conflicting company, constant predictors, blank --min-headroom, and record local JSONL provenance separately.
  const nullRunRows = makeFixtureRows();
  nullRunRows[0].run_index = null;
  assert.throws(
    () => buildSWERebenchSnapshot(nullRunRows, pricing, { sourceSha256: "d".repeat(64), pricingSha256: "e".repeat(64), retrievedAt: "2026-12-03T00:00:00.000Z" }, { validatePinnedPopulation: false }),
    /run_index must be an integer/,
  );
  const badCompanyRows = makeFixtureRows();
  const secondCodex = badCompanyRows.find((r) => r.agent_config_id === "codex" && r.run_index === 1);
  secondCodex.company = "DifferentCo";
  assert.throws(
    () => buildSWERebenchSnapshot(badCompanyRows, pricing, { sourceSha256: "d".repeat(64), pricingSha256: "e".repeat(64), retrievedAt: "2026-12-03T00:00:00.000Z" }, { validatePinnedPopulation: false }),
    /inconsistent model\/scaffold\/reasoning\/company/,
  );
  const constantCal = calculateTaskCalibration(
    { cells: { a: { n: 5, mean: 0.2 }, b: { n: 5, mean: 0.2 }, c: { n: 5, mean: 0.2 } } },
    new Map([["a", 0.3], ["b", 0.5], ["c", 0.8]]),
    5,
  );
  assert.equal(constantCal, null);
  assert.throws(
    () => parseCliArgs(["select", "--snapshot", "s.json", "--config", "codex", "--budget", "10", "--repetitions", "1", "--min-headroom="]),
    /--min-headroom/,
  );
  assert.equal(
    parseCliArgs(["select", "--snapshot", "s.json", "--config", "codex", "--budget", "10", "--repetitions", "1", "--min-headroom=0"]).minHeadroom,
    0,
  );
  const localSnap = buildSWERebenchSnapshot(
    makeFixtureRows(),
    pricing,
    {
      provenanceKind: "local-jsonl",
      localPath: "/tmp/export.jsonl",
      sourceSha256: "f".repeat(64),
      pricingSha256: "e".repeat(64),
      retrievedAt: "2026-12-03T00:00:00.000Z",
    },
    { validatePinnedPopulation: false },
  );
  assert.equal(localSnap.source.provenance, "local-jsonl");
  assert.equal(localSnap.source.revision, null);
  assert.equal(localSnap.source.url, "local-jsonl://export.jsonl");
  assert.throws(
    () => buildSWERebenchSelection(localSnap, { configId: "codex", budgetUsd: 100, repetitions: 2 }),
    /unverified snapshot source/,
  );

  // Unavailable claude-code (fails closed on auth preflight) and unpriced configs are rejected.
  assert.throws(
    () => buildSWERebenchSelection(snapshot, { configId: "claude-code", budgetUsd: 50, repetitions: 1 }),
    /unavailable for al-benchmark execution/,
  );
  assert.throws(
    () => buildSWERebenchSelection(snapshot, { configId: "unpriced-model", budgetUsd: 50, repetitions: 1 }),
    /costSource=null/,
  );
});

test("CLI rejects partial parquet directories and partial corpora", () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "swe-rebench-cli-"));
  try {
    // 1-shard parquet dir must be rejected by shard verification.
    fs.writeFileSync(path.join(tmpDir, "0.parquet"), "not-a-full-pinned-shard");
    assert.throws(
      () => resolveVerifiedParquetShards(tmpDir),
      /expected all 9 pinned shards/,
    );

    // Partial JSONL corpus must fail CLI build-snapshot.
    const jsonlPath = path.join(tmpDir, "partial.jsonl");
    fs.writeFileSync(
      jsonlPath,
      `${makeFixtureRows().map((row) => JSON.stringify(row)).join("\n")}\n`,
    );
    const scriptPath = path.join(__dirname, "swe-rebench-deltaselect.js");
    const run = childProcess.spawnSync(
      process.execPath,
      [
        scriptPath,
        "build-snapshot",
        "--trials-jsonl",
        jsonlPath,
        "--output",
        path.join(tmpDir, "snapshot.json"),
        "--retrieved-at",
        "2026-12-03T00:00:00.000Z",
      ],
      { encoding: "utf8" },
    );
    assert.notEqual(run.status, 0);
    assert.match(run.stderr, /requires all 16 pinned configurations/);
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("bundled planner uses the pinned SWE-rebench evidence and current selector sources", () => {
  const { snapshot } = loadPlanner();
  const asset = fs.readFileSync(path.resolve(__dirname, "../site/static/deepswe-planner/app/swe-rebench-data.js"), "utf8");
  assert.equal(asset, buildSWERebenchPlannerAsset(snapshot), "regenerate the planner asset from the verified shards");
  const sha256 = (bytes) => createHash("sha256").update(bytes).digest("hex");
  assert.equal(snapshot.source.provenance, "verified-parquet-shards");
  assert.match(snapshot.pricingMethod.estimated_from_tokens, /internal\/pricing\/pricing\.yaml/);
  assert.equal(snapshot.source.revision, HF_DATASET_REVISION);
  assert.equal(snapshot.source.sha256, sha256(PINNED_PARQUET_SHARDS.map(({ filename, sha256 }) => `${filename}\0${sha256}\n`).join("")));
  assert.equal(
    snapshot.source.pricingSha256,
    sha256(fs.readFileSync(DEFAULT_PRICING_PATH)),
  );
  assert.equal(sha256(`${snapshot.tasks.map((task) => task.id).join("\n")}\n`), EXPECTED_TASK_SET_SHA256);
  assert.deepEqual(Array.from(snapshot.configurations, (config) => config.id), EXPECTED_CONFIG_IDS);
});

test("switching benchmarks defaults to SWE-rebench V2 and preserves DeepSWE plans with its own controls", async () => {
  const { element, change, exportSelection, snapshot } = loadPlanner();
  assert.equal(element("benchmark").value, "swe-rebench");
  assert.equal(element("comparisonControls").hidden, true);
  assert.equal(element("iterations").max, 5);
  assert.equal(element("iterationsGuideLabel").textContent, "Repetitions");
  assert.equal(element("benchmarkDataset").textContent, DATASET);
  assert.match(element("model").innerHTML, /gpt-5\.6-sol · codex.*gpt-5\.6-sol · swelike/);
  change("model", "claude-code");
  assert.match(element("configurationCost").textContent, /Published cost.*Export unavailable/);
  assert.equal(element("selectionStatus").innerHTML, "Export unavailable");
  assert.equal(element("taskCountDetail").textContent, "Export unavailable");
  assert.match(element("estimateChart").innerHTML, /Export unavailable/);
  assert.equal(element("copySelection").disabled, true);
  assert.match(element("taskRows").innerHTML, /Published cost/);
  change("model", "codex");
  assert.match(element("configurationCost").textContent, /Estimated from tokens/);
  assert.ok(element("taskRows").innerHTML.includes("rust · rust-lang/rust-analyzer"));
  assert.ok(element("taskRows").innerHTML.includes("java · kestra-io/kestra"));
  assert.match(element("taskRows").innerHTML, /Offline grading unavailable/);

  change("budget", 60, "input");
  change("iterations", 6, "input");
  assert.equal(element("copySelection").disabled, true);
  change("iterations", 5, "input");
  const unrestricted = await exportSelection();
  change("minimumHeadroom", 60, "input");
  const planned = await exportSelection();
  assert.equal(planned.schema, SELECTION_SCHEMA);
  assert.equal(planned.schemaVersion, 1);
  assert.equal(planned.dataset, DATASET);
  assert.ok(planned.tasks.some(({ id }) => !unrestricted.tasks.some((task) => task.id === id)));
  assert.ok(planned.tasks.every(({ id }) => snapshot.tasks.find((task) => task.id === id).cells.codex.mean <= 0.4));
  assert.equal(JSON.stringify(planned), JSON.stringify(buildSWERebenchSelection(snapshot, {
    configId: "codex", budgetUsd: 60, repetitions: 5, minHeadroom: 0.6,
  }).document));
  assert.ok(planned.tasks.every(({ id }) => !OFFLINE_UNGRADABLE_TASKS.includes(id)));

  change("benchmark", "deepswe");
  assert.equal(element("comparisonControls").hidden, false);
  assert.equal(element("iterations").max, 4);
  assert.equal(element("iterationsGuideLabel").textContent, "Iterations");
  assert.equal(element("configurationCost").hidden, true);
  assert.doesNotMatch(element("taskRows").innerHTML, /task-metadata/);
  change("model", "gpt-5-6-luna");
  change("reasoning", "medium");
  change("budget", 2, "input");
  const deep = await exportSelection();
  assert.equal(deep.schema, "deepswe-benchmark-selection");
  assert.equal(deep.schemaVersion, 3);
  assert.equal(deep.tasks.length, 9);
  assert.equal(deep.dataset, undefined);

  change("benchmark", "swe-rebench");
  assert.deepEqual(await exportSelection(), planned);
  change("benchmark", "deepswe");
  assert.deepEqual(await exportSelection(), deep);
});

test("missing planner assets show the snapshot error and clear stale estimates", () => {
  const missingBundle = loadPlanner({ omitScript: "swe-rebench-data.js" });
  assert.match(missingBundle.element("messages").textContent, /SWE-rebench V2 snapshot is missing or incompatible/);
  assert.equal(missingBundle.element("copySelection").disabled, true);

  const { element, change } = loadPlanner({ omitScript: "data.js" });
  change("model", "codex");
  assert.equal(element("copySelection").disabled, false);
  change("benchmark", "deepswe");
  assert.match(element("messages").textContent, /DeepSWE snapshot is missing or incompatible/);
  assert.equal(element("copySelection").disabled, true);
  for (const id of ["taskCountDetail", "scoreRange", "priceRange", "comparisonStatus", "tableEnd"]) {
    assert.equal(element(id).textContent, "", id);
  }
  assert.equal(element("estimateLegend").innerHTML, "");
  assert.equal(element("comparisonStats").hidden, true);
  assert.equal(element("comparisonStatus").hidden, true);
});

test("SWE-rebench resamples only when the baseline inputs change", async () => {
  const { element, change, core, exportSelection } = loadPlanner();
  const simulateBaseline = core.simulateBaseline;
  let resamples = 0;
  core.simulateBaseline = (...args) => {
    resamples += 1;
    return simulateBaseline(...args);
  };
  change("budget", 1000, "input");
  change("model", "codex");
  assert.equal(resamples, 1);
  const first = await exportSelection();
  const estimateChart = element("estimateChart").innerHTML;
  element("selectedFilter").dispatch("click");
  element("allFilter").dispatch("click");
  change("budget", 1000, "input");
  assert.equal(element("estimateChart").innerHTML, estimateChart);
  change("budget", 1001, "input");
  assert.equal(resamples, 1);
  const updated = await exportSelection();
  assert.deepEqual(updated.tasks, first.tasks);
  assert.equal(updated.selector.budgetUsd, 1001);

  change("iterations", 2, "input");
  assert.equal(resamples, 2);
  change("budget", 20, "input");
  assert.equal(resamples, 3);
  assert.ok((await exportSelection()).tasks.length < first.tasks.length);
});

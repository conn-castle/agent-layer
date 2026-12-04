"use strict";

const CORRELATION_SAMPLES = 10_000;
const BASELINE_SAMPLES = 10_000;
const PUBLISHED_VARIANCE_ESTIMATOR = "unbiased-sample-variance";
const PUBLISHED_VARIANCE_DENOMINATOR = "n-1";

/**
 * Calculate arithmetic mean.
 * @param {number[]} values finite values
 * @returns {number} arithmetic mean
 */
function mean(values) {
  return values.reduce((sum, value) => sum + value, 0) / values.length;
}

/**
 * Calculate sample variance with an n-1 denominator.
 * @param {number[]} values at least two finite values
 * @returns {number} sample variance
 */
function sampleVariance(values) {
  const average = mean(values);
  return (
    values.reduce((sum, value) => sum + (value - average) ** 2, 0) /
    (values.length - 1)
  );
}

/**
 * Calculate a Pearson correlation, returning zero for a constant vector.
 * @param {number[]} left first finite vector
 * @param {number[]} right second finite vector of equal length
 * @returns {number} Pearson correlation
 */
function pearsonCorrelation(left, right) {
  if (left.length !== right.length || left.length < 2) {
    throw new Error(
      "Pearson correlation requires equal vectors of length two or greater.",
    );
  }
  const leftMean = mean(left);
  const rightMean = mean(right);
  let covariance = 0;
  let leftSquares = 0;
  let rightSquares = 0;
  for (let index = 0; index < left.length; index += 1) {
    const leftDelta = left[index] - leftMean;
    const rightDelta = right[index] - rightMean;
    covariance += leftDelta * rightDelta;
    leftSquares += leftDelta * leftDelta;
    rightSquares += rightDelta * rightDelta;
  }
  const denominator = Math.sqrt(leftSquares * rightSquares);
  return denominator > 0 ? covariance / denominator : 0;
}

/**
 * Calculate a type-7 empirical quantile from sorted finite values.
 * @param {number[]} sortedValues ascending finite values
 * @param {number} probability probability from zero through one
 * @returns {number} interpolated quantile
 */
function quantile(sortedValues, probability) {
  if (sortedValues.length === 0) throw new Error("Quantile requires values.");
  const position = (sortedValues.length - 1) * probability;
  const lower = Math.floor(position);
  const fraction = position - lower;
  const upper = sortedValues[Math.min(lower + 1, sortedValues.length - 1)];
  return sortedValues[lower] + fraction * (upper - sortedValues[lower]);
}

/**
 * Hash one string into an unsigned deterministic 32-bit FNV-1a seed.
 * @param {string} value seed material
 * @returns {number} unsigned 32-bit seed
 */
function deterministicSeed(value) {
  let hash = 0x811c9dc5;
  for (let index = 0; index < value.length; index += 1) {
    hash = Math.imul(hash ^ value.charCodeAt(index), 0x01000193);
  }
  return hash >>> 0;
}

/**
 * Create a deterministic unsigned 32-bit generator (Mulberry32).
 * @param {number} seed unsigned 32-bit seed
 * @returns {() => number} next unsigned 32-bit value
 */
function createGenerator(seed) {
  let state = seed >>> 0;
  return () => {
    state = (state + 0x6d2b79f5) >>> 0;
    let value = state;
    value = Math.imul(value ^ (value >>> 15), value | 1);
    value ^= value + Math.imul(value ^ (value >>> 7), value | 61);
    return (value ^ (value >>> 14)) >>> 0;
  };
}

/**
 * Calculate one task's deterministic one-run correlation distribution.
 * @param {object} task generated task with cells
 * @param {Map<string, number>} fullScores fixed full benchmark score by configuration
 * @param {string} sourceSha256 pinned source digest
 * @param {number} [completeCellRuns=4] required trials per complete configuration cell
 * @returns {object} compact correlation evidence
 */
function calculateTaskCorrelation(
  task,
  fullScores,
  sourceSha256,
  completeCellRuns = 4,
) {
  const completeCells = Object.entries(task.cells)
    .filter(
      ([configuration, cell]) =>
        cell.n === completeCellRuns && fullScores.has(configuration),
    )
    .sort(([left], [right]) => left.localeCompare(right));
  if (completeCells.length < 2) {
    return {
      completeConfigurationCount: completeCells.length,
      median: null,
      p05: null,
      p95: null,
    };
  }
  const fixedScores = completeCells.map(([configuration]) =>
    fullScores.get(configuration),
  );
  const seed = require("node:crypto")
    .createHash("sha256")
    .update(`${sourceSha256}\u0000${task.id}`)
    .digest()
    .readUInt32LE(0);
  const nextValue = createGenerator(seed);
  const sampledScores = Array(completeCells.length);
  const correlations = Array(CORRELATION_SAMPLES);
  for (let sample = 0; sample < CORRELATION_SAMPLES; sample += 1) {
    for (let index = 0; index < completeCells.length; index += 1) {
      const trials = completeCells[index][1].trials;
      sampledScores[index] = trials[nextValue() % completeCellRuns].score;
    }
    correlations[sample] = pearsonCorrelation(sampledScores, fixedScores);
  }
  correlations.sort((left, right) => left - right);
  return {
    completeConfigurationCount: completeCells.length,
    median: quantile(correlations, 0.5),
    p05: quantile(correlations, 0.05),
    p95: quantile(correlations, 0.95),
  };
}

/**
 * Fit one task's mean score to the fixed full benchmark configuration score.
 * @param {object} task generated task with cells
 * @param {Map<string, number>} fullScores fixed full benchmark score by configuration
 * @param {number} [completeCellRuns=4] required trials per complete configuration cell
 * @returns {object|null} ordinary least-squares calibration and precision
 */
function calculateTaskCalibration(task, fullScores, completeCellRuns = 4) {
  const observations = Object.entries(task.cells)
    .filter(
      ([configuration, cell]) =>
        cell.n === completeCellRuns && fullScores.has(configuration),
    )
    .map(([configuration, cell]) => ({
      predictor: cell.mean,
      target: fullScores.get(configuration),
    }));
  if (observations.length < 3) return null;
  if (
    observations.every(
      (observation) => observation.predictor === observations[0].predictor,
    )
  ) {
    return null;
  }

  const predictorMean = mean(
    observations.map((observation) => observation.predictor),
  );
  const targetMean = mean(
    observations.map((observation) => observation.target),
  );
  let crossProduct = 0;
  let predictorSquares = 0;
  for (const observation of observations) {
    const predictorDelta = observation.predictor - predictorMean;
    crossProduct += predictorDelta * (observation.target - targetMean);
    predictorSquares += predictorDelta * predictorDelta;
  }
  if (predictorSquares <= 0) return null;

  const slope = crossProduct / predictorSquares;
  const intercept = targetMean - slope * predictorMean;
  const residualSquares = observations.reduce((sum, observation) => {
    const residual =
      observation.target - (intercept + slope * observation.predictor);
    return sum + residual * residual;
  }, 0);
  const residualVariance = residualSquares / (observations.length - 2);
  if (!Number.isFinite(residualVariance) || residualVariance <= 0) return null;

  return {
    configurationCount: observations.length,
    intercept,
    slope,
    residualVariance,
    precisionWeight: 1 / residualVariance,
  };
}

/**
 * Build fixed correlation rows with optional configuration-specific evidence.
 * @param {object} snapshot planner snapshot
 * @param {string} configurationId selected configuration identifier
 * @param {number} [completeCellRuns] required runs per complete cell
 * @returns {object[]} rows sorted by conservative correlation
 */
function buildRows(
  snapshot,
  configurationId,
  completeCellRuns = snapshot.correlationMethod?.completeCellRuns ?? 4,
) {
  return snapshot.tasks
    .map((task) => {
      const cell = task.cells[configurationId];
      return {
        id: task.id,
        correlation: task.correlation,
        calibration: task.calibration,
        cell: cell?.n === completeCellRuns ? cell : null,
      };
    })
    .sort(
      (left, right) =>
        (right.correlation.p05 ?? -Infinity) -
          (left.correlation.p05 ?? -Infinity) ||
        (right.correlation.median ?? -Infinity) -
          (left.correlation.median ?? -Infinity) ||
        left.id.localeCompare(right.id),
    );
}

/**
 * Mark the highest-ranked affordable rows using expected selected-model cost.
 * @param {object[]} rows correlation-ranked task rows
 * @param {number} budget total expected budget in USD
 * @param {number} iterations uniform number of runs per selected task
 * @param {number} [minimumHeadroom=0] minimum required score headroom from zero through one
 * @param {Set<string>} [manualExclusions] task IDs excluded before budget walking
 * @param {object} [options] benchmark-specific selection options
 * @param {boolean} [options.allowZeroCost=false] allow cells with zero mean cost
 * @returns {{rows:object[],eligibleCount:number,selectedCount:number,estimatedSpend:number}} selection
 */
function selectRowsWithinBudget(
  rows,
  budget,
  iterations,
  minimumHeadroom = 0,
  manualExclusions = new Set(),
  { allowZeroCost = false } = {},
) {
  let remaining = Number.isFinite(budget) && budget >= 0 ? budget : 0;
  const repetitions =
    Number.isInteger(iterations) && iterations >= 1 ? iterations : NaN;
  const requiredHeadroom =
    Number.isFinite(minimumHeadroom) &&
    minimumHeadroom >= 0 &&
    minimumHeadroom <= 1
      ? minimumHeadroom
      : NaN;
  let eligibleCount = 0;
  let selectedCount = 0;
  let estimatedSpend = 0;
  let totalPrecision = 0;
  const budgetedRows = rows.map((row) => {
    const meanCost = row.cell?.meanCost;
    const cost =
      row.cell &&
      row.calibration &&
      Number.isFinite(meanCost) &&
      (meanCost > 0 || (allowZeroCost && meanCost === 0))
        ? meanCost * repetitions
        : Infinity;
    const headroom = row.cell ? 1 - row.cell.mean : -Infinity;
    const eligible =
      Number.isFinite(requiredHeadroom) &&
      !manualExclusions.has(row.id) &&
      headroom + 1e-9 >= requiredHeadroom &&
      Number.isFinite(cost);
    if (eligible) {
      eligibleCount += 1;
    }
    const selected = eligible && cost <= remaining + 1e-9;
    if (selected) {
      remaining -= cost;
      estimatedSpend += cost;
      selectedCount += 1;
      totalPrecision += row.calibration.precisionWeight;
    }
    return { ...row, selected };
  });
  const selectedRows = budgetedRows.map((row) => ({
    ...row,
    normalizedWeight:
      row.selected && totalPrecision > 0
        ? row.calibration.precisionWeight / totalPrecision
        : null,
  }));
  return { rows: selectedRows, eligibleCount, selectedCount, estimatedSpend };
}

/**
 * Generate the selected baseline proxy's empirical score and price ranges.
 * @param {object[]} rows selected and normalized task rows
 * @param {number} iterations uniform number of runs per task
 * @param {string} seedMaterial deterministic selection identity
 * @param {number} [sampleCount=BASELINE_SAMPLES] number of resamples
 * @returns {{score:{mean:number,p05:number,p95:number},price:{mean:number,p05:number,p95:number}|null}|null} estimate
 */
function simulateBaseline(rows, iterations, seedMaterial, sampleCount = BASELINE_SAMPLES) {
  const selected = rows.filter((row) => row.selected);
  if (
    selected.length === 0 ||
    !Number.isInteger(iterations) ||
    iterations < 1
  ) {
    return null;
  }
  const nextValue = createGenerator(deterministicSeed(seedMaterial));
  const scores = Array(sampleCount);
  const hasCompletePrices = selected.every((row) =>
    row.cell.trials.every((trial) => Number.isFinite(trial.cost)),
  );
  const prices = hasCompletePrices ? Array(sampleCount) : null;
  for (let sample = 0; sample < sampleCount; sample += 1) {
    let weightedScore = 0;
    let totalPrice = 0;
    for (const row of selected) {
      let taskScore = 0;
      for (let iteration = 0; iteration < iterations; iteration += 1) {
        const trial = row.cell.trials[nextValue() % row.cell.trials.length];
        taskScore += trial.score;
        if (prices) totalPrice += trial.cost;
      }
      const averageTaskScore = taskScore / iterations;
      weightedScore +=
        row.normalizedWeight *
        (row.calibration.intercept + row.calibration.slope * averageTaskScore);
    }
    scores[sample] = weightedScore;
    if (prices) prices[sample] = totalPrice;
  }
  scores.sort((left, right) => left - right);
  if (prices) prices.sort((left, right) => left - right);
  return {
    score: {
      mean: mean(scores),
      p05: quantile(scores, 0.05),
      p95: quantile(scores, 0.95),
    },
    price: prices
      ? {
          mean: mean(prices),
          p05: quantile(prices, 0.05),
          p95: quantile(prices, 0.95),
        }
      : null,
  };
}

module.exports = {
  BASELINE_SAMPLES,
  CORRELATION_SAMPLES,
  PUBLISHED_VARIANCE_DENOMINATOR,
  PUBLISHED_VARIANCE_ESTIMATOR,
  buildRows,
  calculateTaskCalibration,
  calculateTaskCorrelation,
  createGenerator,
  deterministicSeed,
  mean,
  pearsonCorrelation,
  quantile,
  sampleVariance,
  selectRowsWithinBudget,
  simulateBaseline,
};

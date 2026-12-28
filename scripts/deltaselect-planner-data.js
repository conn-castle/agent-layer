"use strict";

const { isDeepStrictEqual } = require("node:util");

// Use the same ordered field names to pack trials and generate the browser decoder.
function serializePlannerSnapshot(snapshot, trialFields) {
  const packed = structuredClone(snapshot);
  for (const task of packed.tasks) {
    for (const cell of Object.values(task.cells)) {
      cell.trials = cell.trials.map((trial) => {
        const keys = Object.keys(trial);
        if (!isDeepStrictEqual(keys, trialFields)) {
          throw new Error(
            `Unexpected fields for trial ${trial.id} in task ${task.id}: expected [${trialFields}], got [${keys}].`,
          );
        }
        return Object.values(trial);
      });
    }
  }
  const json = JSON.stringify(packed).replaceAll("<", "\\u003c");
  const fields = trialFields.join(", ");
  return `(() => {
  const snapshot = ${json};
  for (const task of snapshot.tasks) {
    for (const cell of Object.values(task.cells)) {
      cell.trials = cell.trials.map(([${fields}]) => ({ ${fields} }));
    }
  }
  return snapshot;
})()`;
}

module.exports = { serializePlannerSnapshot };

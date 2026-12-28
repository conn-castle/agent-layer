"use strict";

// Use the same ordered field names to pack trials and generate the browser decoder.
function serializePlannerSnapshot(snapshot, trialFields) {
  const json = JSON.stringify(snapshot, (key, value) =>
    key === "trials"
      ? value.map((trial) => trialFields.map((field) => trial[field]))
      : value,
  ).replaceAll("<", "\\u003c");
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

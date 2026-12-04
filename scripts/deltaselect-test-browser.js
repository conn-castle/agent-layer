"use strict";

const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

const app = path.resolve(__dirname, "../site/static/deepswe-planner/app");
const html = fs.readFileSync(path.join(app, "index.html"), "utf8");

// Exercise the page's event handlers and export actions without browser dependencies in CI.
function loadPlanner({ omitScript } = {}) {
  const elements = new Map([...html.matchAll(/\bid="([^"]+)"/g)].map(([, id]) => {
    const events = new Map();
    return [id, {
      value: "",
      get valueAsNumber() { return this.value === "" ? NaN : Number(this.value); },
      classList: { add() {}, remove() {}, toggle() {} },
      setAttribute() {},
      addEventListener(event, run) { events.set(event, run); },
      dispatch(event) { return events.get(event)(); },
      showModal() { this.open = true; },
      close() { this.open = false; },
    }];
  }));
  const element = (id) => elements.get(id);
  element("benchmark").value = html.match(/<select id="benchmark"[^>]*>\s*<option value="([^"]+)"/)[1];
  let clipboard;
  const context = vm.createContext({
    document: { getElementById: element, querySelectorAll: () => [], documentElement: { dataset: {} } },
    window: { addEventListener() {} },
    location: { search: "" },
    navigator: { clipboard: { writeText: async (value) => { clipboard = value; } } },
    requestAnimationFrame() {},
    URLSearchParams,
  });
  for (const [, attributes, inline] of html.matchAll(/<script([^>]*)>([\s\S]*?)<\/script>/g)) {
    const src = attributes.match(/\bsrc="([^"]+)"/)?.[1];
    if (src && path.basename(src) === omitScript) continue;
    const filename = path.join(app, src ?? "index.html");
    vm.runInContext(src ? fs.readFileSync(filename, "utf8") : inline, context, { filename });
  }
  return {
    element,
    change(id, value, event = "change") {
      element(id).value = String(value);
      element(id).dispatch(event);
    },
    async exportSelection() {
      if (element("copySelection").disabled) throw new Error("The planner disabled export.");
      clipboard = undefined;
      element("copySelection").dispatch("click");
      await element("copySelectionJson").dispatch("click");
      element("doneExport").dispatch("click");
      return JSON.parse(clipboard);
    },
    snapshot: context.window.__DELTASELECT_PLANNER__?.snapshot,
    core: context.window.__DELTASELECT_PLANNER__?.core,
  };
}

module.exports = { loadPlanner };

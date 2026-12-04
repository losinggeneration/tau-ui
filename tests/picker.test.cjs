const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const { runInNewContext } = require("node:vm");

const script = readFileSync(join(__dirname, "../web/ui.js"), "utf8");

// The folder picker serves two forms: starting an instance and adding a
// project. The start panel submits itself after a pick; the project form
// leaves submitting to the person, who still owes it a name.
function harness() {
  const handlers = {};
  const pickerHandlers = {};
  const submitted = [];
  const focused = [];
  const field = name => ({ value: "", focus: () => focused.push(name) });
  const directory = field("#directory");
  const projectPath = field("#project-path");
  const worktreeName = { value: "draft", disabled: false };
  const branch = { id: "wt-branch", value: "" };
  const dirList = { replaceChildren() {} };
  const dirNotice = { textContent: "", classList: { remove() {}, add() {} } };
  const picker = {
    addEventListener(name, handler) { (pickerHandlers[name] ??= []).push(handler); },
    close() { picker.closed = true; },
    contains: () => false,
    showModal() { picker.open = true; },
    scrollTop: 0,
  };
  const instances = { addEventListener() {}, querySelectorAll: () => [], contains: () => false };
  const body = { addEventListener(name, handler) { (handlers[name] ??= []).push(handler); } };
  const stubs = {
    "#instance-list": instances,
    "#lifecycle-notice": { textContent: "", append() {} },
    "#project-picker": picker,
    "#project-dir-list": dirList,
    "#project-dir-notice": dirNotice,
    "#directory": directory,
    "#project-path": projectPath,
    "#wt-name": worktreeName,
    "#wt-branch": branch,
  };
  const document = {
    body, hidden: false, activeElement: body, addEventListener: body.addEventListener,
    createElement: () => ({ className: "", textContent: "" }),
    querySelector: selector => stubs[selector] ?? null,
    getElementById: id => stubs["#" + id] ?? null,
  };
  runInNewContext(script, {
    document,
    location: { pathname: "/" },
    htmx: { trigger() {}, process() {} },
    localStorage: { getItem: () => null, setItem() {} },
    sessionStorage: { getItem: () => null, setItem() {} },
  });
  const fire = (name, detail) => {
    const event = { detail, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; } };
    for (const handler of handlers[name] ?? []) handler(event);
    return event;
  };
  const browse = dataset => ({
    matches: selector => selector === "[data-browse]",
    dataset,
    focus: () => focused.push("browse"),
    hasAttribute: name => name === "data-browse-submit" && dataset.submit === "1",
    form: { requestSubmit: () => submitted.push(dataset.browse) },
  });
  const openPicker = button => fire("htmx:before:request", { ctx: { sourceElement: button, target: dirList } });
  const pick = path => {
    for (const handler of pickerHandlers.click ?? []) {
      handler({ target: { closest: selector => selector === "[data-project-path]" ? { dataset: { projectPath: path } } : null } });
    }
  };
  const selectBranch = value => {
    branch.value = value;
    for (const handler of handlers.change ?? []) handler({ target: branch });
  };
  return { openPicker, pick, browse, directory, projectPath, focused, submitted, picker, worktreeName, selectBranch };
}

test("the project browse button fills the path and leaves submitting to the person", () => {
  const h = harness();
  h.openPicker(h.browse({ browse: "#project-path" }));
  assert.equal(h.picker.open, true);
  h.pick("/home/you/project");
  assert.equal(h.projectPath.value, "/home/you/project");
  assert.equal(h.picker.closed, true);
  assert.deepEqual(h.submitted, []);
  assert.deepEqual(h.focused, ["browse", "#project-path"]);
});

test("the start panel still fills its directory and submits itself", () => {
  const h = harness();
  h.openPicker(h.browse({ browse: "#directory", submit: "1" }));
  h.pick("/home/you/project");
  assert.equal(h.directory.value, "/home/you/project");
  assert.deepEqual(h.submitted, ["#directory"]);
});

test("choosing a branch disables the worktree name until the branch is cleared", () => {
  const h = harness();
  h.selectBranch("feature/htmx");
  assert.equal(h.worktreeName.disabled, true);
  h.selectBranch("");
  assert.equal(h.worktreeName.disabled, false);
  assert.equal(h.worktreeName.value, "draft");
});

const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const { runInNewContext } = require("node:vm");

const script = readFileSync(join(__dirname, "../web/ui.js"), "utf8");

test("composer shortcut activates Send without changing plain Enter", () => {
  const handlers = {};
  let clicks = 0;
  const send = { disabled: false, click: () => clicks++ };
  const prompt = { addEventListener: (event, handler) => handlers[event] = handler };
  runInNewContext(script, {
    document: {
      querySelector: selector => ({ "#prompt": prompt, "#send": send })[selector] ?? null,
      body: { addEventListener() {} },
      addEventListener() {},
    },
    location: { pathname: "/worker/w" },
  });
  function press(overrides = {}) {
    let prevented = false;
    handlers.keydown({ key: "Enter", preventDefault: () => { prevented = true; }, ...overrides });
    return prevented;
  }

  assert.equal(press(), false);
  assert.equal(press({ shiftKey: true }), false);
  assert.equal(press({ ctrlKey: true, isComposing: true }), false);
  assert.equal(clicks, 0);
  assert.equal(press({ ctrlKey: true }), true);
  assert.equal(press({ metaKey: true }), true);
  assert.equal(press({ ctrlKey: true, repeat: true }), true);
  send.disabled = true;
  assert.equal(press({ ctrlKey: true }), true);
  assert.equal(clicks, 2);
});

test("Shift with the shortcut sends now while a run is going", () => {
  const handlers = {};
  const clicks = [];
  const send = { disabled: false, click: () => clicks.push("send") };
  const sendNow = { disabled: false, hidden: true, click: () => clicks.push("now") };
  const prompt = { addEventListener: (event, handler) => handlers[event] = handler };
  runInNewContext(script, {
    document: {
      querySelector: selector => ({ "#prompt": prompt, "#send": send, "#prompt-form .send-now": sendNow })[selector] ?? null,
      body: { addEventListener() {} },
      addEventListener() {},
    },
    location: { pathname: "/worker/w" },
  });
  const press = overrides => handlers.keydown({ key: "Enter", preventDefault() {}, ...overrides });
  press({ ctrlKey: true, shiftKey: true });
  sendNow.hidden = false;
  press({ ctrlKey: true, shiftKey: true });
  press({ metaKey: true });
  assert.deepEqual(clicks, ["send", "now", "send"]);
});

function composerHarness(text, store = new Map(), search = "") {
  const handlers = {};
  const posts = [];
  const element = extra => ({
    addEventListener() {}, querySelector: () => null, querySelectorAll: () => [],
    setAttribute() {}, matches: () => false, closest: () => null, dataset: {}, ...extra,
  });
  const notice = element({ textContent: "" });
  const prompt = element({ value: text, focus(...args) { (this.focuses ??= []).push(args); } });
  const composer = element({ elements: { session: { value: "session" } } });
  const controls = element({ open: false, showModal() { this.open = true; } });
  const nodes = {
    "#prompt": prompt, "#prompt-form": composer, "#notice": notice, "#controls": controls,
    "#feed": element(), "#scroll-feed": element(), "#send": element(), "#interrupt": element(),
    "#attachments": element({ files: [] }), "#controls-body": element(), "#palette": element({ hidden: true }),
  };
  runInNewContext(script, {
    document: {
      querySelector: selector => nodes[selector] ?? null, querySelectorAll: () => [],
      body: { addEventListener() {} },
      addEventListener: (name, handler) => { (handlers[name] ??= []).push(handler); },
    },
    location: { pathname: "/worker/w", search },
    sessionStorage: { getItem: key => store.get(key) ?? null, setItem: (key, value) => store.set(key, value), removeItem: key => store.delete(key) },
    localStorage: { getItem: () => null, setItem() {} },
    htmx: { process() {}, trigger() {}, ajax: (method, url, options) => { posts.push({ method, url, ...options }); return Promise.resolve(); } },
    setTimeout, clearTimeout, setInterval, clearInterval,
  });
  const send = () => {
    let prevented = false;
    for (const handler of handlers["htmx:before:request"]) {
      handler({ detail: { ctx: { sourceElement: composer, target: notice } }, preventDefault: () => { prevented = true; }, get defaultPrevented() { return prevented; } });
    }
    return prevented;
  };
  return { controls, notice, posts, prompt, send, handlers, body: nodes["#controls-body"] };
}

test("a control Tau refused goes back to what Tau has once the panel morphs", () => {
  const h = composerHarness("");
  // A morph sets attributes and leaves what the reader toggled.
  const box = { checked: true, defaultChecked: false };
  const option = { selected: true, defaultSelected: false };
  h.body.querySelectorAll = selector => selector === "option" ? [option] : selector.includes("checkbox") ? [box] : [];
  h.handlers["htmx:after:swap"].forEach(handler => handler({ detail: { ctx: { target: h.body, swap: "innerMorph" } } }));
  assert.equal(box.checked, false);
  assert.equal(option.selected, false);
});

test("Forget starts at the top without jumping back when loading older messages", () => {
  const h = composerHarness("");
  h.body.querySelector = selector => selector.includes('[data-picker="forget"]') ? {} : null;
  const swap = (target, mode) => {
    for (const handler of h.handlers["htmx:after:swap"]) handler({ detail: { ctx: { target, swap: mode } } });
  };
  h.body.scrollTop = 160;
  swap(h.body, "innerMorph");
  assert.equal(h.body.scrollTop, 0);

  h.body.scrollTop = 480;
  swap({}, "outerHTML");
  assert.equal(h.body.scrollTop, 480);
});

test("a redirected command leaves a marker, and the fresh page focuses the message box", () => {
  const store = new Map();
  // /new answers with an HX-Redirect, so the whole page is replaced and focus drops.
  const before = composerHarness("/new", store);
  before.handlers["htmx:after:request"].forEach(handler => {
    handler({ detail: { ctx: { sourceElement: null, response: { status: 200, headers: { get: name => name === "HX-Redirect" ? "/worker/next" : null } } } } });
  });
  assert.equal(store.get("tau-ui:focus-prompt"), "1");
  assert.equal(before.prompt.focuses, undefined);

  // The page after the redirect consumes the marker and refocuses the message box.
  const after = composerHarness("", store);
  assert.deepEqual(after.prompt.focuses?.map(args => args.map(option => ({ ...option }))), [[{ preventScroll: true }]]);
  assert.equal(store.has("tau-ui:focus-prompt"), false);

  // A plain load keeps focus where it was.
  const plain = composerHarness("", new Map());
  assert.equal(plain.prompt.focuses, undefined);
});

test("sending a direct command runs it without opening the controls", () => {
  for (const [text, action, value] of [["/compact", "compact", ""], ["/compact keep the API notes", "compact", "keep the API notes"], ["/retry", "retry", ""], ["/new", "new", ""], ["/reload", "reload", ""]]) {
    const h = composerHarness(text);
    assert.equal(h.send(), true, text);
    assert.equal(h.posts.length, 1, text);
    assert.equal(h.posts[0].values.action, action);
    assert.equal(h.posts[0].values.value, value);
    assert.equal(h.posts[0].values.inline, "1");
    assert.equal(h.controls.open, false, text);
    assert.equal(h.prompt.value, "");
  }
});

test("a command with choices opens the controls, and other text is still sent", () => {
  const model = composerHarness("/model");
  assert.equal(model.send(), true);
  assert.equal(model.controls.open, true);
  // The panel is the source of its own load, so a failed load is the panel's to report.
  assert.equal(model.posts[0].source, model.posts[0].target);
  assert.ok(model.posts[0].source);
  for (const text of ["/retry this differently", "/unknown", "hello"]) {
    const h = composerHarness(text);
    assert.equal(h.send(), false, text);
    assert.equal(h.posts.length, 0, text);
    assert.equal(h.prompt.value, text);
  }
});

test("a project-scoped page keeps the project in its control requests", () => {
  // /new and /resume both redirect, so the scope has to travel with them.
  const fresh = composerHarness("/new", new Map(), "?project=abc");
  assert.equal(fresh.send(), true);
  assert.equal(fresh.posts[0].url, "/worker/w/controls");
  assert.equal(fresh.posts[0].values.project, "abc");

  const plain = composerHarness("/new");
  assert.equal(plain.send(), true);
  assert.equal(plain.posts[0].values.project, "");

  const resume = composerHarness("/resume", new Map(), "?project=abc");
  resume.send();
  assert.equal(resume.controls.open, true);
  assert.deepEqual(
    resume.posts.filter(post => post.method === "GET").map(post => post.url),
    ["/worker/w/controls?tab=sessions&session=session&project=abc"],
  );
});

test("a failed compact puts its instructions back", async () => {
  const h = composerHarness("/compact keep the API notes");
  h.send();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(h.prompt.value, "/compact keep the API notes");
});

function toastHarness({ saved = null, narrow = false } = {}) {
  const timers = [];
  const handlers = {};
  const element = (tag = "div") => {
    const el = {
      tag, children: [], dataset: {}, listeners: {}, textContent: "", hidden: false, open: false,
      get lastElementChild() { return this.children.at(-1); },
      append(...items) { for (const item of items) { item.parent = this; this.children.push(item); } },
      remove() { this.parent?.children.splice(this.parent.children.indexOf(this), 1); },
      addEventListener(name, handler) { this.listeners[name] = handler; },
      querySelector: selector => selector === "button" ? el.children.flatMap(c => c.children).find(c => c.tag === "button") ?? null : null,
      querySelectorAll: () => [], setAttribute() {}, matches: () => false, closest: () => null, focus() {},
    };
    return el;
  };
  const summary = element("summary");
  const progress = element("details");
  progress.querySelector = () => summary;
  const nodes = {
    "#toast-list": element(), "#progress": progress, "#progress-list": element(), "#progress-live": element(),
    "#progress-count": element(), "#progress-label": element(), "#notice": element(), "#scroll-feed": element(),
  };
  const context = runInNewContext(`${script}; ({ toast, setProgress })`, {
    document: {
      querySelector: selector => nodes[selector] ?? null, querySelectorAll: () => [],
      createElement: element, body: { addEventListener() {} },
      addEventListener: (name, handler) => { (handlers[name] ??= []).push(handler); },
    },
    localStorage: { getItem: () => saved, setItem() {} },
    location: { pathname: "/worker/w" },
    matchMedia: () => ({ matches: narrow }),
    MutationObserver: class { observe() {} },
    setTimeout: fn => timers.push(fn),
  });
  return { ...context, handlers, timers, progress, list: nodes["#toast-list"].children, running: nodes["#progress-list"].children, label: nodes["#progress-label"] };
}

test("compacting progress ends with its request, even once the form is gone", () => {
  const h = toastHarness();
  const button = { textContent: "Compact now" };
  const form = { matches: selector => selector === ".compact-form form", querySelector: () => button, closest: () => null };
  const ctx = { sourceElement: form };
  h.handlers["htmx:before:request"].forEach(handler => handler({ detail: { ctx }, defaultPrevented: false }));
  assert.equal(button.textContent, "Compacting…");
  assert.deepEqual(h.running.map(item => item.dataset.key), ["compact"]);
  // The response replaced the form, so htmx names the swap target from here on.
  ctx.sourceElement = {};
  h.handlers["htmx:finally:request"].forEach(handler => handler({ detail: { ctx } }));
  assert.equal(h.running.length, 0);
});

test("errors stay until dismissed while other toasts expire", () => {
  const h = toastHarness();
  h.toast("Saved.");
  h.toast("It broke", true);
  assert.equal(h.timers.length, 1);
  h.timers[0]();
  assert.deepEqual(h.list.map(item => item.dataset.text), ["It broke"]);
  h.list[0].children[1].listeners.click();
  assert.equal(h.list.length, 0);
});

test("a repeated toast moves to the newest position", () => {
  const h = toastHarness();
  h.toast("one", true);
  h.toast("two", true);
  h.toast("one", true);
  assert.deepEqual(h.list.map(item => item.dataset.text), ["two", "one"]);
});

test("progress stays in start order and cannot be dismissed", () => {
  const h = toastHarness();
  assert.equal(h.progress.open, true);
  h.setProgress("compact", "Compacting…");
  h.setProgress("connection", "Reconnecting…");
  assert.deepEqual(h.running.map(item => item.dataset.key), ["compact", "connection"]);
  assert.equal(h.running.some(item => item.children.length), false);
  h.setProgress("compact");
  h.setProgress("connection");
  assert.equal(h.progress.hidden, true);
});

test("progress starts collapsed on phones and shows the newest item", () => {
  const h = toastHarness({ narrow: true });
  assert.equal(h.progress.open, false);
  h.setProgress("compact", "Compacting…");
  h.setProgress("connection", "Reconnecting…");
  assert.equal(h.label.textContent, "Reconnecting…");
  assert.equal(toastHarness({ narrow: true, saved: "true" }).progress.open, true);
});

test("typing @ offers the instance's files and applies the chosen one", async () => {
  const listeners = {};
  const requests = [];
  const element = extra => ({
    addEventListener() {}, querySelector: () => null, querySelectorAll: () => [],
    setAttribute(name, value) { this[`@${name}`] = value; }, getAttribute(name) { return this[`@${name}`] ?? null; },
    matches: () => false, closest: () => null, dataset: {}, ...extra,
  });
  const prompt = element({
    value: "see @ma", selectionStart: 7, selectionEnd: 7, focus() {},
    dataset: { complete: "/worker/w/complete" },
    addEventListener(name, handler) { (listeners[name] ??= []).push(handler); },
    dispatchEvent(event) { for (const handler of listeners[event.type] ?? []) handler(event); },
    setSelectionRange(start, end) { this.selectionStart = start; this.selectionEnd = end; },
  });
  const palette = element({ hidden: true, "@aria-label": "Commands", replaceChildren(...rows) { this.rows = rows; } });
  const nodes = {
    "#prompt": prompt, "#prompt-form": element({ elements: { session: { value: "session" } } }), "#notice": element(),
    "#controls": element(), "#feed": element(), "#scroll-feed": element(), "#send": element(), "#interrupt": element(),
    "#attachments": element({ files: [] }), "#controls-body": element(), "#palette": palette,
  };
  runInNewContext(script, {
    document: {
      querySelector: selector => nodes[selector] ?? null, querySelectorAll: () => [],
      body: { addEventListener() {} }, addEventListener() {},
      createElement: () => element({ append() {} }),
    },
    location: { pathname: "/worker/w" },
    sessionStorage: { getItem: () => null, setItem() {}, removeItem() {} },
    localStorage: { getItem: () => null, setItem() {} },
    htmx: { process() {}, trigger() {} },
    fetch: async (url, options) => {
      requests.push({ url, headers: options.headers, body: String(options.body) });
      return { ok: true, json: async () => [{ label: "main.go", text: "see @main.go ", cursor: 13 }] };
    },
    Event: class { constructor(type) { this.type = type; } },
    URLSearchParams, setTimeout, clearTimeout, setInterval, clearInterval,
  });
  const fire = (name, extra = {}) => {
    const event = { key: "", preventDefault() { this.prevented = true; }, ...extra };
    for (const handler of listeners[name] ?? []) handler(event);
    return event;
  };
  fire("input");
  await new Promise(resolve => setTimeout(resolve, 200));
  assert.equal(JSON.stringify(requests), JSON.stringify([{ url: "/worker/w/complete", headers: { "HX-Request": "true" }, body: "text=see+%40ma&cursor=7" }]));
  assert.equal(palette.hidden, false);
  assert.equal(palette.getAttribute("aria-label"), "Files");
  assert.equal(palette.rows.length, 1);
  assert.equal(fire("keydown", { key: "Enter" }).prevented, true);
  assert.equal(prompt.value, "see @main.go ");
  assert.equal(prompt.selectionStart, 13);
  assert.equal(palette.hidden, true);
  // Plain text never asks the server.
  prompt.value = "see you";
  prompt.selectionStart = prompt.selectionEnd = 7;
  fire("input");
  await new Promise(resolve => setTimeout(resolve, 200));
  assert.equal(requests.length, 1);
});

function suggestHarness({ suggest = "/worker/w/suggest", running = "false", queued = false, reply = "run the tests" } = {}) {
  const listeners = {};
  const documentListeners = {};
  const requests = [];
  const store = new Map();
  const element = extra => ({
    addEventListener(name, handler) { (this.listeners ??= {})[name] = handler; },
    querySelector: () => null, querySelectorAll: () => [],
    setAttribute(name, value) { this[`@${name}`] = value; }, getAttribute(name) { return this[`@${name}`] ?? null; },
    matches: () => false, closest: () => null, dataset: {}, ...extra,
  });
  const prompt = element({
    value: "", placeholder: "Message Tau", focus() {},
    dataset: suggest ? { suggest } : {},
    classList: { names: new Set(), toggle(name, on) { on ? this.names.add(name) : this.names.delete(name); } },
    addEventListener(name, handler) { (listeners[name] ??= []).push(handler); },
    dispatchEvent(event) { for (const handler of listeners[event.type] ?? []) handler(event); },
    setSelectionRange(start, end) { this.selectionStart = start; this.selectionEnd = end; },
  });
  const state = { session: "session", ready: "true", running };
  const entries = [{ dataset: { entry: "e1" } }];
  const feed = element({ firstElementChild: { dataset: state }, querySelectorAll: selector => selector === "[data-entry]" ? entries : [] });
  const chip = element({ hidden: true });
  const nodes = {
    "#prompt": prompt, "#prompt-form": element({ elements: { session: { value: "session" } } }), "#notice": element(),
    "#controls": element(), "#feed": feed, "#scroll-feed": element(), "#send": element(), "#interrupt": element(),
    "#attachments": element({ files: [] }), "#controls-body": element(), "#palette": element({ hidden: true }),
    "#queue-panel": element({ hidden: !queued }), "#use-suggestion": chip,
  };
  runInNewContext(script, {
    document: {
      querySelector: selector => nodes[selector] ?? null, querySelectorAll: () => [],
      body: { addEventListener() {} },
      addEventListener: (name, handler) => { (documentListeners[name] ??= []).push(handler); },
    },
    location: { pathname: "/worker/w" },
    sessionStorage: { getItem: key => store.get(key) ?? null, setItem: (key, value) => store.set(key, value), removeItem: key => store.delete(key) },
    localStorage: { getItem: () => null, setItem() {} },
    htmx: { process() {}, trigger() {} },
    fetch: async url => { requests.push(url); return { ok: true, text: async () => `${reply}\n` }; },
    Event: class { constructor(type) { this.type = type; } },
    URLSearchParams, setTimeout, clearTimeout, setInterval, clearInterval,
  });
  const key = (name, extra = {}) => {
    const event = { key: name, preventDefault() { this.prevented = true; }, ...extra };
    for (const handler of listeners.keydown ?? []) handler(event);
    return Boolean(event.prevented);
  };
  // A feed refresh is what moves the conversation along.
  const refresh = () => documentListeners["htmx:after:swap"].forEach(handler => handler({ detail: { ctx: { target: feed, swap: "innerMorph" } } }));
  const settle = () => new Promise(resolve => setTimeout(resolve, 400));
  return { prompt, chip, requests, store, state, entries, key, refresh, settle };
}

test("an idle instance suggests a next prompt that Tab copies into the box", async () => {
  const h = suggestHarness();
  await h.settle();
  assert.deepEqual(h.requests, ["/worker/w/suggest?session=session&entry=e1"]);
  assert.equal(h.prompt.placeholder, "run the tests");
  assert.equal(h.prompt.classList.names.has("suggested"), true);
  assert.equal(h.chip.hidden, false);
  assert.equal(h.store.size, 0, "a suggestion isn't a draft");

  assert.equal(h.key("Tab", { shiftKey: true }), false);
  assert.equal(h.key("Tab"), true);
  assert.equal(h.prompt.value, "run the tests");
  assert.equal(h.prompt.selectionStart, "run the tests".length);
  assert.equal(h.prompt.placeholder, "Message Tau");
  assert.equal(h.chip.hidden, true);
  assert.equal(h.store.get("tau-draft:session"), "run the tests", "taking it saves the draft");
  // Tab goes back to moving focus once the box has text.
  assert.equal(h.key("Tab"), false);

  // The same idle point doesn't ask again.
  h.refresh();
  await h.settle();
  assert.equal(h.requests.length, 1);
});

test("→ and the phone chip take a suggestion too", async () => {
  const arrow = suggestHarness();
  await arrow.settle();
  assert.equal(arrow.key("ArrowRight"), true);
  assert.equal(arrow.prompt.value, "run the tests");

  const chip = suggestHarness();
  await chip.settle();
  chip.chip.listeners.click();
  assert.equal(chip.prompt.value, "run the tests");
  assert.equal(chip.chip.hidden, true);

  // Typing hides the chip, and clearing the box brings it back.
  const typed = suggestHarness();
  await typed.settle();
  typed.prompt.value = "no";
  typed.prompt.dispatchEvent({ type: "input" });
  assert.equal(typed.chip.hidden, true);
  typed.prompt.value = "";
  typed.prompt.dispatchEvent({ type: "input" });
  assert.equal(typed.chip.hidden, false);
});

test("suggestions wait for an idle instance with nothing queued", async () => {
  for (const options of [{ running: "true" }, { queued: true }, { suggest: "" }]) {
    const h = suggestHarness(options);
    await h.settle();
    assert.deepEqual(h.requests, [], JSON.stringify(options));
    assert.equal(h.key("Tab"), false);
  }

  // A run that starts takes the suggestion away; the next idle point asks again.
  const h = suggestHarness();
  await h.settle();
  h.state.running = "true";
  h.refresh();
  assert.equal(h.prompt.placeholder, "Message Tau");
  assert.equal(h.chip.hidden, true);
  h.state.running = "false";
  h.entries.push({ dataset: { entry: "e2" } });
  h.refresh();
  await h.settle();
  assert.deepEqual(h.requests, ["/worker/w/suggest?session=session&entry=e1", "/worker/w/suggest?session=session&entry=e2"]);
});

test("a draft in the box keeps its place over a suggestion", async () => {
  const h = suggestHarness();
  h.prompt.value = "my own words";
  await h.settle();
  assert.deepEqual(h.requests, []);
  assert.equal(h.prompt.placeholder, "Message Tau");
});

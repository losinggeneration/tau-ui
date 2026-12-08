const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const { runInNewContext } = require("node:vm");

const script = readFileSync(join(__dirname, "../web/ui.js"), "utf8");

// A page of transcript rows: the archive, the feed's saved rows and live tail,
// and a snapshot on its way in.
function transcript({ archive = [], shown = [], live = [], incoming = [] }) {
  const lists = { archive, shown, live, incoming };
  const listOf = node => Object.values(lists).find(list => list.includes(node));
  function row(id, { live = false, resultOnly = false, command, status, output, failure, open = false } = {}) {
    const attributes = new Set();
    if (live) attributes.add("data-live");
    if (resultOnly) attributes.add("data-result-only");
    const parts = {
      ".execution-status": { dataset: { status }, text: status },
      ".execution-output": { text: output },
      ".execution-failure": { text: failure },
    };
    const details = { open, setAttribute: name => details[name] = true };
    const node = {
      id, command,
      hasAttribute: name => attributes.has(name),
      removeAttribute: name => attributes.delete(name),
      querySelector: selector => selector === "details" ? details :
        ({ ...parts[selector], replaceWith: next => parts[selector] = next }),
      cloneNode: () => row(id, {
        live: attributes.has("data-live"), resultOnly: attributes.has("data-result-only"), command,
        status: parts[".execution-status"].text, output: parts[".execution-output"].text, failure: parts[".execution-failure"].text,
      }),
      replaceWith: next => listOf(node).splice(listOf(node).indexOf(node), 1, next),
      remove: () => listOf(node).splice(listOf(node).indexOf(node), 1),
    };
    return node;
  }
  for (const list of Object.values(lists)) list.splice(0, list.length, ...list.map(([id, options]) => row(id, options)));
  const handlers = {};
  const processed = [];
  const feed = {
    querySelectorAll: selector => selector.startsWith("[data-entry]") ? shown.filter(node => !node.hasAttribute("data-live")) : [],
  };
  const context = {
    document: {
      activeElement: {},
      getElementById: id => [...archive, ...shown, ...live].find(node => node.id === id) ?? null,
      querySelector: selector => ({
        "#feed": feed,
        "#scroll-feed": { addEventListener() {}, querySelectorAll: () => [], getBoundingClientRect: () => ({ top: 0 }) },
        "#archive": { contains: node => archive.includes(node) },
        "#live": { contains: node => live.includes(node) },
        "#recent": {
          contains: () => false,
          append: (...rows) => { for (const node of rows) node.remove(); archive.push(...rows); },
        },
      })[selector] ?? null,
      body: { addEventListener() {} },
      addEventListener: (event, handler) => handlers[event] = handler,
    },
    location: { pathname: "/worker/w" },
    htmx: { process: node => processed.push(node) },
  };
  runInNewContext(script, context);
  // htmx hands the parsed snapshot to this event before it morphs the feed.
  const fragment = {
    getElementById: id => incoming.find(node => node.id === id) ?? null,
    querySelectorAll: () => incoming.slice(),
    querySelector: () => null,
  };
  let polls = 0;
  const swap = () => handlers["htmx:before:swap"]({
    detail: { ctx: { target: feed, text: `window ${++polls}` }, tasks: [{ type: "main", fragment }] }, preventDefault() {},
  });
  // A poll from a cursor the server still has: only new rows, appended to #latest.
  const append = () => handlers["htmx:before:swap"]({
    detail: { ctx: { target: feed, text: `window ${++polls}` }, tasks: [{ type: "partial", target: { id: "latest" }, fragment }] },
    preventDefault() {},
  });
  return { archive, shown, live, incoming, processed, row, swap, append };
}

test("a result that arrives alone joins the live call, which keeps its header and place", () => {
  const page = transcript({
    shown: [["entry:intro"], ["tool:1", { live: true, command: "printf hello", status: "Running" }]],
    incoming: [["entry:intro"], ["tool:1", { resultOnly: true, status: "Done", output: "hello" }], ["entry:after"]],
  });
  const [intro, , after] = page.incoming;
  page.swap();
  // The snapshot now carries the whole call, so the morph leaves its row whole.
  const call = page.incoming[1];
  assert.deepEqual(page.incoming, [intro, call, after]);
  assert.equal(call.command, "printf hello");
  assert.equal(call.hasAttribute("data-live"), false);
  assert.equal(call.hasAttribute("data-result-only"), false);
  assert.equal(call.querySelector(".execution-status").text, "Done");
  assert.equal(call.querySelector(".execution-output").text, "hello");
  assert.equal(page.archive.length, 0);
});

test("a result that arrives alone joins a call already in the archive", () => {
  const page = transcript({
    archive: [["tool:1", { command: "printf hello", status: "Running" }]],
    shown: [["entry:next"]],
    incoming: [["tool:1", { resultOnly: true, status: "Done", output: "hello" }], ["entry:next"], ["entry:after"]],
  });
  const [call] = page.archive;
  const [, next, after] = page.incoming;
  page.swap();
  assert.deepEqual(page.archive, [call]);
  assert.deepEqual(page.incoming, [next, after]);
  assert.equal(call.command, "printf hello");
  assert.equal(call.querySelector(".execution-status").text, "Done");
  assert.equal(call.querySelector(".execution-output").text, "hello");
  assert.deepEqual(page.processed, [call]);
  // The same lone result on the next poll changes nothing.
  page.incoming.unshift(page.row("tool:1", { resultOnly: true, status: "Done", output: "hello" }));
  page.swap();
  assert.deepEqual(page.archive, [call]);
  assert.deepEqual(page.incoming, [next, after]);
  assert.deepEqual(page.processed, [call]);
});

test("rows that roll out of the feed move to the archive as the rows they are", () => {
  const page = transcript({
    shown: [["entry:1"], ["entry:2"]],
    incoming: [["entry:2"], ["entry:3"]],
  });
  const [first, second] = page.shown;
  const next = page.incoming.slice();
  page.swap();
  // The same nodes, so htmx never unwired them and nothing needs wiring again.
  assert.deepEqual(page.archive, [first]);
  assert.deepEqual(page.shown, [second]);
  assert.deepEqual(page.incoming, next);
  assert.deepEqual(page.processed, []);
});

test("a poll appends rows after its cursor and leaves the rows already shown alone", () => {
  const page = transcript({
    shown: [["entry:1"], ["tool:1", { command: "make", status: "Done", output: "built" }]],
    incoming: [["entry:2"]],
  });
  const shown = page.shown.slice();
  const incoming = page.incoming.slice();
  page.append();
  assert.deepEqual(page.shown, shown);
  assert.deepEqual(page.incoming, incoming);
  assert.deepEqual(page.archive, []);
  assert.deepEqual(page.processed, []);
});

test("a late tool failure puts its reason on the existing call", () => {
  const page = transcript({
    shown: [["tool:1", { command: "make", status: "Running" }]],
    incoming: [["tool:1", { resultOnly: true, status: "Failed", output: "build failed\nexit 2", failure: "build failed" }], ["entry:2"]],
  });
  const [call] = page.shown;
  const [, next] = page.incoming;
  page.append();
  assert.deepEqual(page.shown, [call]);
  assert.deepEqual(page.incoming, [next]);
  assert.equal(call.querySelector(".execution-status").text, "Failed");
  assert.equal(call.querySelector(".execution-failure").text, "build failed");
  assert.equal(call.querySelector(".execution-output").text, "build failed\nexit 2");
  assert.deepEqual(page.processed, [call]);
});

test("a call Tau has just saved leaves the live tail and stays open", () => {
  const page = transcript({
    live: [["tool:2", { live: true, command: "make test", status: "Running", open: true }]],
    incoming: [["tool:2", { command: "make test", status: "Running" }]],
  });
  const [saved] = page.incoming;
  page.append();
  // The live tail's own morph drops the old row.
  assert.deepEqual(page.incoming, [saved]);
  assert.equal(saved.querySelector("details").open, true);
});

test("the transcript follows from the bottom until scrolled up past 5% of its height", () => {
  const listeners = {};
  const handlers = {};
  let top = 0;
  const viewport = {
    clientHeight: 1000, scrollHeight: 3000,
    get scrollTop() { return top; },
    set scrollTop(value) { top = Math.max(0, Math.min(value, this.scrollHeight - this.clientHeight)); },
    addEventListener: (name, handler) => listeners[name] = handler,
    querySelectorAll: () => [], getBoundingClientRect: () => ({ top: 0 }),
  };
  const feed = { querySelectorAll: () => [] };
  const active = { matches: () => false, closest: () => null };
  const context = {
    document: {
      activeElement: active,
      querySelector: selector => ({ "#feed": feed, "#scroll-feed": viewport })[selector] ?? null,
      querySelectorAll: () => [],
      body: { addEventListener() {} },
      addEventListener: (name, handler) => (handlers[name] ??= []).push(handler),
    },
    location: { pathname: "/worker/w" },
    setTimeout: () => 0, clearTimeout() {},
    setInterval: () => 0, clearInterval() {},
  };
  runInNewContext(script, context);
  let response = 0;
  const poll = (growth = 200) => {
    const detail = { ctx: { target: feed, text: `update ${++response}` }, tasks: [] };
    handlers["htmx:before:swap"].forEach(handler => handler({ detail, preventDefault() {} }));
    viewport.scrollHeight += growth;
    handlers["htmx:after:swap"].forEach(handler => handler({ detail }));
    listeners.scroll();
  };
  const scrollTo = distance => {
    viewport.scrollTop = viewport.scrollHeight - viewport.clientHeight - distance;
    listeners.scroll();
  };
  const distance = () => viewport.scrollHeight - viewport.clientHeight - viewport.scrollTop;

  assert.equal(distance(), 0, "a new page opens at the latest message");
  poll(400);
  assert.equal(distance(), 0, "a tall message stays followed");
  active.closest = () => ({});
  poll();
  assert.equal(distance(), 0, "focus inside a row does not stop following");
  active.closest = () => null;
  viewport.scrollHeight += 300;
  listeners.load();
  assert.equal(distance(), 0, "a late-loading image stays followed");

  scrollTo(40);
  poll();
  assert.equal(distance(), 0, "a nudge within 5% keeps following");

  scrollTo(60);
  poll();
  assert.equal(distance(), 260, "scrolling up past 5% stops following");
  scrollTo(10);
  poll();
  assert.equal(distance(), 210, "near the bottom is not back at the bottom");

  scrollTo(0);
  poll();
  assert.equal(distance(), 0, "reaching the bottom resumes following");
});

test("a usage-limit wait counts down, then holds at retrying now", () => {
  const span = { textContent: "waiting to retry" };
  const wait = { dataset: { resetsAt: new Date(Date.now() + 3661000).toISOString() }, querySelector: () => span };
  const context = {
    setInterval: () => 1,
    clearInterval() {},
    document: {
      activeElement: { matches: () => false, closest: () => null },
      querySelector: selector => ({
        "#feed": { querySelectorAll: () => [] },
        "#scroll-feed": { addEventListener() {}, querySelectorAll: () => [], getBoundingClientRect: () => ({ top: 0 }) },
        "[data-resets-at]": wait,
      })[selector] ?? null,
      body: { addEventListener() {} },
      addEventListener() {},
    },
    location: { pathname: "/worker/w" },
  };
  runInNewContext(script, context);
  assert.equal(span.textContent, "retrying in 1h 1m 1s");
  wait.dataset.resetsAt = new Date(Date.now() - 1000).toISOString();
  runInNewContext("showUsageWait()", context);
  assert.equal(span.textContent, "retrying now");
});

test("the image viewer opens, zooms only oversized images, and closes on the background", () => {
  const listeners = {};
  const element = extra => ({
    addEventListener() {}, querySelector: () => null, querySelectorAll: () => [],
    setAttribute() {}, matches: () => false, closest: () => null, dataset: {}, ...extra,
  });
  const classes = new Set();
  const image = element({
    tagName: "IMG", naturalWidth: 3000, naturalHeight: 500,
    classList: {
      remove: (...names) => names.forEach(name => classes.delete(name)),
      toggle(name, on = !classes.has(name)) { on ? classes.add(name) : classes.delete(name); },
    },
    removeAttribute() {},
    getBoundingClientRect: () => ({ left: 0, top: 0, width: 100, height: 100 }),
    matches: selector => selector === ".zoomed, .can-zoom" && (classes.has("zoomed") || classes.has("can-zoom")),
  });
  const viewer = element({
    open: false, clientWidth: 1000, clientHeight: 800, scrollLeft: 0, scrollTop: 0,
    querySelector: () => image, scrollTo() {},
    showModal() { this.open = true; }, close() { this.open = false; },
  });
  image.closest = selector => selector === "#image-viewer" ? viewer : null;
  viewer.closest = image.closest;
  const nodes = { "#image-viewer": viewer, "#feed": element(), "#scroll-feed": element() };
  runInNewContext(script, {
    document: {
      querySelector: selector => nodes[selector] ?? null, querySelectorAll: () => [],
      body: { addEventListener() {} },
      addEventListener: (name, handler) => { (listeners[name] ??= []).push(handler); },
    },
    window: { addEventListener() {} }, localStorage: { getItem: () => null, setItem() {} },
    location: { pathname: "/", search: "" }, requestAnimationFrame() {}, setTimeout() {}, setInterval() {},
    addEventListener() {}, CSS: { escape: value => value },
  });
  const click = (target, clientX = 10, clientY = 10) => listeners.click.forEach(handler => handler({ target, clientX, clientY }));
  const source = element({ alt: "shot", src: "/image", closest: selector => selector === ".message-image" ? source : null });

  click(source);
  assert.equal(viewer.open, true);
  assert.equal(image.src, "/image");
  image.onload();
  click(image);
  assert.equal(classes.has("zoomed"), true);
  click(image);
  assert.equal(classes.has("zoomed"), false);
  click(viewer, 1005, 10);
  assert.equal(viewer.open, true, "a scrollbar press keeps the viewer open");
  click(viewer);
  assert.equal(viewer.open, false);

  image.naturalWidth = 200;
  click(source);
  image.onload();
  click(image);
  assert.equal(classes.has("zoomed"), false, "an image that fits has nothing to zoom");
});

test("a message's copy button copies its Markdown, fetching the full text only for a preview", async () => {
  const clicks = [];
  const writes = [];
  const requests = [];
  let available = true;
  const context = {
    document: {
      querySelector: () => null,
      body: { addEventListener() {} },
      addEventListener: (name, handler) => { if (name === "click") clicks.push(handler); },
    },
    location: { pathname: "/worker/w", href: "https://tau.example/worker/w" },
    URL, Blob,
    ClipboardItem: class { constructor(parts) { this.parts = parts; } },
    navigator: { clipboard: {
      writeText: async text => writes.push(text),
      write: async ([item]) => writes.push(await (await item.parts["text/plain"]).text()),
    } },
    fetch: async url => {
      requests.push(url.pathname + url.search);
      return { ok: available, text: async () => "# Full reply\n\nIncludes the start." };
    },
  };
  runInNewContext(script, context);
  const notices = [];
  context.toast = (...notice) => notices.push(notice);
  const clickCopy = (text, full) => {
    const button = {
      dataset: { copyMessage: text },
      closest: () => ({ querySelector: () => ({ dataset: { full } }) }),
    };
    return Promise.all(clicks.map(handler => handler({
      target: { closest: selector => selector === "[data-copy-message]" ? button : null },
    })));
  };

  const markdown = '**Older reply**\n\n<example> & "quotes"';
  await clickCopy(markdown);
  assert.deepEqual(writes, [markdown]);
  assert.deepEqual(requests, []);

  const full = "/worker/w/content?session=s&entry=old&part=text&index=1";
  await clickCopy("preview", full);
  assert.deepEqual(writes, [markdown, "# Full reply\n\nIncludes the start."]);
  assert.deepEqual(requests, [`${full}&format=text`]);

  available = false;
  await clickCopy("preview", full);
  assert.equal(writes.length, 2, "don't silently copy a partial message");
  assert.deepEqual(notices, [["Message copied."], ["Message copied."], ["Couldn't copy the message.", true]]);
});

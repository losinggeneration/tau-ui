const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const { runInNewContext } = require("node:vm");

const script = readFileSync(join(__dirname, "../web/ui.js"), "utf8");

// A clock the test drives, so the countdown and the backoff are exact.
function clock() {
  let now = 0;
  let id = 0;
  const timers = new Map();
  return {
    now: () => now,
    setTimeout(fn, ms) { const t = {id: ++id, fn, at: now + ms}; timers.set(t.id, t); return t; },
    clearTimeout(t) { timers.delete(t.id); },
    setInterval(fn, ms) { const t = {id: ++id, fn, at: now + ms, every: ms}; timers.set(t.id, t); return t; },
    clearInterval(t) { timers.delete(t.id); },
    advance(ms) {
      const end = now + ms;
      for (;;) {
        const due = [...timers.values()].filter(t => t.at <= end).sort((a, b) => a.at - b.at)[0];
        if (!due) break;
        now = due.at;
        if (due.every) due.at = now + due.every;
        else timers.delete(due.id);
        due.fn();
      }
      now = end;
    },
  };
}

function harness() {
  const handlers = {};
  const calls = [];
  const rows = [];
  const time = clock();
  const makeRow = () => ({
    className: "", dataset: {}, textContent: "",
    remove() { const index = rows.indexOf(this); if (index >= 0) rows.splice(index, 1); },
  });
  const progressList = {
    children: rows,
    get lastElementChild() { return rows[rows.length - 1]; },
    append(row) { rows.push(row); },
  };
  const progress = {
    open: true, hidden: false,
    querySelector: () => ({addEventListener() {}}),
    addEventListener() {},
  };
  const live = { textContent: "" };
  const feed = {
    firstElementChild: {
      dataset: {queueCount: "0", queuePaused: "false", ready: "true", session: "s", running: "false"},
      querySelector: () => ({innerHTML: ""}),
    },
    lastResponse: "old",
    querySelectorAll: () => [],
  };
  const viewport = {
    scrollTop: 0, scrollHeight: 0, clientHeight: 0,
    addEventListener() {}, querySelectorAll: () => [],
    getBoundingClientRect: () => ({top: 0}), contains: () => false,
  };
  const nodes = {
    "#feed": feed,
    "#scroll-feed": viewport,
    "#progress": progress,
    "#progress-list": progressList,
    "#progress-live": live,
    "#progress-count": {textContent: ""},
    "#progress-label": {textContent: ""},
    "#queue-panel": {hidden: false, querySelector: () => null},
    "#queue-items": {innerHTML: "", addEventListener() {}},
    "#queue-paused": {hidden: false},
    "#queue-count": {textContent: ""},
  };
  const body = {addEventListener(name, handler) { (handlers[name] ??= []).push(handler); }};
  const document = {
    body, hidden: false, activeElement: body, addEventListener: body.addEventListener,
    createElement: () => makeRow(),
    querySelector: selector => nodes[selector] ?? null,
    querySelectorAll: () => [],
  };
  const RealDate = Date;
  runInNewContext(script, {
    document,
    location: {pathname: "/worker/w", search: ""},
    Date: class extends RealDate { static now() { return time.now(); } },
    setTimeout: time.setTimeout, clearTimeout: time.clearTimeout,
    setInterval: time.setInterval, clearInterval: time.clearInterval,
    matchMedia: () => ({matches: false}),
    EventSource: class { addEventListener() {} close() {} },
    htmx: {trigger: (_, name) => calls.push(name), process() {}},
    localStorage: {getItem: () => null, setItem() {}},
    sessionStorage: {getItem: () => null, setItem() {}},
  });
  const fail = headers => {
    const detail = {ctx: {sourceElement: feed, response: {headers: {get: name => headers[name] ?? null}}}};
    for (const handler of handlers["htmx:response:error"]) handler({detail});
  };
  const swap = how => {
    const detail = {ctx: {target: feed, swap: how}};
    for (const handler of handlers["htmx:after:swap"]) handler({detail});
  };
  const text = () => rows.map(row => row.textContent).join(" | ");
  return {calls, fail, swap, text, time, live, rows};
}

test("a dropped connection counts down to the next attempt", () => {
  const {calls, fail, text, time} = harness();
  fail({});
  assert.match(text(), /^Connection lost\. Reconnecting… Next attempt in 1s\.$/);
  time.advance(1000);
  assert.deepEqual(calls, []);
  time.advance(1000);
  assert.deepEqual(calls, ["conversationRefresh"]);
});

test("the countdown ticks down while the page waits", () => {
  const {fail, text, time} = harness();
  fail({});
  time.advance(500);
  assert.match(text(), /Next attempt in 1s\.$/);
  time.advance(500);
  assert.match(text(), /Next attempt in 0s\.$/);
});

test("the banner pauses on zero before it tries again", () => {
  const {calls, fail, text, time} = harness();
  fail({});
  time.advance(1000);
  assert.match(text(), /Next attempt in 0s\.$/);
  time.advance(500);
  assert.equal(text(), "Reconnecting…");
  assert.deepEqual(calls, []);
  time.advance(500);
  assert.deepEqual(calls, ["conversationRefresh"]);
});

test("a failed attempt backs off before trying again", () => {
  const {calls, fail, text, time} = harness();
  fail({});
  time.advance(2000);
  assert.deepEqual(calls, ["conversationRefresh"]);
  fail({});
  assert.match(text(), /Next attempt in 2s\.$/);
  time.advance(2000);
  assert.deepEqual(calls, ["conversationRefresh"]);
  time.advance(1000);
  assert.deepEqual(calls, ["conversationRefresh", "conversationRefresh"]);
});

test("a worker that exited waits for a replacement instead of retrying", () => {
  const {calls, fail, text, time} = harness();
  fail({"X-Tau-Instance-State": "exited"});
  assert.match(text(), /Worker exited\.$/);
  time.advance(30000);
  assert.deepEqual(calls, []);
});

test("a restarting instance counts down and keeps trying", () => {
  const {calls, fail, text, time} = harness();
  fail({"X-Tau-Instance-State": "restarting"});
  assert.match(text(), /^Instance restarting… Next attempt in 1s\.$/);
  time.advance(2000);
  assert.deepEqual(calls, ["conversationRefresh"]);
});

test("the banner announces the problem once, without the countdown", () => {
  const {fail, live} = harness();
  fail({});
  assert.equal(live.textContent, "Connection lost. Reconnecting…");
});

test("the swap events htmx runs for a failed response leave the banner up", () => {
  const {calls, fail, swap, text, time} = harness();
  fail({});
  swap("none");
  assert.match(text(), /^Connection lost\. Reconnecting… Next attempt in 1s\.$/);
  time.advance(2000);
  assert.deepEqual(calls, ["conversationRefresh"]);
});

test("a recovered feed clears the banner and stops the retries", () => {
  const {calls, fail, swap, text, time} = harness();
  fail({});
  swap();
  assert.equal(text(), "");
  time.advance(30000);
  assert.deepEqual(calls, []);
});

const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const { runInNewContext } = require("node:vm");

const script = readFileSync(join(__dirname, "../web/ui.js"), "utf8");
const settle = () => new Promise(resolve => setImmediate(resolve));

function harness({ permission, answer, secure = true }) {
  const streams = [], shown = [], timers = [];
  let click;
  const button = { hidden: true, addEventListener: (_, handler) => { click = handler; } };
  const Notification = {
    permission,
    requestPermission: async () => Notification.permission = answer,
  };
  class EventSource {
    static CLOSED = 2;
    readyState = 1;
    handlers = {};
    constructor(url) { this.url = url; streams.push(this); }
    addEventListener(name, handler) { this.handlers[name] = handler; }
  }
  const worker = { showNotification: (title, options) => shown.push({ title, ...options }) };
  runInNewContext(script, {
    document: {
      querySelector: selector => selector === "#notify" ? button : null, querySelectorAll: () => [],
      body: { addEventListener() {} }, addEventListener() {},
    },
    location: { pathname: "/" },
    setTimeout: (fn, ms, ...args) => timers.push(() => fn(...args)),
    isSecureContext: secure, Notification, EventSource,
    navigator: {
      serviceWorker: { register: async () => {}, ready: Promise.resolve(worker) },
      locks: { request: async (_, hold) => hold() },
    },
  });
  return { button, streams, shown, timers, click: () => click() };
}

test("the button asks for permission, then an instance that stops notifies", async () => {
  const { button, streams, shown, click } = harness({ permission: "default", answer: "granted" });
  assert.equal(button.hidden, false);
  assert.equal(streams.length, 0);
  await click();
  await settle();
  assert.equal(button.hidden, true);
  assert.deepEqual(streams.map(stream => stream.url), ["/events"]);
  streams[0].handlers.instanceStopped({ data: '{"id":"a/b","name":"Build","status":"awaiting user"}' });
  assert.equal(shown.length, 1);
  const { title, body, tag, data } = shown[0];
  assert.deepEqual({ title, body, tag, data }, { title: "Build", body: "awaiting user", tag: "a/b", data: "/worker/a%2Fb" });
});

test("a refused or insecure page offers nothing and opens no stream", async () => {
  for (const options of [{ permission: "denied" }, { permission: "default", secure: false }]) {
    const { button, streams } = harness(options);
    await settle();
    assert.equal(button.hidden, true);
    assert.equal(streams.length, 0);
  }
});

test("a granted page listens on load and reopens only a stream the browser gave up on", async () => {
  const { streams, timers } = harness({ permission: "granted" });
  await settle();
  assert.equal(streams.length, 1);
  streams[0].readyState = 0;
  streams[0].handlers.error();
  assert.equal(timers.length, 0);
  streams[0].readyState = 2;
  streams[0].handlers.error();
  timers[0]();
  assert.equal(streams.length, 2);
});

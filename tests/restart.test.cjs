const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const { runInNewContext } = require("node:vm");

const script = readFileSync(join(__dirname, "../web/ui.js"), "utf8");

function element(attributes) {
  return {
    getAttribute: name => attributes[name] ?? null,
    setAttribute(name, value) { attributes[name] = value; },
    attributes,
  };
}

function harness(pathname = "/worker/old", search = "", listAttrs = { "hx-get": "/instances?active=old" }) {
  const handlers = {};
  const calls = [];
  const feed = { ...element({ "hx-get": "/worker/old/feed?session=s" }), firstElementChild: null };
  const list = element(listAttrs);
  const other = element({ "hx-post": "/worker/older/lifecycle" });
  const prompt = element({ "data-commands": "/worker/old/commands", "data-complete": "/worker/old/complete" });
  const view = element({ "hx-get": "/sidebar?active=old" });
  const swaps = [];
  // The element htmx's SSE extension streams changes through.
  const changes = {
    id: "changes", matches: () => false, closest: () => null,
    cloneNode: () => ({
      url: "/worker/old/events",
      setAttribute(name, value) { if (name === "hx-sse:connect") this.url = value; },
      get outerHTML() { return `<div id="changes" hx-sse:connect="${this.url}" hidden></div>`; },
    }),
  };
  const body = { addEventListener(name, handler) { (handlers[name] ??= []).push(handler); } };
  const location = { pathname, search };
  const document = {
    body, hidden: false, activeElement: body, addEventListener: body.addEventListener,
    createElement: () => ({ className: "", textContent: "" }),
    querySelector: selector => ({ "#feed": feed, "#changes": changes })[selector] ?? null,
    querySelectorAll: selector => selector === "[data-used]" ? [] : [feed, list, other, prompt, view],
  };
  runInNewContext(script, {
    document, location,
    setTimeout: () => 0, clearTimeout() {},
    setInterval: () => 0, clearInterval() {},
    history: { replaceState(_, __, url) { location.pathname = url; } },
    htmx: { trigger: (_, name) => calls.push(name), swap: ctx => swaps.push(ctx) },
    localStorage: { getItem: () => null, setItem() {} },
    sessionStorage: { getItem: () => null, setItem() {} },
  });
  const failFeed = headers => {
    const detail = { ctx: { sourceElement: feed, response: { headers: { get: name => headers[name] ?? null } } } };
    for (const handler of handlers["htmx:response:error"]) handler({ detail });
  };
  const fire = (name, detail) => {
    const event = { detail, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; } };
    for (const handler of handlers[name] ?? []) handler(event);
    return event;
  };
  return { calls, failFeed, feed, fire, list, other, prompt, swaps, view, location };
}

test("a replacement moves the page in place", () => {
  const { calls, failFeed, feed, list, other, prompt, swaps, view, location } = harness();
  failFeed({ "X-Tau-Replacement": "new" });
  assert.equal(location.pathname, "/worker/new");
  assert.equal(feed.attributes["hx-get"], "/worker/new/feed?session=s");
  assert.equal(list.attributes["hx-get"], "/instances?active=new");
  assert.deepEqual({ ...prompt.attributes }, { "data-commands": "/worker/new/commands", "data-complete": "/worker/new/complete" });
  assert.equal(view.attributes["hx-get"], "/sidebar?active=new");
  assert.equal(other.attributes["hx-post"], "/worker/older/lifecycle");
  assert.deepEqual(calls, ["instanceListRefresh", "conversationRefresh"]);
  // The change stream moves too: its element is swapped for one at the new address.
  assert.deepEqual(swaps.map(swap => swap.text), ['<div id="changes" hx-sse:connect="/worker/new/events" hidden></div>']);
});

test("a restarting instance stays on the page until it's replaced", () => {
  const { calls, failFeed, location } = harness();
  failFeed({ "X-Tau-Instance-State": "restarting" });
  assert.equal(location.pathname, "/worker/old");
  assert.deepEqual(calls, []);
});

test("a replacement keeps the conversation inside its project", () => {
  const { failFeed, feed, list, location } = harness("/worker/old", "?project=p1", { "hx-get": "/projects/p1/list?active=old" });
  failFeed({ "X-Tau-Replacement": "new" });
  assert.equal(location.pathname, "/worker/new?project=p1");
  assert.equal(feed.attributes["hx-get"], "/worker/new/feed?session=s");
  assert.equal(list.attributes["hx-get"], "/projects/p1/list?active=new");
});

test("htmx pushes a sidebar view's address on a list page", () => {
  const { fire } = harness("/");
  assert.equal(fire("htmx:before:history:update", {}).defaultPrevented, false);
});

test("a conversation keeps its URL when only its sidebar swaps", () => {
  const { fire } = harness();
  assert.equal(fire("htmx:before:history:update", {}).defaultPrevented, true);
});

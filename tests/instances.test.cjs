const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const { runInNewContext } = require("node:vm");

const script = readFileSync(join(__dirname, "../web/ui.js"), "utf8");

function harness(promptReply) {
  const handlers = {};
  const refreshes = [];
  const notice = {
    textContent: "",
    append(child) { this.textContent += child.textContent; },
  };
  const instances = {
    addEventListener() {}, querySelectorAll: () => [], contains: () => false,
    matches: () => false, closest: () => null,
  };
  const body = {
    addEventListener(name, handler) { (handlers[name] ??= []).push(handler); },
  };
  const document = {
    body, hidden: false, activeElement: body, addEventListener: body.addEventListener,
    createElement: () => ({ className: "", textContent: "" }),
    querySelector: selector => ({ "#instance-list": instances, "#lifecycle-notice": notice })[selector] ?? null,
  };
  runInNewContext(script, {
    document,
    location: { pathname: "/worker/w" },
    EventSource: class { addEventListener() {} close() {} },
    htmx: { trigger: (_, name) => refreshes.push(name) },
    prompt: () => promptReply,
    localStorage: { getItem: () => null, setItem() {} },
    sessionStorage: { getItem: () => null, setItem() {} },
  });
  const fire = (name, detail) => {
    const event = { detail, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; } };
    for (const handler of handlers[name] ?? []) handler(event);
    return event;
  };
  const card = () => {
    const button = { textContent: "Restart", dataset: { busyLabel: "Restarting…" } };
    const form = { querySelector: () => button };
    const elt = { closest: selector => selector === ".instance-card form" ? form : selector === ".instance-card" ? form : null, matches: () => false };
    return { button, detail: { ctx: { sourceElement: elt } } };
  };
  const list = () => ({ ctx: { sourceElement: instances, target: instances } });
  return { document, fire, card, list, notice, refreshes };
}

test("each card shows its own progress and refreshes the list when it finishes", () => {
  const { fire, card, refreshes } = harness();
  const first = card();
  const second = card();
  fire("htmx:before:request", first.detail);
  fire("htmx:before:request", second.detail);
  assert.equal(first.button.textContent, "Restarting…");
  assert.equal(second.button.textContent, "Restarting…");

  fire("htmx:finally:request", first.detail);
  assert.equal(first.button.textContent, "Restart");
  assert.equal(second.button.textContent, "Restarting…");
  assert.deepEqual(refreshes, ["instanceListRefresh"]);

  fire("htmx:finally:request", second.detail);
  assert.equal(second.button.textContent, "Restart");
  assert.deepEqual(refreshes, ["instanceListRefresh", "instanceListRefresh"]);
});

test("a card whose reply already refreshed the list doesn't ask again", () => {
  const { fire, card, refreshes } = harness();
  const restart = card();
  restart.detail.ctx.response = { headers: { get: name => name === "HX-Trigger" ? "conversationRefresh, instanceListRefresh" : null } };
  fire("htmx:before:request", restart.detail);
  fire("htmx:finally:request", restart.detail);
  assert.equal(restart.button.textContent, "Restart");
  assert.deepEqual(refreshes, []);
});

test("a request reported finished twice doesn't end another card's request", () => {
  const { fire, card, refreshes } = harness();
  const first = card();
  const second = card();
  fire("htmx:before:request", first.detail);
  fire("htmx:before:request", second.detail);
  fire("htmx:finally:request", first.detail);
  fire("htmx:finally:request", first.detail);
  assert.equal(second.button.textContent, "Restarting…");
  assert.deepEqual(refreshes, ["instanceListRefresh"]);
});

test("a hidden page doesn't fetch the list, and catches up when it's shown", () => {
  const { document, fire, list, refreshes } = harness();
  document.hidden = true;
  assert.equal(fire("htmx:before:request", list()).defaultPrevented, true);
  document.hidden = false;
  assert.equal(fire("htmx:before:request", list()).defaultPrevented, false);
  fire("visibilitychange");
  assert.deepEqual(refreshes, ["instanceListRefresh", "conversationRefresh"]);
});

test("a new click keeps errors from restarts in the same batch", () => {
  const { fire, card, notice } = harness();
  const first = card();
  const second = card();
  fire("htmx:before:request", first.detail);
  notice.textContent = "First failed.";
  fire("htmx:before:request", second.detail);
  assert.equal(notice.textContent, "First failed.");

  fire("htmx:error", second.detail);
  assert.match(notice.textContent, /^First failed\..*No confirmation/);
  fire("htmx:finally:request", first.detail);
  fire("htmx:finally:request", second.detail);

  fire("htmx:before:request", card().detail);
  assert.equal(notice.textContent, "");
});

test("renaming from a card sends the new name and skips a cancelled or unchanged one", () => {
  const confirm = reply => {
    const { fire } = harness(reply);
    const body = new Map([["value", "Old"]]);
    const elt = { matches: selector => selector === "[data-rename]", dataset: { rename: "Old" }, elements: { value: { value: "Old" } } };
    return { blocked: fire("htmx:config:request", { ctx: { sourceElement: elt, request: { body } } }).defaultPrevented, sent: body.get("value") };
  };
  assert.deepEqual({ ...confirm("New") }, { blocked: false, sent: "New" });
  assert.deepEqual({ ...confirm("") }, { blocked: false, sent: "" });
  assert.equal(confirm(null).blocked, true);
  assert.equal(confirm(" Old ").blocked, true);
});

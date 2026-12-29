const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const { runInNewContext } = require("node:vm");

const script = readFileSync(join(__dirname, "../web/ui.js"), "utf8");

function harness(promptReply) {
  const handlers = {};
  const refreshes = [];
  const swaps = [];
  const timers = [];
  // The element htmx's SSE extension streams changes through.
  const changes = {
    id: "changes", matches: () => false, closest: () => null,
    cloneNode: () => ({
      url: "/events",
      setAttribute(name, value) { if (name === "hx-sse:connect") this.url = value; },
      get outerHTML() { return `<div id="changes" hx-sse:connect="${this.url}" hidden></div>`; },
    }),
  };
  // The sidebar's notice line, as the notes it holds.
  const notes = [];
  const notice = {
    get textContent() { return notes.map(note => note.textContent).join(""); },
    set textContent(text) { notes.length = 0; if (text) notes.push({ textContent: text }); },
    append(child) { notes.push(child); },
    prepend(child) { notes.unshift(child); },
  };
  const listProblem = () => {
    const note = notes.find(note => note.dataset && "listProblem" in note.dataset);
    return note ? { remove: () => notes.splice(notes.indexOf(note), 1) } : null;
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
    createElement: () => ({ className: "", textContent: "", dataset: {} }),
    querySelectorAll: () => [],
    querySelector: selector => selector === "#lifecycle-notice [data-list-problem]" ? listProblem() :
      ({ "#instance-list": instances, "#lifecycle-notice": notice, "#changes": changes })[selector] ?? null,
  };
  runInNewContext(script, {
    document,
    location: { pathname: "/worker/w" },
    setTimeout: (fn, ms) => timers.push({ fn, ms }), clearTimeout() {},
    htmx: { trigger: (_, name) => refreshes.push(name), swap: ctx => swaps.push(ctx) },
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
  return { changes, document, fire, card, list, notice, refreshes, swaps, timers };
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

test("a resume from the History tab says so until its reply", () => {
  const { fire } = harness();
  const button = { textContent: "Resume", dataset: { busyLabel: "Resuming…" } };
  const form = { querySelector: () => button };
  const source = { closest: selector => selector === "#controls-body form" ? form : null };
  const detail = { ctx: { sourceElement: source } };
  fire("htmx:before:request", detail);
  assert.equal(button.textContent, "Resuming…");
  fire("htmx:finally:request", detail);
  assert.equal(button.textContent, "Resume");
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

test("a list that can't be fetched says so, and the note clears when it works again", () => {
  const { fire, list, notice } = harness();
  fire("htmx:error", list());
  fire("htmx:error", list());
  assert.equal(notice.textContent, "Can't reach Tau UI. The list updates when the connection returns.");
  fire("htmx:after:swap", list());
  assert.equal(notice.textContent, "");

  // An error status carries the server's own explanation, in plain text.
  const failed = (type, text) => {
    const detail = list();
    Object.assign(detail.ctx, { text, response: { headers: { get: () => type } } });
    fire("htmx:response:error", detail);
    return notice.textContent;
  };
  assert.equal(failed("text/plain; charset=utf-8", "This project is gone. Reload the page.\n"), "This project is gone. Reload the page.");
  // A proxy's error page is markup, which says nothing useful here.
  assert.equal(failed("text/html", "<html><h1>502 Bad Gateway</h1></html>"), "Can't reach Tau UI. The list updates when the connection returns.");
});

test("a failed request nobody claims is reported on the sidebar's notice line", () => {
  const { fire, notice } = harness();
  const source = { matches: () => false, closest: () => null };
  fire("htmx:error", { ctx: { sourceElement: source, request: { method: "GET" } } });
  assert.equal(notice.textContent, "Could not load that. Try again.");
  notice.textContent = "";
  fire("htmx:error", { ctx: { sourceElement: source, request: { method: "POST" } } });
  assert.match(notice.textContent, /^No confirmation\./);
});

test("a failure Tau UI explained gets no second message from the page", () => {
  const { fire, notice } = harness();
  const source = { matches: () => false, closest: () => null };
  // htmx swaps a 422's own words into the request's target.
  fire("htmx:response:error", { ctx: { sourceElement: source, request: { method: "POST" }, response: { status: 422 } } });
  assert.equal(notice.textContent, "");
});

test("a start-panel form reports a failure in its own notice", () => {
  const { fire, notice } = harness();
  const own = { replaceChildren(note) { this.note = note; } };
  const form = { querySelector: selector => selector === ".notice" ? own : null };
  const source = { matches: () => false, closest: selector => selector === ".start-panel form, #wt-dialog form" ? form : null };
  fire("htmx:error", { ctx: { sourceElement: source, request: { method: "POST" } } });
  assert.match(own.note.textContent, /^No confirmation\./);
  assert.equal(notice.textContent, "");
});

test("a change stream that never opened is tried again, without a message", () => {
  const { changes, fire, notice, swaps, timers } = harness();
  // htmx's extension reconnects a stream that drops. One that fails to open
  // is an ordinary failed request, so the page asks again.
  fire("htmx:response:error", { ctx: { sourceElement: changes, request: { method: "GET" } } });
  assert.deepEqual(timers.map(timer => timer.ms), [5000]);
  assert.equal(notice.textContent, "");
  assert.equal(swaps.length, 0);
  timers[0].fn();
  // Swapping the element is what makes htmx open a stream for it.
  assert.equal(swaps.length, 1);
  assert.equal(swaps[0].target, changes);
  assert.equal(swaps[0].swap, "outerHTML");
  assert.equal(swaps[0].text, '<div id="changes" hx-sse:connect="/events" hidden></div>');
});

test("a start on another node says it's syncing, since that can take minutes", () => {
  const { fire } = harness();
  const start = (fields, dataset = {}) => {
    const notice = { textContent: "" };
    const kind = dataset.busy ? "form.session-copy" : ".start-panel form";
    const form = { closest: selector => selector.split(", ").includes(kind) ? form : null, querySelector: () => notice, dataset };
    fire("htmx:before:request", { ctx: { sourceElement: form, request: { body: new URLSearchParams(fields) } } });
    return notice.textContent;
  };
  assert.equal(start({ cwd: "/work/repo", node: "pi" }), "Syncing /work/repo to pi and starting an instance there…");
  assert.equal(start({ cwd: "/work/repo", node: "pi", sync: "no" }), "Starting an instance on pi…");
  assert.equal(start({ cwd: "/work/repo", node: "pi", trust: "yes" }), "Starting an instance on pi…");
  assert.equal(start({ cwd: "/work/repo", node: "pi", trust: "cancel" }), "");
  assert.equal(start({ cwd: "/work/repo", node: "" }), "");
  // A History row copies a session, to this machine too, and says so.
  const busy = "Copying the session from pi to the Tau host…";
  assert.equal(start({ cwd: "/work/repo", session_node: "pi" }, { busy }), busy);
  assert.equal(start({ cwd: "/work/repo", node: "pi", trust: "cancel" }, { busy }), "");
});

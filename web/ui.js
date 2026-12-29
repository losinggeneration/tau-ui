"use strict";

const feed = document.querySelector("#feed");
let instances = document.querySelector("#instance-list");
const viewport = document.querySelector("#scroll-feed");
const composer = document.querySelector("#prompt-form");
const promptBox = document.querySelector("#prompt");
const send = document.querySelector("#send");
const sendNow = document.querySelector("#prompt-form .send-now");
const attachments = document.querySelector("#attachments");
const attachmentList = document.querySelector("#attachment-list");
const attachmentStatus = document.querySelector("#attachment-status");
// A feed poll morphs the queue panel in place, so this stays the same element.
const queuePanel = document.querySelector("#queue-panel");
const queueEditor = document.querySelector("#queue-editor");
const projectPicker = document.querySelector("#project-picker");
const projectDirList = document.querySelector("#project-dir-list");
const projectDirNotice = document.querySelector("#project-dir-notice");
let pickerButton;
let submittedText;
let submittedFiles;
let scrollAnchor;
let reconnecting = false;
let draftKey;
let sending = false;
let following = true;
let lastScrollTop = 0;
let swappingFeed = false;
let oldHeight;
let queueSaved = false;
let usageWaitTimer;

// ---------- Toasts ----------

const toastList = document.querySelector("#toast-list");
const progress = document.querySelector("#progress");
const progressList = document.querySelector("#progress-list");
const toastLife = 6000;

// Errors stay until dismissed. Anything else clears itself unless it's in use.
function toast(text, failed = false) {
  text = text.trim();
  if (!toastList || !text) return;
  for (const old of [...toastList.children]) if (old.dataset.text === text) old.remove();
  const item = document.createElement("li");
  item.className = `notice toast${failed ? " error" : ""}`;
  item.dataset.text = text;
  const body = document.createElement("span");
  body.className = "toast-text";
  body.textContent = text;
  const close = document.createElement("button");
  close.type = "button";
  close.className = "quiet toast-close";
  close.textContent = "×";
  close.setAttribute("aria-label", `Dismiss: ${text}`);
  close.addEventListener("click", () => {
    item.remove();
    // Not the message box: focusing it would raise the keyboard on phones.
    (toastList.querySelector("button") ?? viewport).focus({preventScroll: true});
  });
  item.append(body, close);
  toastList.append(item);
  if (failed) return;
  const expire = () => {
    if (item.matches(":hover, :focus-within")) setTimeout(expire, toastLife);
    else item.remove();
  };
  setTimeout(expire, toastLife);
}

// Progress toasts can't be dismissed. They last until their work ends.
function setProgress(key, text) {
  if (!progress) return;
  const item = [...progressList.children].find(row => row.dataset.key === key);
  if (!text) item?.remove();
  else if (item) item.textContent = text;
  else {
    const row = document.createElement("li");
    row.className = "notice toast";
    row.dataset.key = key;
    row.textContent = text;
    progressList.append(row);
    // A collapsed list isn't announced, so screen readers get this instead.
    document.querySelector("#progress-live").textContent = text;
  }
  renderProgress();
}

function renderProgress() {
  const count = progressList.children.length;
  progress.hidden = !count;
  document.querySelector("#progress-count").textContent = count;
  document.querySelector("#progress-label").textContent =
    progress.open || !count ? "In progress" : progressList.lastElementChild.textContent;
}

if (progress) {
  let saved = null;
  try { saved = localStorage.getItem("tau-ui:progress-open"); }
  catch { /* The browser can disable storage. */ }
  // Phones start collapsed. This matches the single-pane breakpoint in style.css.
  progress.open = saved ? saved === "true" : !matchMedia("(max-width: 55.99rem), (max-width: 71.99rem) and (orientation: portrait)").matches;
  // Saved on click because setting .open above also fires toggle.
  progress.querySelector("summary").addEventListener("click", () => {
    try { localStorage.setItem("tau-ui:progress-open", String(!progress.open)); }
    catch { /* Keep the setting for this page. */ }
  });
  progress.addEventListener("toggle", renderProgress);
}

// ---------- Header ----------

// A phone's header shows only the conversation's name. Tapping it shows the
// whole name, the path and the plugins' status, and tapping again hides them.
const header = document.querySelector(".workspace-header");
const headerTitle = header?.querySelector(".workspace-title");
if (headerTitle) {
  const compact = matchMedia("(max-width: 55.99rem), (max-width: 71.99rem) and (orientation: portrait)");
  const expand = open => {
    header.toggleAttribute("data-expanded", open);
    if (compact.matches) headerTitle.setAttribute("aria-expanded", String(open));
  };
  // Only the compact header is a button. A wide one already shows everything.
  const fit = () => {
    if (compact.matches) {
      headerTitle.setAttribute("role", "button");
      headerTitle.tabIndex = 0;
    } else {
      for (const name of ["role", "tabindex", "aria-expanded"]) headerTitle.removeAttribute(name);
    }
    expand(false);
  };
  fit();
  compact.addEventListener("change", fit);
  headerTitle.addEventListener("click", () => {
    if (compact.matches) expand(!header.hasAttribute("data-expanded"));
  });
  headerTitle.addEventListener("keydown", event => {
    if (!compact.matches || (event.key !== "Enter" && event.key !== " ")) return;
    event.preventDefault();
    expand(!header.hasAttribute("data-expanded"));
  });
}

// Plugins' notifications arrive on the #changes stream as JSON {text, error}.
document.addEventListener("pluginNotice", event => {
  try {
    const note = JSON.parse(event.detail.data);
    toast(note.text, note.error);
  } catch { /* A malformed notice has nothing to show. */ }
});

// Server responses land in the hidden #notice, which htmx targets.
if (toastList) {
  const sink = document.querySelector("#notice");
  new MutationObserver(() => toast(sink.textContent, !!sink.querySelector(".error")))
    .observe(sink, {childList: true, subtree: true, characterData: true});
}

function syncComposer() {
  if (!composer) return;
  const state = feed.firstElementChild?.dataset;
  const session = composer.elements.session;
  if (!session.value && state?.session) session.value = state.session;
  if (!draftKey && session.value) {
    draftKey = `tau-draft:${session.value}`;
    try { if (!promptBox.value) promptBox.value = sessionStorage.getItem(draftKey) ?? ""; }
    catch { /* The browser can disable storage. */ }
  }
  const ready = !reconnecting && state?.ready === "true" && state.session === session.value;
  for (const button of composer.querySelectorAll("button[type=submit]")) {
    button.disabled = !ready || sending;
  }
  // Sending now only differs from Send while a run is going.
  if (sendNow) sendNow.hidden = state?.running !== "true" || state.sendNow !== "true";
  document.querySelector("#interrupt").disabled = !ready || state.running !== "true";
  suggestNext(state);
}

// Tick in the browser: changing the feed HTML every second would force a full swap.
function showUsageWait() {
  const wait = document.querySelector("[data-resets-at]");
  if (!wait) {
    if (usageWaitTimer) usageWaitTimer = clearInterval(usageWaitTimer);
    return;
  }
  usageWaitTimer ??= setInterval(showUsageWait, 1000);
  const left = Math.ceil((Date.parse(wait.dataset.resetsAt) - Date.now()) / 1000);
  if (Number.isNaN(left)) return;
  const hours = Math.floor(left / 3600);
  const minutes = Math.floor(left / 60) % 60;
  const time = `${hours ? `${hours}h ` : ""}${hours || minutes ? `${minutes}m ` : ""}${left % 60}s`;
  // Tau retries shortly after the reset, so hold here until the next snapshot.
  wait.querySelector("span").textContent = left > 0 ? `retrying in ${time}` : "retrying now";
}

// The queue's buttons post for themselves. Resume leaves the panel on the
// next refresh, so focus moves off it first.
queuePanel?.addEventListener("click", event => {
  if (event.target.closest("[data-queue-resume]")) queuePanel.querySelector("summary").focus({preventScroll: true});
});
document.addEventListener("queueEditOpen", () => {
  queueSaved = false;
  queueEditor.showModal();
  queueEditor.querySelector("textarea:not([readonly])")?.focus();
});
queueEditor?.addEventListener("click", event => {
  if (event.target.closest("#queue-cancel")) queueEditor.close();
});
queueEditor?.addEventListener("cancel", event => {
  if (queueEditor.querySelector("form.htmx-request")) event.preventDefault();
});
// Cancel and Escape both land here. Saving resumes on the server instead.
queueEditor?.addEventListener("close", () => {
  const form = queueEditor.querySelector("form");
  if (queueSaved || !form) return;
  const session = form.elements.session.value;
  const queue = new FormData(form).getAll("resume");
  form.remove();
  // htmx sends one value per name, so the queues travel as a list.
  // requestError reports a failure, so the promise only needs to settle.
  if (queue.length) {
    htmx.ajax("POST", `${location.pathname}/queue/resume`, {source: queuePanel, target: "#notice", values: {session, queue: queue.join(",")}})
      .catch(() => {});
  }
});
document.addEventListener("queueEditSaved", () => {
  queueSaved = true;
  queueEditor.close();
  queuePanel.querySelector("summary").focus({preventScroll: true});
});

function saveDraft() {
  if (!draftKey) return;
  try {
    if (promptBox.value) sessionStorage.setItem(draftKey, promptBox.value);
    else sessionStorage.removeItem(draftKey);
  } catch { /* The draft remains on this page. */ }
}

promptBox?.addEventListener("input", saveDraft);

// A next-prompt suggestion shows as the empty box's placeholder, so it never
// reaches the saved draft. Tab, → or the chip copies it in; it's never sent
// by itself.
const promptHint = promptBox?.placeholder;
const suggestionChip = document.querySelector("#use-suggestion");
let suggestKey = "";
let suggestion = "";
let suggestTimer = 0;

function showSuggestion(text) {
  suggestion = text;
  promptBox.placeholder = text || promptHint;
  promptBox.classList.toggle("suggested", Boolean(text));
  if (suggestionChip) suggestionChip.hidden = !text;
}

// suggestNext asks once per idle point: the last entry, no run, nothing
// queued. The short wait lets a finished turn's feed settle, so it asks once.
function suggestNext(state) {
  const url = promptBox?.dataset.suggest;
  if (!url) return;
  const entry = [...feed.querySelectorAll("[data-entry]")].at(-1)?.dataset.entry;
  const idle = !reconnecting && state?.ready === "true" && state.running !== "true" && (queuePanel?.hidden ?? true);
  const key = idle && entry ? `${state.session}\n${entry}` : "";
  if (key === suggestKey) return;
  suggestKey = key;
  clearTimeout(suggestTimer);
  if (suggestion) showSuggestion("");
  if (!key) return;
  suggestTimer = setTimeout(() => {
    if (promptBox.value) return;
    fetch(`${url}?${new URLSearchParams({session: state.session, entry})}`)
      .then(response => response.ok ? response.text() : "")
      .then(text => { if (suggestKey === key && !promptBox.value) showSuggestion(text.trim()); })
      .catch(() => { /* No suggestion this time. */ });
  }, 300);
}

function takeSuggestion() {
  if (!suggestion || promptBox.value) return false;
  promptBox.value = suggestion;
  showSuggestion("");
  promptBox.focus();
  promptBox.setSelectionRange(promptBox.value.length, promptBox.value.length);
  promptBox.dispatchEvent(new Event("input"));
  return true;
}
suggestionChip?.addEventListener("click", takeSuggestion);
promptBox?.addEventListener("input", () => {
  if (suggestionChip) suggestionChip.hidden = !suggestion || Boolean(promptBox.value);
});

promptBox?.addEventListener("keydown", event => {
  if (paletteKey(event)) return;
  const plain = !event.shiftKey && !event.ctrlKey && !event.altKey && !event.metaKey && !event.isComposing;
  if (plain && (event.key === "Tab" || event.key === "ArrowRight") && takeSuggestion()) {
    event.preventDefault();
    return;
  }
  if (event.key !== "Enter" || !(event.ctrlKey || event.metaKey) || event.altKey || event.isComposing) return;
  event.preventDefault();
  const button = event.shiftKey && sendNow && !sendNow.hidden ? sendNow : send;
  if (!event.repeat && !sending && !button.disabled) button.click();
});

function setAttachments(files) {
  const transfer = new DataTransfer();
  for (const file of files) transfer.items.add(file);
  attachments.files = transfer.files;
  renderAttachments();
}

function renderAttachments() {
  attachmentList.replaceChildren();
  const files = [...attachments.files];
  files.forEach((file, index) => {
    const row = document.createElement("li");
    const name = document.createElement("span");
    name.textContent = file.name;
    name.title = file.name;
    const remove = document.createElement("button");
    remove.type = "button";
    remove.className = "quiet";
    remove.textContent = "Remove";
    remove.setAttribute("aria-label", `Remove ${file.name}`);
    remove.addEventListener("click", () => {
      setAttachments(files.filter((_, i) => i !== index));
      const buttons = attachmentList.querySelectorAll("button");
      (buttons[Math.min(index, buttons.length - 1)] ?? attachments).focus();
    });
    row.append(name, remove);
    attachmentList.append(row);
  });
  attachmentStatus.textContent = "";
}

attachments?.addEventListener("change", renderAttachments);
promptBox?.addEventListener("paste", event => {
  const images = [...(event.clipboardData?.files ?? [])].filter(file => file.type.startsWith("image/"));
  if (!images.length || sending) return;
  setAttachments([...attachments.files, ...images]);
  if (!event.clipboardData.types.includes("text/plain")) event.preventDefault();
});

function bottom() {
  if (!viewport) return;
  viewport.scrollTop = viewport.scrollHeight;
  lastScrollTop = viewport.scrollTop;
  following = true;
}

const distanceFromBottom = () => viewport.scrollHeight - viewport.clientHeight - viewport.scrollTop;
const pastFollowLimit = () => distanceFromBottom() > viewport.clientHeight * 0.05;

// Only upward movement stops following, so content growing under a pinned view can't.
function trackScroll() {
  if (swappingFeed) return;
  const movedUp = viewport.scrollTop < lastScrollTop;
  lastScrollTop = viewport.scrollTop;
  if (distanceFromBottom() <= 2) following = true;
  else if (movedUp && pastFollowLimit()) following = false;
}

// Expanding a row pushes the bottom away; stay on what the reader just opened.
function stopFollowingIfExpanded() {
  if (!swappingFeed && pastFollowLimit()) following = false;
}

if (viewport) {
  const keepPinned = () => { if (following) bottom(); };
  viewport.addEventListener("scroll", trackScroll, {passive: true});
  viewport.addEventListener("load", keepPinned, true);
  viewport.addEventListener("toggle", stopFollowingIfExpanded, true);
  if (globalThis.ResizeObserver) new ResizeObserver(keepPinned).observe(viewport);
}

// Gives a call's row the status, reason, and output of a result that arrived alone.
function adoptResult(call, result) {
  for (const part of [".execution-status", ".execution-failure", ".execution-output"]) {
    call.querySelector(part).replaceWith(result.querySelector(part));
  }
  call.removeAttribute("data-live");
}

// Each entry shows once on the page. An incoming row replaces a copy the
// swap would leave in place, except that a result arriving alone joins the
// call it belongs to, so the call keeps its header and arguments. stays says
// which rows on the page the swap leaves where they are.
function settleRows(rows, stays) {
  const status = row => row.querySelector(".execution-status").dataset.status;
  for (const row of rows.querySelectorAll("[data-entry]")) {
    const shown = document.getElementById(row.id);
    if (!shown || shown === row) continue;
    const kept = stays(shown);
    if (!row.hasAttribute("data-result-only") || shown.hasAttribute("data-result-only")) {
      if (kept) shown.remove();
      // A call Tau has just saved leaves the live tail. It stays open if it was.
      else if (shown.querySelector("details")?.open) row.querySelector("details")?.setAttribute("open", "");
    } else if (kept) {
      // A saved result never changes, so one that's already there stays put.
      if (status(shown) !== status(row)) {
        adoptResult(shown, row);
        htmx.process(shown);
      }
      row.remove();
    } else {
      // The swap is about to rewrite or drop the call's row, so give it a copy to keep.
      const call = shown.cloneNode(true);
      adoptResult(call, row);
      row.replaceWith(call);
    }
  }
}

const archived = row => document.querySelector("#archive").contains(row);

// Readies the page for a feed response before htmx swaps it in. Most polls
// send only what changed since the page's cursor: new rows to append to
// #latest, changed rows to morph by id, and the live tail. The rest of the
// transcript isn't touched, so a row keeps its open details, expanded
// content, and scroll. A poll whose cursor Tau no longer has gets the whole
// window, and the morph keeps every row both sides have and removes the rest.
function prepareFeed(tasks) {
  const main = tasks.find(task => task.type === "main");
  if (main) {
    const incoming = main.fragment;
    const saved = [...feed.querySelectorAll("[data-entry]:not([data-live])")];
    const next = row => incoming.getElementById(row.id);
    // Tau's snapshot is a bounded window. Rows that rolled out of it move to
    // the archive first, as the nodes they are, so nothing about them is lost.
    const overlap = saved.findIndex(row => next(row) &&
      (!next(row).hasAttribute("data-result-only") || row.hasAttribute("data-result-only")));
    if (overlap > 0 || (overlap < 0 && saved.some(next))) {
      const recent = document.querySelector("#recent");
      const focused = document.activeElement;
      // A result may still be in the window after its call rolls out.
      recent.append(...saved.slice(0, overlap < 0 ? saved.length : overlap));
      // Moving a row takes focus off it.
      if (recent.contains(focused)) focused.focus({preventScroll: true});
    }
  }
  // Content the reader loaded in full stays loaded while its part is the same one.
  for (const full of feed.querySelectorAll("[data-expanded]")) {
    const part = full.parentElement;
    for (const {fragment} of tasks) {
      fragment.querySelector(`[data-full="${CSS.escape(part.dataset.full)}"]`)
        ?.replaceChildren(...part.cloneNode(true).childNodes);
    }
  }
  if (main) settleRows(main.fragment, archived);
  const appended = tasks.find(task => task.target?.id === "latest");
  const live = document.querySelector("#live");
  if (appended) settleRows(appended.fragment, row => !live.contains(row));
}

// Moves this page to a restarted instance without reloading, so the draft and
// any chosen attachments stay put. The session, and so the draft key, is unchanged.
function followInstance(id) {
  const from = location.pathname;
  const to = `/worker/${encodeURIComponent(id)}`;
  if (from === to || !from.startsWith("/worker/")) return;
  const active = `?active=${from.slice("/worker/".length)}`;
  const routes = ["hx-get", "hx-post", "src", "data-commands", "data-complete", "data-copy-reply", "data-full"];
  // The address bar keeps the project query so the sidebar stays scoped.
  history.replaceState(null, "", to + (location.search ?? ""));
  for (const element of document.querySelectorAll(routes.map(name => `[${name}]`).join())) {
    for (const name of routes) {
      const value = element.getAttribute(name);
      if (value?.startsWith(`${from}/`)) element.setAttribute(name, to + value.slice(from.length));
      // The lists and the sidebar's view links name the open conversation.
      else if (value?.endsWith(active)) {
        element.setAttribute(name, `${value.slice(0, -active.length)}?active=${encodeURIComponent(id)}`);
      }
    }
  }
  connectChanges(`${to}/events`);
  htmx.trigger(document.body, "instanceListRefresh");
  htmx.trigger(document.body, "conversationRefresh");
}

// The server says when something changed: htmx's SSE extension turns each
// event on the #changes stream into the DOM event a list refetches on. It
// reconnects a dropped stream and holds none while the page is hidden, since
// browsers allow only a few connections to a host. The slow polls in the
// page stay as a backstop.

// Opens the stream again, at a new address after a restart. htmx closes a
// stream when its element leaves the page, so the element is swapped for a
// fresh one. Processing it again in place would leave the old stream running.
function connectChanges(url) {
  const old = document.querySelector("#changes");
  const fresh = old.cloneNode();
  if (url) fresh.setAttribute("hx-sse:connect", url);
  htmx.swap({ sourceElement: old, target: old, swap: "outerHTML", text: fresh.outerHTML });
}

// ---------- Reconnect ----------

// A failed feed poll means the connection dropped. The page retries on its
// own, backing off between attempts, and counts down to the next one so a
// reader knows when to look again instead of watching a banner that never
// changes.
const retrySteps = [1, 2, 5, 10]; // seconds between attempts
const retryBeat = 500; // ms between the countdown ending and the request
let retryTimer = 0;
let retryTick = 0;
let retryStep = 0;
let retryAt = 0;
let retryReason = "";

function stopRetrying() {
  clearTimeout(retryTimer);
  clearInterval(retryTick);
  retryTimer = 0;
  retryTick = 0;
  retryStep = 0;
}

// The countdown rides along in the progress banner, so it updates the text
// already on screen instead of adding another element.
function showCountdown() {
  const left = Math.max(0, Math.ceil((retryAt - Date.now()) / 1000));
  setProgress("connection", `${retryReason} Next attempt in ${left}s.`);
}

function startRetrying(reason, wait) {
  retryReason = reason;
  const delay = wait ?? retrySteps[Math.min(retryStep, retrySteps.length - 1)] * 1000;
  retryAt = Date.now() + delay;
  clearTimeout(retryTimer);
  // The poll is the retry, so ask for the conversation again right away.
  retryTimer = setTimeout(beginAttempt, delay);
  retryTimer.unref?.();
  clearInterval(retryTick);
  retryTick = setInterval(showCountdown, 500);
  retryTick.unref?.();
  showCountdown();
}

// The countdown ends, the banner says it is reconnecting, and the request
// goes out a beat later. The pauses keep the banner from jumping straight
// from the countdown to the attempt.
function beginAttempt() {
  retryTimer = setTimeout(sendAttempt, retryBeat);
  retryTimer.unref?.();
}

function sendAttempt() {
  clearInterval(retryTick);
  retryTick = 0;
  // A hidden page doesn't poll, so wait for the tab instead of burning a try.
  if (document.hidden) return void startRetrying(retryReason, retrySteps[retryStep] * 1000);
  setProgress("connection", "Reconnecting…");
  retryTimer = setTimeout(() => {
    retryStep = Math.min(retryStep + 1, retrySteps.length - 1);
    htmx.trigger(document.body, "conversationRefresh");
  }, retryBeat);
  retryTimer.unref?.();
}

// A problem line for a notice area.
function problemNote(text) {
  const note = document.createElement("span");
  note.className = "error";
  note.textContent = text;
  return note;
}

// Reports a problem on any page: as a toast in a conversation, and on the
// sidebar's notice line on a page that has no toasts.
function report(text) {
  if (toastList) toast(text, true);
  else document.querySelector("#lifecycle-notice").append(problemNote(text));
}

// Says the list couldn't be fetched. The note goes when a fetch works again.
function listProblem(text) {
  document.querySelector("#lifecycle-notice [data-list-problem]")?.remove();
  if (!text) return;
  const note = problemNote(text);
  note.dataset.listProblem = "";
  document.querySelector("#lifecycle-notice").prepend(note);
}

function requestError(event) {
  const ctx = event.detail.ctx;
  if (!ctx) return; // htmx also reports errors that aren't requests here.
  // Tau UI explained this failure itself, and htmx put its words on the page.
  if (ctx.response?.status === 422) return;
  const source = ctx.sourceElement;
  if (source && source === feed) {
    const replacement = ctx.response?.headers.get("X-Tau-Replacement");
    const state = ctx.response?.headers.get("X-Tau-Instance-State");
    reconnecting = true;
    const reason = replacement ? "Instance restarted. Reconnecting…" :
      state === "restarting" ? "Instance restarting…" :
      state === "exited" ? "Worker exited." : "Connection lost. Reconnecting…";
    setProgress("connection", reason);
    document.querySelector(".usage-wait")?.remove();
    showUsageWait();
    syncComposer();
    if (replacement) followInstance(replacement);
    // A worker that exited stays gone. Anything else may come back, so keep
    // trying and let the countdown say when.
    if (state === "exited" && !replacement) stopRetrying();
    else startRetrying(reason);
  } else if (source?.id === "changes") {
    // The extension retries a stream that drops, but not one that never opened.
    setTimeout(connectChanges, 5000);
  } else if (source?.matches(".pick-preview")) {
    source.querySelector(".full-notice").textContent = "Could not load the full message. Close and reopen to try again.";
  } else if (source?.matches(".show-full")) {
    source.closest("[data-full]").querySelector(".full-notice").textContent = "Could not load the full content. Try again.";
  } else if (source?.id === "queue-edit-form") {
    document.querySelector("#queue-edit-notice").textContent = "Could not confirm the edit. Check the queue before trying again.";
  } else if (source?.closest(".instance-card")) {
    document.querySelector("#lifecycle-notice").append(problemNote("No confirmation. Check the instance list before trying again."));
  } else if (source?.matches?.("[data-browse]") || (projectPicker && projectPicker.contains(source))) {
    projectDirNotice.textContent = "Could not load folders. Try again or enter the path manually.";
    projectDirNotice.classList.add("error");
  } else if (source && source === instances) {
    // Tau UI explains its own errors in plain text. A proxy's error page isn't worth showing.
    const plain = ctx.response?.headers.get("Content-Type")?.startsWith("text/plain");
    listProblem((plain && ctx.text.trim()) || "Can't reach Tau UI. The list updates when the connection returns.");
  } else {
    // Nothing above claimed it, so say it somewhere the reader will see.
    const text = ctx.request?.method === "GET" ? "Could not load that. Try again." :
      "No confirmation. Check Tau before trying again; nothing was resent.";
    // Start-panel and worktree forms carry their own notice line.
    const own = source?.closest?.(".start-panel form, #wt-dialog form")?.querySelector(".notice");
    if (source && controlsBody?.contains(source)) {
      const notice = document.createElement("p");
      notice.className = "notice error";
      notice.textContent = text;
      // A panel that never loaded has nothing under the notice worth keeping.
      if (source === controlsBody) controlsBody.replaceChildren(notice);
      else controlsBody.prepend(notice);
      controlsBody.scrollTop = 0;
    } else if (own) own.replaceChildren(problemNote(text));
    else report(text);
  }
}

// htmx fires its events on the requesting element, or on the document once
// that element has left the page, so every htmx listener sits on the document.

// An error status, then a request that failed outright or timed out.
for (const name of ["htmx:response:error", "htmx:error"]) {
  document.addEventListener(name, requestError);
}

// htmx runs its swap events even for a response it won't swap, such as an
// error status. This is the target only when content really goes in.
function swapTarget(event) {
  const ctx = event.detail.ctx;
  return ctx.swap === "none" ? null : ctx.target;
}

projectPicker?.addEventListener("click", event => {
  const folder = event.target.closest("[data-project-path]");
  if (!folder) return;
  const field = document.querySelector(pickerButton?.dataset.browse ?? "#directory");
  if (!field) return;
  field.value = folder.dataset.projectPath;
  projectPicker.close();
  // The submit button is disabled during the request, so keep focus on the field.
  field.focus();
  if (pickerButton?.hasAttribute("data-browse-submit")) pickerButton.form.requestSubmit();
});

document.addEventListener("htmx:before:request", event => {
  const { sourceElement: source, target } = event.detail.ctx;
  if (!projectPicker || target !== projectDirList || event.defaultPrevented) return;
  if (source.matches("[data-browse]")) {
    pickerButton = source;
    projectDirList.replaceChildren();
    pickerButton.focus();
    projectPicker.showModal();
  }
  projectDirNotice.classList.remove("error");
  projectDirNotice.textContent = source.matches(".project-dir-search") ? "Searching folders…" :
    source.matches(".project-dir-new form") ? "Creating folder…" : "Loading folders…";
});

document.addEventListener("htmx:after:swap", event => {
  if (swapTarget(event) !== projectDirList || !projectPicker?.open) return;
  projectDirNotice.textContent = "";
  projectPicker.scrollTop = 0;
  (projectDirList.querySelector("[data-project-new-error], [data-project-search-status]") ??
    projectDirList.querySelector("[data-project-location]"))?.focus({preventScroll: true});
});

// A sidebar swap names its view's address, and htmx pushes it, so a refresh
// reopens the view and Back steps through the views. Conversations keep
// theirs: the canonical sidebar comes from the URL there.
document.addEventListener("htmx:before:history:update", event => {
  if (location.pathname.startsWith("/worker/")) event.preventDefault();
});

document.addEventListener("htmx:after:swap", event => {
  if (swapTarget(event)?.id === "sidebar-view") bindInstanceList();
});

// Working and Waiting persist across visits; Done starts closed on each page.
const instanceGroups = { working: true, waiting: true, done: false };
for (const name of ["working", "waiting"]) {
  try { instanceGroups[name] = localStorage.getItem(`tau-ui:${name}-open`) !== "false"; }
  catch { /* The browser can disable storage. */ }
}

function restoreInstanceGroups() {
  for (const group of instances?.querySelectorAll("details[data-instance-group]") ?? []) {
    group.open = instanceGroups[group.dataset.instanceGroup];
  }
}

// A sidebar view swap replaces the list node, so the toggle listener rebinds
// and the handlers below see the fresh one.
function bindInstanceList() {
  instances = document.querySelector("#instance-list");
  instances?.addEventListener("toggle", event => {
    const group = event.target;
    const name = group.dataset.instanceGroup;
    if (!Object.hasOwn(instanceGroups, name) || !instances.contains(group)) return;
    instanceGroups[name] = group.open;
    if (name !== "done") {
      try { localStorage.setItem(`tau-ui:${name}-open`, String(group.open)); }
      catch { /* Keep the setting in memory if storage isn't available. */ }
    }
  }, true);
  restoreInstanceGroups();
}
bindInstanceList();

// Show progress on the instance card itself. The list morphs into place, so
// focus and open groups survive a refresh, and the page's htmx config holds a
// card still while its own request runs (morphSkip).
// Each request maps to its card's button, because htmx also reports the end
// of a request that never started, such as a declined confirmation.
const lifecycleRequests = new Map();
// The compact form can leave the page before its response, so its request,
// not the form, says when compacting is over.
let compacting = null;

// Card rename asks with a native prompt, which needs no room in the card.
// The new name goes into the request, and the form keeps the saved one.
document.addEventListener("htmx:config:request", event => {
  const { sourceElement: form, request } = event.detail.ctx;
  if (!form.matches?.("[data-rename]")) return;
  const current = form.elements.value.value;
  const name = prompt(`Rename ${form.dataset.rename}. Leave empty to clear its name.`, current);
  if (name === null || name.trim() === current) {
    event.preventDefault();
    return;
  }
  request.body.set("value", name);
});

// The node picker is a dropdown whose menu starts with a search box. Its
// hidden input carries the choice, empty for this machine.
function nodeMatch(label, query) {
  const want = query.toLowerCase().replace(/\s+/g, "");
  let at = 0;
  for (const ch of label.toLowerCase()) if (ch === want[at]) at++;
  return at === want.length;
}
const nodeChoices = picker => [...picker.querySelectorAll('[role="option"]:not([hidden])')];
function activateNode(picker, option) {
  picker.querySelector('[role="option"].active')?.classList.remove("active");
  option?.classList.add("active");
  option?.scrollIntoView({ block: "nearest" });
  picker.querySelector(".node-picker-search").setAttribute("aria-activedescendant", option?.id ?? "");
}
function filterNodes(picker) {
  const query = picker.querySelector(".node-picker-search").value;
  let shown = 0;
  for (const option of picker.querySelectorAll('[role="option"]')) {
    option.hidden = !nodeMatch(option.textContent, query);
    if (!option.hidden) shown++;
  }
  picker.querySelector(".node-picker-empty").hidden = shown > 0;
  const selected = picker.querySelector('[role="option"][aria-selected="true"]:not([hidden])');
  activateNode(picker, query ? nodeChoices(picker)[0] : selected ?? nodeChoices(picker)[0]);
}
function openNodePicker(picker, text = "") {
  const search = picker.querySelector(".node-picker-search");
  picker.querySelector(".node-picker-menu").hidden = false;
  picker.querySelector(".node-picker-button").setAttribute("aria-expanded", "true");
  search.value = text;
  filterNodes(picker);
  search.focus();
}
function closeNodePicker(picker, refocus) {
  const button = picker.querySelector(".node-picker-button");
  picker.querySelector(".node-picker-menu").hidden = true;
  button.setAttribute("aria-expanded", "false");
  if (refocus) button.focus();
}
function chooseNode(option) {
  const picker = option.closest(".node-picker");
  picker.querySelector('[name="node"]').value = option.dataset.value;
  picker.querySelector(".node-picker-button").textContent = option.textContent;
  for (const other of picker.querySelectorAll('[role="option"]')) other.setAttribute("aria-selected", String(other === option));
  closeNodePicker(picker, true);
}
document.addEventListener("click", event => {
  const button = event.target.closest?.(".node-picker-button");
  const option = event.target.closest?.('.node-picker [role="option"]');
  if (button) {
    const picker = button.closest(".node-picker");
    if (button.getAttribute("aria-expanded") === "true") closeNodePicker(picker, true);
    else openNodePicker(picker);
  } else if (option) chooseNode(option);
});
document.addEventListener("pointerdown", event => {
  for (const menu of document.querySelectorAll(".node-picker-menu:not([hidden])")) {
    const picker = menu.closest(".node-picker");
    if (!picker.contains(event.target)) closeNodePicker(picker);
  }
});
// Tabbing out closes it. A click elsewhere is pointerdown's job, since
// Safari doesn't focus buttons on click.
document.addEventListener("focusout", event => {
  const picker = event.target.closest?.(".node-picker");
  if (picker && event.relatedTarget && !picker.contains(event.relatedTarget)) closeNodePicker(picker);
});
document.addEventListener("input", event => {
  if (event.target.matches?.(".node-picker-search")) filterNodes(event.target.closest(".node-picker"));
});
document.addEventListener("keydown", event => {
  const picker = event.target.closest?.(".node-picker");
  if (!picker) return;
  const open = !picker.querySelector(".node-picker-menu").hidden;
  if (!open) {
    // Like a select: arrows open it, and typing opens it already searching.
    const typed = event.key.length === 1 && event.key !== " " && !event.ctrlKey && !event.metaKey && !event.altKey;
    if (event.key === "ArrowDown" || event.key === "ArrowUp" || typed) {
      event.preventDefault();
      openNodePicker(picker, typed ? event.key : "");
    }
    return;
  }
  const choices = nodeChoices(picker);
  const at = choices.indexOf(picker.querySelector('[role="option"].active'));
  if (event.key === "ArrowDown" || event.key === "ArrowUp") {
    event.preventDefault();
    const step = event.key === "ArrowDown" ? 1 : -1;
    activateNode(picker, choices[at < 0 ? (step > 0 ? 0 : choices.length - 1) : (at + step + choices.length) % choices.length]);
  } else if (event.key === "Enter") {
    // Enter picks a machine; it doesn't submit the start form.
    event.preventDefault();
    if (choices[at]) chooseNode(choices[at]);
  } else if (event.key === "Escape") {
    event.preventDefault();
    closeNodePicker(picker, true);
  }
});

// A start on another node can spend minutes syncing the project or copying
// a session first.
document.addEventListener("htmx:before:request", event => {
  const { sourceElement: source, request } = event.detail.ctx;
  const form = source?.closest?.(".start-panel form, form.session-copy");
  const body = request?.body;
  const node = body?.get?.("node")?.trim();
  if (!form || !(node || form.dataset.busy) || body.get("trust") === "cancel") return;
  form.querySelector(".notice").textContent = form.dataset.busy || (body.get("sync") === "no" || body.get("trust") ?
    `Starting an instance on ${node}…` : `Syncing ${body.get("cwd")} to ${node} and starting an instance there…`);
});

document.addEventListener("htmx:before:request", event => {
  const ctx = event.detail.ctx;
  const button = ctx.sourceElement.closest?.(".instance-card form")?.querySelector("[data-busy-label]");
  if (!button || event.defaultPrevented) return;
  // Errors from a batch stay up until the next batch starts.
  if (!lifecycleRequests.size) document.querySelector("#lifecycle-notice").textContent = "";
  lifecycleRequests.set(ctx, button);
  button.dataset.label = button.textContent;
  button.textContent = button.dataset.busyLabel;
});
document.addEventListener("htmx:finally:request", event => {
  const ctx = event.detail.ctx;
  const button = lifecycleRequests.get(ctx);
  if (!lifecycleRequests.delete(ctx)) return;
  if (button.dataset.label) button.textContent = button.dataset.label;
  // The card sat out any refresh during its request, so catch it up, unless
  // the reply already asked for that.
  if (!ctx.response?.headers.get("HX-Trigger")?.includes("instanceListRefresh")) {
    htmx.trigger(document.body, "instanceListRefresh");
  }
});

// A resume from the History tab waits for the worker to load the session.
document.addEventListener("htmx:before:request", event => {
  const button = event.detail.ctx.sourceElement.closest?.("#controls-body form")?.querySelector("[data-busy-label]");
  if (!button || event.defaultPrevented) return;
  button.dataset.label = button.textContent;
  button.textContent = button.dataset.busyLabel;
});
document.addEventListener("htmx:finally:request", event => {
  const button = event.detail.ctx.sourceElement.closest?.("#controls-body form")?.querySelector("[data-busy-label]");
  if (button?.dataset.label) button.textContent = button.dataset.label;
});

document.addEventListener("htmx:before:request", event => {
  const ctx = event.detail.ctx;
  const source = ctx.sourceElement;
  // A hidden page doesn't fetch. It catches up when it's shown again.
  if (source && (source === feed || source === instances) && document.hidden) event.preventDefault();
  if (source?.matches?.(".compact-form form") && !event.defaultPrevented) {
    source.querySelector("button").textContent = "Compacting…";
    setProgress("compact", "Compacting…");
    compacting = ctx;
  }
  if (composer && source === composer) {
    if (!promptBox.value.trim() && !attachments.files.length) {
      toast("Enter a message or attach a file.");
      event.preventDefault();
      return;
    }
    if (!attachments.files.length && runTypedCommand()) {
      event.preventDefault();
      return;
    }
    submittedText = promptBox.value;
    submittedFiles = attachments.files;
    sending = true;
  }
});

document.addEventListener("promptAccepted", () => {
  if (promptBox && promptBox.value === submittedText) {
    promptBox.value = "";
    saveDraft();
    if (palette) palette.hidden = true;
    pathRequest++;
  }
  if (attachments && attachments.files === submittedFiles) {
    attachments.value = "";
    renderAttachments();
  }
  following = true;
});

// A response arrived. A request that failed outright never gets here.
document.addEventListener("htmx:after:request", event => {
  const { sourceElement: source, response } = event.detail.ctx;
  if (response.status < 400 && source?.closest?.(".mutation")) {
    htmx.trigger(document.body, "conversationRefresh");
  }
  // A redirected action (new, resume, fork) swaps the page for a fresh one,
  // which drops focus. Leave a marker so the next load puts it back.
  if (response.headers.get("HX-Redirect")) {
    try { sessionStorage.setItem("tau-ui:focus-prompt", "1"); }
    catch { /* The browser can disable storage. */ }
  }
});

// Every request ends here, whether it worked, failed, or never started.
document.addEventListener("htmx:finally:request", event => {
  const ctx = event.detail.ctx;
  if (ctx === compacting) {
    compacting = null;
    const button = document.querySelector(".compact-form form button");
    if (button) button.textContent = "Compact now";
    setProgress("compact");
  }
  if (composer && ctx.sourceElement === composer) {
    sending = false;
    syncComposer();
  }
});

document.addEventListener("htmx:before:swap", event => {
  const target = swapTarget(event);
  if (!target) return;
  if (target === feed) {
    // Every poll lands here, even one that only redraws the live tail.
    const top = viewport.getBoundingClientRect().top;
    const anchor = Array.from(viewport.querySelectorAll("[data-entry]:not([data-live])"))
      .find(row => row.getBoundingClientRect().bottom > top);
    scrollAnchor = anchor && [anchor.id, anchor.getBoundingClientRect().top - top];
    trackScroll(); // A scroll whose event hasn't fired yet still counts.
    swappingFeed = true;
    prepareFeed(event.detail.tasks);
  } else if (target.matches?.(".history-control")) {
    oldHeight = viewport.scrollHeight;
  }
});

document.addEventListener("htmx:after:swap", event => {
  const target = swapTarget(event);
  if (!target) return;
  if (target === instances) {
    restoreInstanceGroups();
    listProblem();
  } else if (target === feed) {
    reconnecting = false;
    setProgress("connection");
    stopRetrying();
    syncComposer();
    showUsageWait();
    if (following) bottom();
    else if (scrollAnchor) {
      const [key, offset] = scrollAnchor;
      const row = document.getElementById(key);
      if (row) viewport.scrollTop += row.getBoundingClientRect().top - viewport.getBoundingClientRect().top - offset;
    }
    lastScrollTop = viewport.scrollTop;
    swappingFeed = false;
  } else if (target.matches?.("[data-full]")) stopFollowingIfExpanded();
  else if (oldHeight !== undefined && target.matches?.(".history-control")) {
    // Older messages can bring the call for a result the feed shows alone.
    settleRows(feed, archived);
    viewport.scrollTop += viewport.scrollHeight - oldHeight;
    oldHeight = undefined;
  }
});

document.addEventListener("visibilitychange", () => {
  if (document.hidden) return;
  htmx.trigger(document.body, "instanceListRefresh");
  htmx.trigger(document.body, "conversationRefresh");
});

// ---------- Notifications ----------

// The #changes stream closes while the page is hidden, which is when a
// notification matters most, so this one is separate and stays open. A lock
// keeps it to one tab per browser. Another tab takes over when that one closes.
async function startNotifying() {
  await navigator.serviceWorker.register("/sw.js");
  const worker = await navigator.serviceWorker.ready;
  await navigator.locks.request("tau-ui:notify", () => {
    watchStops(worker);
    return new Promise(() => {}); // Hold the lock until the tab closes.
  });
}

function watchStops(worker) {
  const stream = new EventSource("/events");
  stream.addEventListener("instanceStopped", event => {
    const { id, name, status } = JSON.parse(event.data);
    worker.showNotification(name, {
      body: status, icon: "/icon-192.png", data: `/worker/${encodeURIComponent(id)}`,
      tag: id, renotify: true, // An instance's latest notification replaces its last one.
    });
  });
  // The browser reopens a stream that drops, but not one that got an error status.
  stream.addEventListener("error", () => {
    if (stream.readyState === EventSource.CLOSED) setTimeout(watchStops, 5000, worker);
  });
}

// The browser keeps the permission, so it's also the on and off switch. The
// button only shows until it's answered. Plain HTTP beyond loopback has none of this.
const notifyButton = document.querySelector("#notify");
if (notifyButton && globalThis.isSecureContext && globalThis.Notification && navigator.serviceWorker && navigator.locks) {
  const start = () => startNotifying().catch(() => report("Couldn't turn on notifications."));
  notifyButton.hidden = Notification.permission !== "default";
  if (Notification.permission === "granted") start();
  notifyButton.addEventListener("click", async () => {
    const permission = await Notification.requestPermission();
    notifyButton.hidden = permission !== "default";
    if (permission === "granted") start();
  });
}

// ---------- Session controls ----------

const controls = document.querySelector("#controls");
const controlsBody = document.querySelector("#controls-body");
const palette = document.querySelector("#palette");

// Meter fills are set here because the content policy blocks inline styles.
function applyMeters() {
  for (const bar of document.querySelectorAll("[data-used]")) {
    bar.style.inlineSize = `${Math.min(100, Math.max(0, Number(bar.dataset.used) || 0))}%`;
  }
}

// The project scope lives in the page's query, so panel requests keep it:
// a redirected action (new, resume, fork) lands back in the project instead
// of dropping to the full Instances view.
function projectScope() {
  const match = /[?&]project=([^&]*)/.exec(location.search ?? "");
  return match ? decodeURIComponent(match[1]) : "";
}

function projectQuery() {
  const project = projectScope();
  return project ? `&project=${encodeURIComponent(project)}` : "";
}

function controlsURL(tab) {
  const session = composer?.elements.session.value ?? "";
  return `${location.pathname}/controls?tab=${tab}&session=${encodeURIComponent(session)}${projectQuery()}`;
}

function selectTab(tab) {
  for (const t of controls.querySelectorAll("[role=tab]")) t.setAttribute("aria-selected", String(t.dataset.tab === tab));
}

function openControls(tab, request) {
  if (!controls) return;
  selectTab(tab);
  controlsBody.innerHTML = '<p class="hint">Loading…</p>';
  if (request) request();
  else htmx.ajax("GET", controlsURL(tab), { source: controlsBody, target: controlsBody });
  if (!controls.open) controls.showModal();
}

// Runs a command without opening the panel and reports in a toast.
// A failed command puts its typed arguments back in the message box.
function directAction(action, value = "", busy = "") {
  const notice = document.querySelector("#notice");
  notice.textContent = "";
  if (busy) setProgress(action, busy);
  const restore = () => {
    if (busy) setProgress(action);
    if (value && !promptBox.value && !notice.querySelector(".success")) {
      promptBox.value = `/${action.replaceAll("_", "-")} ${value}`;
      saveDraft();
    }
  };
  htmx.ajax("POST", `${location.pathname}/controls`, {
    source: "#notice", target: "#notice",
    values: { action, value, session: composer.elements.session.value, project: projectScope(), inline: "1" },
  }).then(restore, restore);
}

document.addEventListener("htmx:before:request", event => {
  const { sourceElement: source, target } = event.detail.ctx;
  if (!source?.matches?.(".pick-preview")) return;
  if (!source.open || target.querySelector("[data-expanded]")) event.preventDefault();
  else source.querySelector(".full-notice").textContent = "";
});

function applyModelFilter() {
  const list = controlsBody?.querySelector("#model-list");
  if (!list) return;
  const query = controlsBody.querySelector('[data-filter-list="#model-list"]')?.value.trim().toLowerCase() ?? "";
  const scopedOnly = !!controlsBody.querySelector('[data-scope="scoped"][aria-pressed="true"]');
  for (const option of list.querySelectorAll(".option")) {
    const inScope = !scopedOnly || option.hasAttribute("data-scoped") || option.getAttribute("aria-checked") === "true";
    option.hidden = !inScope || !option.textContent.toLowerCase().includes(query);
  }
}

document.addEventListener("click", event => {
  const open = event.target.closest?.("[data-open]");
  if (open) openControls(open.dataset.open);
  if (!controls?.contains(event.target)) return;
  if (event.target === controls || event.target.closest("[data-close]")) controls.close();
  const tab = event.target.closest("[role=tab]");
  if (tab) openControls(tab.dataset.tab);
  const scope = event.target.closest("[data-scope]");
  if (scope) {
    for (const b of controlsBody.querySelectorAll("[data-scope]")) b.setAttribute("aria-pressed", String(b === scope));
    applyModelFilter();
  }
  const copy = event.target.closest("[data-copy-reply]");
  if (copy) copyLastReply(copy);
});

// The viewer fits large images to the screen. Clicking one toggles actual size.
function openImage(source) {
  const viewer = document.querySelector("#image-viewer");
  const image = viewer.querySelector("img");
  image.classList.remove("zoomed", "can-zoom");
  image.removeAttribute("src");
  image.onload = () => image.classList.toggle("can-zoom",
    image.naturalWidth > viewer.clientWidth || image.naturalHeight > viewer.clientHeight);
  image.alt = source.alt;
  image.src = source.currentSrc || source.src;
  viewer.showModal();
}

function toggleImageZoom(event, viewer, image) {
  const before = image.getBoundingClientRect();
  const x = (event.clientX - before.left) / before.width;
  const y = (event.clientY - before.top) / before.height;
  image.classList.toggle("zoomed");
  // Keep the clicked point under the pointer.
  const after = image.getBoundingClientRect();
  viewer.scrollTo(viewer.scrollLeft + after.left + x * after.width - event.clientX,
    viewer.scrollTop + after.top + y * after.height - event.clientY);
}

document.addEventListener("click", event => {
  const copy = event.target.closest?.("[data-copy-message]");
  if (copy) return copyMessage(copy);
  const source = event.target.closest?.(".message-image");
  if (source) return openImage(source);
  const viewer = event.target.closest?.("#image-viewer");
  if (!viewer) return;
  // A press on the viewer's scrollbars isn't a press on the background.
  if (event.clientX >= viewer.clientWidth || event.clientY >= viewer.clientHeight) return;
  if (event.target.tagName !== "IMG") return viewer.close();
  if (event.target.matches(".zoomed, .can-zoom")) toggleImageZoom(event, viewer, event.target);
});

document.addEventListener("keydown", event => {
  if ((event.key !== "Enter" && event.key !== " ") || !event.target.matches?.(".message-image")) return;
  event.preventDefault();
  openImage(event.target);
});

controls?.addEventListener("input", event => {
  const selector = event.target.dataset.filterList;
  if (!selector) return;
  if (selector === "#model-list") return applyModelFilter();
  const query = event.target.value.trim().toLowerCase();
  for (const row of controlsBody.querySelectorAll(`${selector} > li`)) {
    row.hidden = !row.textContent.toLowerCase().includes(query);
  }
});

async function copyMessage(button) {
  try {
    const full = button.closest(".message").querySelector(".message-content").dataset.full;
    if (full) {
      if (!navigator.clipboard?.write || typeof ClipboardItem === "undefined") throw new Error("Clipboard unavailable");
      const url = new URL(full, location.href);
      url.searchParams.set("format", "text");
      const content = fetch(url).then(async response => {
        if (!response.ok) throw new Error("Message unavailable");
        return new Blob([await response.text()], { type: "text/plain" });
      });
      // Start the clipboard write in the click handler, before the fetch finishes.
      await Promise.all([content, navigator.clipboard.write([new ClipboardItem({ "text/plain": content })])]);
    } else {
      await navigator.clipboard.writeText(button.dataset.copyMessage);
    }
    toast("Message copied.");
  } catch {
    toast("Couldn't copy the message.", true);
  }
}

async function copyLastReply(button) {
  const label = button.textContent;
  try {
    const response = await fetch(button.dataset.copyReply);
    if (!response.ok) throw new Error(await response.text());
    const text = await response.text();
    if (!text) throw new Error("There is no reply yet.");
    await navigator.clipboard.writeText(text);
    button.textContent = "Copied";
  } catch {
    button.textContent = "Couldn't copy";
  }
  setTimeout(() => { button.textContent = label; }, 2000);
}

document.addEventListener("htmx:after:swap", event => {
  applyMeters();
  if (controlsBody && swapTarget(event) === controlsBody) {
    // A morph sets attributes, not what the reader toggled, so a switch or a
    // choice that a failed action left changed goes back to what Tau has.
    for (const box of controlsBody.querySelectorAll("input[type=checkbox]")) box.checked = box.defaultChecked;
    for (const option of controlsBody.querySelectorAll("option")) option.selected = option.defaultSelected;
    applyModelFilter();
    // Show action notices and the newest Forget entries without scrolling.
    if (controlsBody.querySelector(':scope > .notice, :scope > [data-picker="forget"]')) controlsBody.scrollTop = 0;
  }
});

// ---------- Command menu ----------

// Built-in commands either run directly or open their part of the controls
// panel. Skill, prompt, and plugin commands from Tau are typed into the
// message box so you can add arguments. `args` commands accept typed text;
// picking /compact from the menu leaves room to add instructions before Send.
const builtinCommands = [
  { name: "model", description: "Switch the active model", run: () => openControls("model") },
  { name: "thinking", description: "Set the thinking level", run: () => openControls("model") },
  { name: "compact", description: "Compact session history", args: true, pick: () => { promptBox.value = "/compact "; promptBox.focus(); saveDraft(); }, run: (text = "") => directAction("compact", text, "Compacting…") },
  { name: "retry", description: "Resume an interrupted or failed run", run: () => directAction("retry") },
  { name: "new", description: "Start a new session", run: () => directAction("new") },
  { name: "resume", description: "Resume a saved session", run: () => openControls("sessions") },
  { name: "fork", description: "Fork from a message", run: () => openControls("session", () => htmx.ajax("GET", `${location.pathname}/controls/pick?kind=fork&session=${encodeURIComponent(composer.elements.session.value)}${projectQuery()}`, { source: controlsBody, target: controlsBody })) },
  { name: "forget", description: "Drop messages from a picked point onward", run: () => openControls("session", () => htmx.ajax("GET", `${location.pathname}/controls/pick?kind=forget&session=${encodeURIComponent(composer.elements.session.value)}${projectQuery()}`, { source: controlsBody, target: controlsBody })) },
  { name: "name", description: "Name this session", args: true, run: text => text ? directAction("name", text) : openControls("session") },
  { name: "instance-name", description: "Name this instance", args: true, run: text => text ? directAction("instance_name", text) : openControls("session") },
  { name: "copy", description: "Copy the last reply", run: () => { const b = document.createElement("button"); b.dataset.copyReply = `${location.pathname}/last-reply`; copyLastReply(b).then(() => { const copied = b.textContent === "Copied"; toast(copied ? "Copied the last reply." : "Couldn't copy the last reply.", !copied); }); } },
  { name: "export", description: "Download the session as HTML", run: () => { location.href = `${location.pathname}/export`; } },
  { name: "reload", description: "Reload plugins and resources", run: () => directAction("reload") },
  { name: "mcp", description: "Manage MCP servers", run: () => openControls("tools") },
  { name: "plugins", description: "Enable or disable plugins", run: () => openControls("tools") },
  { name: "settings", description: "Open session controls", run: () => openControls("session") },
  { name: "usage", description: "Show context, cost, and provider limits", run: () => openControls("session") },
];
let extraCommands;
let paletteMatches = [];
let paletteActive = 0;

async function loadCommands() {
  if (extraCommands) return;
  extraCommands = [];
  try {
    const response = await fetch(promptBox.dataset.commands);
    if (!response.ok) return;
    const names = new Set(builtinCommands.map(c => c.name));
    extraCommands = (await response.json()).filter(c => !names.has(c.name)).map(c => ({
      name: c.name, description: c.description,
      run: () => { promptBox.value = `/${c.name} `; promptBox.focus(); saveDraft(); },
    }));
  } catch { /* The built-in commands still work. */ }
}

function updatePalette() {
  if (!palette) return;
  const match = /^\/(\S*)$/.exec(promptBox.value);
  if (!match) {
    if (palette.getAttribute("aria-label") !== "Files") palette.hidden = true;
    completePaths(true);
    return;
  }
  completePaths(false);
  loadCommands().then(() => { if (!palette.hidden || paletteMatches.length === 0) showCommands(match[1]); });
  showCommands(match[1]);
}

function showCommands(prefix) {
  const query = prefix.toLowerCase();
  showPalette("Commands", [...builtinCommands, ...(extraCommands ?? [])]
    .filter(c => c.name.toLowerCase().startsWith(query))
    .map(command => ({ label: `/${command.name}`, hint: command.description, choose: () => runCommand(command) })));
}

// showPalette lists rows of { label, hint, choose } under the message box.
function showPalette(name, rows) {
  palette.setAttribute("aria-label", name);
  paletteMatches = rows;
  paletteActive = Math.min(paletteActive, Math.max(rows.length - 1, 0));
  drawPalette();
}

function drawPalette() {
  palette.replaceChildren(...paletteMatches.map((row, i) => {
    const item = document.createElement("li");
    item.role = "option";
    item.setAttribute("aria-selected", String(i === paletteActive));
    const name = document.createElement("span");
    name.className = "cmd-name";
    name.textContent = row.label;
    const hint = document.createElement("span");
    hint.className = "row-hint";
    hint.textContent = row.hint ?? "";
    item.append(name, hint);
    // Keep focus in the message box, but run only on a tap so dragging scrolls the list.
    item.addEventListener("mousedown", event => event.preventDefault());
    item.addEventListener("click", () => row.choose());
    return item;
  }));
  palette.hidden = paletteMatches.length === 0;
  palette.children[paletteActive]?.scrollIntoView({ block: "nearest" });
}

// completePaths asks the instance for files matching the @path being typed.
// The server returns each suggestion as the finished draft and cursor.
let pathTimer;
let pathRequest = 0;
function completePaths(wanted) {
  clearTimeout(pathTimer);
  const request = ++pathRequest;
  const cursor = promptBox.selectionStart;
  const before = promptBox.value.slice(0, cursor);
  if (!wanted || cursor !== promptBox.selectionEnd || !/(?:^|\s)@(?:"[^"]*|[^\s"]*)$/.test(before)) {
    if (palette.getAttribute("aria-label") === "Files") palette.hidden = true;
    return;
  }
  pathTimer = setTimeout(async () => {
    const text = promptBox.value;
    try {
      const response = await fetch(promptBox.dataset.complete, {
        method: "POST", headers: { "HX-Request": "true" },
        body: new URLSearchParams({ text, cursor }),
      });
      const choices = response.ok ? await response.json() : [];
      if (request !== pathRequest) return;
      showPalette("Files", choices.map(choice => ({
        label: choice.label, hint: choice.description === choice.label ? "" : choice.description, choose: () => { if (promptBox.value === text) choosePath(choice); },
      })));
    } catch { /* Typing the path by hand still works. */ }
  }, 150);
}

// choosePath fires input so the draft saves and a chosen folder lists its files.
function choosePath(choice) {
  palette.hidden = true;
  promptBox.value = choice.text;
  promptBox.setSelectionRange(choice.cursor, choice.cursor);
  promptBox.dispatchEvent(new Event("input"));
}

function runCommand(command) {
  promptBox.value = "";
  saveDraft();
  palette.hidden = true;
  (command.pick ?? command.run)();
}

// Send runs a typed built-in command instead of posting it as a message.
// Text after a command that takes none is left to go to Tau as typed.
function runTypedCommand() {
  const match = /^\/(\S+)(?:\s+([\s\S]*))?$/.exec(promptBox.value.trim());
  const command = match && builtinCommands.find(c => c.name === match[1]);
  if (!command || (match[2] && !command.args)) return false;
  promptBox.value = "";
  saveDraft();
  if (palette) palette.hidden = true;
  command.run(match[2]);
  return true;
}

promptBox?.addEventListener("input", () => { paletteActive = 0; updatePalette(); });
// paletteKey handles navigation while the command menu is open.
function paletteKey(event) {
  if (!palette || palette.hidden || event.isComposing) return false;
  const count = paletteMatches.length;
  if (event.key === "ArrowDown" || event.key === "ArrowUp") {
    event.preventDefault();
    paletteActive = (paletteActive + (event.key === "ArrowDown" ? 1 : count - 1)) % count;
    drawPalette();
  } else if ((event.key === "Enter" && !event.ctrlKey && !event.metaKey) || event.key === "Tab") {
    event.preventDefault();
    paletteMatches[paletteActive].choose();
  } else if (event.key === "Escape") {
    palette.hidden = true;
    pathRequest++;
  } else {
    return false;
  }
  return true;
}
if (controls) applyMeters();
syncComposer();
showUsageWait();
bottom();
// A redirected action replaced the page and left a marker behind, so put
// focus back in the message box where it was before /new, /resume, or /fork.
if (promptBox) {
  try {
    if (sessionStorage.getItem("tau-ui:focus-prompt")) {
      sessionStorage.removeItem("tau-ui:focus-prompt");
      promptBox.focus({preventScroll: true});
    }
  } catch { /* The browser can disable storage. */ }
}

// Worktree creation. The dialog and its panel live inside the swap targets,
// so everything is delegated and elements are looked up at event time.
function syncWorktreeName() {
  const name = document.getElementById("wt-name");
  if (name) name.disabled = Boolean(document.getElementById("wt-branch")?.value);
}
function openWorktreeDialog() {
  syncWorktreeName();
  document.getElementById("wt-dialog")?.showModal();
}
document.body.addEventListener("click", event => {
  if (event.target.closest?.("[data-open-wt-dialog]")) {
    openWorktreeDialog();
    return;
  }
  if (event.target.closest?.("[data-close-wt-dialog]")) {
    document.getElementById("wt-dialog")?.close();
  }
});
document.body.addEventListener("change", event => {
  const select = event.target;
  if (select?.id === "wt-branch") {
    syncWorktreeName();
  } else if (select?.id === "wt-select" && select.value === "") {
    // "New worktree…" isn't a directory; put the starting choice back and
    // open the dialog.
    select.selectedIndex = Math.max(0, [...select.options].findIndex(o => o.defaultSelected));
    openWorktreeDialog();
  }
});

// The machine filter's menu closes on a click outside it or on Escape.
document.addEventListener("click", event => {
  const filter = document.querySelector?.("details.machine-filter[open]");
  if (filter && !filter.contains(event.target)) filter.open = false;
});
document.addEventListener("keydown", event => {
  if (event.key !== "Escape") return;
  const filter = document.querySelector?.("details.machine-filter[open]");
  if (!filter) return;
  filter.open = false;
  filter.querySelector("summary").focus();
});

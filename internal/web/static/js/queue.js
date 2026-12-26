// The queue page: the filter box, row selection and bulk actions, and the
// live updates. htmx swaps #jobs-results when the filter or the page changes,
// so everything inside it is looked up when needed and listeners are
// delegated from document.
//
// Live updates (events.js), by event:
//   progress  the bar, speed and ETA of that job's row are updated in place
//   job       the row is re-fetched (/jobs/{id}/row) and swapped, but only when
//             the sort and the filter cannot be affected (queue_live.js decides:
//             sorted by added or host, filtered by host or added only). A job
//             that is not on the page, or any change that could move a row or
//             take it out of the filter (status, size, kind, rule, words; a sort
//             by status, size, title, destination), schedules a refresh of the
//             table so the order, the filter and the paging still hold
//   removed   the row goes
//   resync    the table and the tiles reload
// The tiles refetch (debounced) on any job event.

import { pbToast } from "../vendor/patchbay/patchbay.mjs";
import { init } from "./kit.js";
import { connect, paintProgress } from "./events.js";
import { post, ask, swapRow, focusIn, refocus } from "./actions.js";
import { mustRefresh } from "./queue_live.js";

const $ = (sel, root = document) => root.querySelector(sel);
const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];
const on = (type, sel, fn) =>
  document.addEventListener(type, (e) => {
    const el = e.target instanceof Element ? e.target.closest(sel) : null;
    if (el) fn(e, el);
  });

const results = () => document.getElementById("jobs-results");
const form = () => document.getElementById("jobs-filter");
const rowFor = (id) => $$("tr[data-id]", results() ?? document).find((r) => r.dataset.id === id);
const showingHidden = () => new URLSearchParams(location.search).get("hidden") === "1";

// ---- the filter box ----

// A QueryFilter token as the text the server parses.
function tokenText(t) {
  const quote = (v) => (/\s/.test(v) ? `"${v}"` : v);
  if (t.text != null) return quote(t.text);
  return `${t.not ? "-" : ""}${t.key}${t.op}${quote(t.value)}`;
}

// The kit fires pb:change on the box and it bubbles, so listen on the document:
// that keeps working when htmx replaces the page (Back, with no history cache)
// and the kit binds a new box.
document.addEventListener("pb:change", (e) => {
  if (!(e.target instanceof Element) || !e.target.matches("[data-qf]") || !Array.isArray(e.detail)) return;
  const hidden = $("[data-qf-value]", form());
  // Tokens the box flags (a kind that is not one, say) go to the server too: it
  // applies the rest of the query and says what it could not read.
  const q = e.detail.map(tokenText).join(" ");
  if (hidden.value === q) return;
  hidden.value = q;
  form().requestSubmit();
});
on("change", "[data-hidden-toggle]", () => form().requestSubmit());

// ---- selection and bulk actions ----

const checks = () => $$("[data-check]", results() ?? document);
const picked = () => checks().filter((c) => c.checked);

function syncBulk() {
  const bar = $("[data-bulkbar]");
  if (!bar) return;
  const boxes = checks();
  const n = picked().length;
  boxes.forEach((c) => c.closest("tr")?.setAttribute("aria-selected", String(c.checked)));
  const head = $("[data-check-all]", results() ?? document);
  if (head) {
    head.checked = boxes.length > 0 && n === boxes.length;
    head.indeterminate = n > 0 && n < boxes.length;
  }
  bar.hidden = n === 0;
  $("[data-selcount]", bar).textContent = n ? `${n} selected` : "none selected";
}

on("change", "[data-check]", syncBulk);
on("change", "[data-check-all]", (_e, box) => {
  checks().forEach((c) => { c.checked = box.checked; });
  syncBulk();
});
on("click", "[data-select-none]", () => {
  checks().forEach((c) => { c.checked = false; });
  syncBulk();
});
document.addEventListener("keydown", (e) => {
  if (e.key === "Escape" && picked().length && !document.querySelector("dialog[open], :popover-open")) {
    checks().forEach((c) => { c.checked = false; });
    syncBulk();
  }
});
document.addEventListener("hydra:rowswap", syncBulk);

on("click", "[data-bulk]", async (_e, b) => {
  const ids = picked().map((c) => c.value);
  if (!ids.length) return;
  if (b.dataset.confirmTitle && !(await ask(b))) return;
  const body = new URLSearchParams();
  body.set("action", b.dataset.bulk);
  ids.forEach((id) => body.append("id", id));
  b.disabled = true;
  const res = await post("/jobs/bulk", { body });
  b.disabled = false;
  if (!res) return;
  let out = {};
  try { out = await res.json(); } catch { /* not JSON */ }
  const failed = out.failed?.length ?? 0;
  if (failed) pbToast({ status: "warn", title: `${out.done ?? 0} done, ${failed} failed`, body: out.failed[0].error });
  else pbToast({ status: "ok", title: `${out.done} ${out.done === 1 ? "download" : "downloads"} updated` });
  await refreshTable();
  refreshStats();
});

// ---- reloading ----

// An open menu lives in the table: replacing the table would close it under the
// pointer, so live updates wait until it is closed.
const menuOpen = () => !!results()?.querySelector(":popover-open");

// refreshTable re-fetches the current page of results, keeping what is checked
// and what has the focus.
let quiet = false;
async function refreshTable() {
  const target = results();
  if (!target || !window.htmx) return;
  if (menuOpen()) return scheduleTable();
  const row = document.activeElement?.closest?.("#jobs-results tr[data-id]");
  const id = row?.dataset.id, focus = focusIn(row);
  quiet = true;
  const keep = new Set(picked().map((c) => c.value));
  await window.htmx.ajax("GET", location.pathname + location.search, { target: "#jobs-results", swap: "innerHTML" });
  quiet = false;
  checks().forEach((c) => { c.checked = keep.has(c.value); });
  syncBulk();
  if (focus && document.activeElement === document.body) refocus(rowFor(id), focus);
}

async function refreshStats() {
  if (!$("#queue-stats") || !window.htmx) return;
  await window.htmx.ajax("GET", "/fragments/stats", { target: "#queue-stats", swap: "outerHTML" });
}

function debounce(fn, ms) {
  let t;
  return () => {
    clearTimeout(t);
    t = setTimeout(fn, ms);
  };
}
const scheduleTable = debounce(refreshTable, 500);
const scheduleStats = debounce(refreshStats, 1500);

// Sorting replaces the table, header buttons and all: put the focus back on the
// control that was used, so the keyboard does not start over from the top.
let sorted = null;
document.addEventListener("htmx:beforeRequest", (e) => {
  const el = e.detail?.elt;
  if (!(el instanceof Element) || !el.matches("[data-sort]")) return;
  sorted = el.classList.contains("pb-th-sort") ? `.pb-th-sort[data-sort="${el.dataset.sort}"]` : '[popovertarget="sort-menu"]';
});
document.addEventListener("htmx:afterSettle", (e) => {
  if (e.target?.id === "jobs-results" || e.detail?.target?.id === "jobs-results") {
    init(results());
    syncBulk();
    if (sorted) $(sorted, results())?.focus();
    sorted = null;
  }
});
// The form's own submit (a new filter) swaps the table; selection does not survive that.
document.addEventListener("htmx:afterSwap", (e) => {
  if (e.detail?.target?.id !== "jobs-results") return;
  syncBulk();
  // Say how many match after a filter, a sort or a page, not after a live refresh.
  const n = $("[data-results]", results())?.dataset.total;
  if (!quiet && n !== undefined) $("[data-results-status]").textContent = `${n} ${n === "1" ? "download" : "downloads"}`;
});

// ---- live ----

async function updateRow(id) {
  const row = rowFor(id);
  if (mustRefresh(location.search, !!row) || menuOpen()) return scheduleTable();
  try {
    const res = await fetch(`/jobs/${encodeURIComponent(id)}/row${showingHidden() ? "?hidden=1" : ""}`, { credentials: "same-origin", headers: { "HX-Request": "true" } });
    if (!res.ok) return scheduleTable();
    const html = await res.text();
    if (menuOpen() || !row.isConnected) return scheduleTable();
    swapRow(row, html);
  } catch {
    scheduleTable();
  }
}

if (results()) {
  connect({
    onProgress(ev) {
      const row = rowFor(ev.jobId);
      if (row && ev.progress) paintProgress(row, ev.progress);
    },
    onJob(ev) {
      updateRow(ev.jobId);
      scheduleStats();
    },
    onRemoved(ev) {
      rowFor(ev.jobId)?.remove();
      syncBulk();
      scheduleStats();
      scheduleTable();
    },
    onResync() {
      refreshTable();
      refreshStats();
    },
  });
}

syncBulk();

// Stale pages: coming back from the bfcache shows old rows.
addEventListener("pageshow", (e) => { if (e.persisted) { refreshTable(); refreshStats(); } });

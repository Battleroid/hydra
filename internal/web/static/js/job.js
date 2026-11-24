// The job detail page, live. Events for this job only (events.js):
//   progress  the header's bar and numbers update in place
//   job       the header (/jobs/{id}/parts) and the info panels (/jobs/{id}/info)
//             are re-fetched; the player is re-fetched when the job becomes done
//             or stops being done
//   log       the line is appended to the LogViewer (el.pbAppend)
//   pieces    a piece-map delta for the Pieces panel (pieces.js)
//   removed   the job is gone: back to the queue
//   resync    (after a reconnect) the panels are re-fetched and the log lines
//             that were missed are appended; the page is never reloaded, so a
//             playing video and the log filter survive

import { pbToast } from "../vendor/patchbay/patchbay.mjs";
import { init } from "./kit.js";
import { connect, paintProgress } from "./events.js";
import { mountPieces } from "./pieces.js";
import "./actions.js";

const page = document.querySelector("[data-job]");
const id = page?.dataset.id;
const parts = () => document.getElementById("job-parts");
const status = () => document.getElementById("job-head")?.dataset.status ?? "";

async function load(url, target) {
  const res = await fetch(url, { credentials: "same-origin", headers: { "HX-Request": "true" } });
  if (!res.ok) throw new Error(String(res.status));
  target.innerHTML = await res.text();
  init(target);
}

let busy = false, again = false;
async function reloadParts() {
  if (busy) { again = true; return; }
  busy = true;
  try {
    const before = status();
    await Promise.all([
      load(`/jobs/${encodeURIComponent(id)}/parts`, parts()),
      load(`/jobs/${encodeURIComponent(id)}/info`, document.getElementById("job-info")),
    ]);
    const after = status();
    if ((before === "done") !== (after === "done")) {
      await load(`/jobs/${encodeURIComponent(id)}/player`, document.getElementById("job-player"));
    }
  } catch { /* the next event retries */ }
  busy = false;
  if (again) { again = false; reloadParts(); }
}
document.addEventListener("hydra:partsswap", () => {
  // A header action replaced the header; the panels and the player follow.
  for (const [part, el] of [["info", "job-info"], ["player", "job-player"]]) {
    load(`/jobs/${encodeURIComponent(id)}/${part}`, document.getElementById(el)).catch(() => {});
  }
});

// The log: remember the newest line, so a reconnect can append only what it missed.
const viewer = () => document.querySelector("[data-log]");
const stamp = (iso) => { const t = Date.parse(iso); return Number.isNaN(t) ? 0 : t; };
let lastAt = Math.max(0, ...[...document.querySelectorAll(".pb-log__line[data-at]")].map((l) => stamp(l.dataset.at)));
const clock = (t) => new Date(t).toISOString().slice(11, 19);
function appendLog(l) {
  const t = stamp(l.at);
  if (t) lastAt = Math.max(lastAt, t);
  viewer()?.pbAppend?.({ time: t ? clock(t) : undefined, level: l.level, msg: l.msg });
}
async function refillLog() {
  try {
    const res = await fetch(`/api/v1/jobs/${encodeURIComponent(id)}/logs?limit=500`, { credentials: "same-origin", headers: { Accept: "application/json" } });
    if (!res.ok) return;
    const { logs } = await res.json();
    for (const l of logs) if (stamp(l.at) > lastAt) appendLog(l);
  } catch { /* the next reconnect retries */ }
}

const pieces = mountPieces(document.querySelector("[data-pieces]"), id);

if (id) {
  connect({
    onPieces(ev) {
      if (ev.jobId === id) pieces?.onDelta(ev.pieces);
    },
    onProgress(ev) {
      if (ev.jobId === id && ev.progress) paintProgress(parts(), ev.progress);
    },
    onJob(ev) {
      if (ev.jobId === id) reloadParts();
    },
    onLog(ev) {
      if (ev.jobId === id && ev.log) appendLog(ev.log);
    },
    onRemoved(ev) {
      if (ev.jobId !== id) return;
      pbToast({ status: "warn", title: "This download was removed" });
      setTimeout(() => location.assign("/"), 1500);
    },
    onResync() {
      reloadParts();
      refillLog();
      pieces?.refresh();
    },
  });
}

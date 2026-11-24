// The job detail page, live. Events for this job only (events.js):
//   progress  the header's bar and numbers update in place
//   job       the header (/jobs/{id}/parts) and the info panels (/jobs/{id}/info)
//             are re-fetched; the player is re-fetched when the job becomes done
//             or stops being done
//   log       the line is appended to the LogViewer (el.pbAppend)
//   removed   the job is gone: back to the queue
//   resync    reload the page, so no log line is missed

import { pbToast } from "../vendor/patchbay/patchbay.mjs";
import { init } from "./kit.js";
import { connect, paintProgress } from "./events.js";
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

if (id) {
  connect({
    onProgress(ev) {
      if (ev.jobId === id && ev.progress) paintProgress(parts(), ev.progress);
    },
    onJob(ev) {
      if (ev.jobId === id) reloadParts();
    },
    onLog(ev) {
      if (ev.jobId !== id || !ev.log) return;
      const viewer = document.querySelector("[data-log]");
      const at = new Date(ev.log.at);
      const time = Number.isNaN(at.getTime()) ? undefined : at.toISOString().slice(11, 19);
      viewer?.pbAppend?.({ time, level: ev.log.level, msg: ev.log.msg });
    },
    onRemoved(ev) {
      if (ev.jobId !== id) return;
      pbToast({ status: "warn", title: "This download was removed" });
      setTimeout(() => location.assign("/"), 1500);
    },
    onResync() {
      location.reload();
    },
  });
}

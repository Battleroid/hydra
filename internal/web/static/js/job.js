// The job detail page, live. Events for this job only (events.js):
//   progress  the header's bar and numbers update in place
//   job       the header and info panels are re-fetched (/jobs/{id}/parts); the
//             player is re-fetched when the job becomes done or stops being done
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
    await load(`/jobs/${encodeURIComponent(id)}/parts`, parts());
    const after = status();
    if ((before === "done") !== (after === "done")) {
      await load(`/jobs/${encodeURIComponent(id)}/player`, document.getElementById("job-player"));
    }
  } catch { /* the next event retries */ }
  busy = false;
  if (again) { again = false; reloadParts(); }
}
document.addEventListener("hydra:partsswap", () => {
  // A header action replaced the parts; the player may need to follow.
  load(`/jobs/${encodeURIComponent(id)}/player`, document.getElementById("job-player")).catch(() => {});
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

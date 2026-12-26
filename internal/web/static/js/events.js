// The live connection: one EventSource on /events, shared by the pages that
// want it. The server sends core.Event JSON under the event names job,
// progress, log and removed, plus resync ("you missed events, reload what you
// show") and hello (sent on every connect). EventSource reconnects by itself;
// the server asks it to wait 5 s. Events that happened while it was away are
// lost, so every reconnect ends in onResync.

function setLive(state, label) {
  const el = document.querySelector("[data-live]");
  if (!el) return;
  el.hidden = false;
  el.dataset.status = state;
  const text = el.querySelector("[data-live-label]");
  if (text) text.textContent = label;
}

// signedOut asks the server, cheaply, whether the session has ended. A refused
// stream does not say why (a 401, a 429 for too many tabs, a 503 while the
// server restarts all look the same to EventSource), so only a 401 here sends
// the page to the login.
async function signedOut() {
  try {
    const res = await fetch("/api/v1/jobs?limit=1", { credentials: "same-origin", headers: { Accept: "application/json" } });
    return res.status === 401;
  } catch {
    return false;
  }
}

// connect opens the stream. handlers: { onJob, onProgress, onLog, onPieces, onRemoved, onResync }.
// When the browser gives up on the stream (a refusal rather than a dropped
// connection) it is opened again with a growing delay. Either way, a
// reconnect ends in onResync.
export function connect(handlers, url = "/events") {
  let es;
  let opened = false;
  let delay = 2000;
  const parse = (ev) => {
    try { return JSON.parse(ev.data); } catch { return null; }
  };
  const open = () => {
    es = new EventSource(url);
    es.addEventListener("hello", () => {
      setLive("ok", "live");
      delay = 2000;
      if (opened) handlers.onResync?.();
      opened = true;
    });
    es.addEventListener("resync", () => handlers.onResync?.());
    const map = { job: "onJob", progress: "onProgress", log: "onLog", removed: "onRemoved", pieces: "onPieces" };
    for (const [name, fn] of Object.entries(map)) {
      es.addEventListener(name, (ev) => {
        const data = parse(ev);
        if (data) handlers[fn]?.(data);
      });
    }
    es.onerror = async () => {
      setLive("warn", "reconnecting");
      if (es.readyState !== EventSource.CLOSED) return; // the browser retries by itself
      es.close();
      if (await signedOut()) {
        setLive("down", "signed out");
        location.assign("/login?next=" + encodeURIComponent(location.pathname + location.search));
        return;
      }
      setTimeout(open, delay);
      delay = Math.min(delay * 2, 30000);
    };
  };
  open();
  addEventListener("pagehide", () => es.close());
  return { close: () => es.close() };
}

// ---- number formats for in-place progress updates ----

export function fmtBytes(n) {
  if (!(n >= 0)) return "0 B";
  if (n < 1000) return `${Math.round(n)} B`;
  const units = ["KB", "MB", "GB", "TB", "PB"];
  let v = n / 1000, i = 0;
  while (v >= 1000 && i < units.length - 1) { v /= 1000; i++; }
  return `${v >= 100 ? v.toFixed(0) : String(Math.round(v * 10) / 10)} ${units[i]}`;
}

export function fmtRate(bps) {
  return bps >= 1 ? `${fmtBytes(bps)}/s` : "—";
}

export function fmtDuration(sec) {
  if (!(sec > 0)) return "—";
  const s = Math.round(sec);
  const h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60), ss = s % 60;
  const pad = (x) => String(x).padStart(2, "0");
  return h > 0 ? `${h}:${pad(m)}:${pad(ss)}` : `${m}:${pad(ss)}`;
}

// progressMeta is the line under a running job's bar: only the parts that are
// known. full adds the bytes and the segments. The server renders the same
// line first (ProgressMeta in pages_queue.go).
export function progressMeta(p, full = false) {
  const pct = percent(p);
  const parts = [];
  if (pct > 0 || p.bytesTotal > 0) parts.push(`${Math.round(pct)}%`);
  if (full) {
    if (p.bytesTotal > 0) parts.push(`${fmtBytes(p.bytesDone)} of ${fmtBytes(p.bytesTotal)}`);
    else if (p.bytesDone > 0) parts.push(fmtBytes(p.bytesDone));
    if (p.segsTotal > 0) parts.push(`${p.segsDone ?? 0}/${p.segsTotal} segments`);
  }
  if (p.speedBps >= 1) parts.push(fmtRate(p.speedBps));
  if (p.etaSeconds > 0) parts.push(`${fmtDuration(p.etaSeconds)} left`);
  else if (p.stage) parts.push(p.stage);
  return parts.join(" · ") || "starting";
}

const percent = (p) => Math.max(0, Math.min(100, Number(p.percent) || 0));

// paintProgress updates the [data-prog] blocks under root from a core.Progress.
export function paintProgress(root, p) {
  const pct = Math.round(percent(p));
  root.querySelectorAll("[data-prog]").forEach((box) => {
    const bar = box.querySelector("[data-prog-bar]");
    // A bar with no value yet is indeterminate; it stays so until there is something to show.
    if (bar && (pct > 0 || bar.hasAttribute("value"))) {
      bar.max = 100;
      bar.value = pct;
      bar.textContent = `${pct}%`;
    }
    const meta = box.querySelector("[data-prog-meta]");
    if (meta) meta.textContent = progressMeta(p, meta.dataset.progMeta === "full");
  });
}

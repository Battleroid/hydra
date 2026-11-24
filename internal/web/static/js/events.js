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

// connect opens the stream. handlers: { onJob, onProgress, onLog, onRemoved, onResync }.
// It returns the EventSource.
export function connect(handlers, url = "/events") {
  const es = new EventSource(url);
  let opened = false;
  const parse = (e) => {
    try { return JSON.parse(e.data); } catch { return null; }
  };
  es.addEventListener("hello", () => {
    setLive("ok", "live");
    if (opened) handlers.onResync?.();
    opened = true;
  });
  es.addEventListener("resync", () => handlers.onResync?.());
  const map = { job: "onJob", progress: "onProgress", log: "onLog", removed: "onRemoved" };
  for (const [name, fn] of Object.entries(map)) {
    es.addEventListener(name, (e) => {
      const ev = parse(e);
      if (ev) handlers[fn]?.(ev);
    });
  }
  es.onerror = () => {
    if (es.readyState === EventSource.CLOSED) {
      // The server refused the stream (the session ended): go and sign in.
      setLive("down", "offline");
      setTimeout(() => location.reload(), 3000);
    } else {
      setLive("warn", "reconnecting");
    }
  };
  addEventListener("pagehide", () => es.close());
  return es;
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

// paintProgress updates the [data-prog] blocks under root from a core.Progress.
export function paintProgress(root, p) {
  const pct = Math.max(0, Math.min(100, Number(p.percent) || 0));
  root.querySelectorAll("[data-prog]").forEach((box) => {
    const bar = box.querySelector("[data-prog-bar]");
    if (bar) {
      bar.max = 100;
      bar.value = Math.round(pct);
      bar.textContent = `${Math.round(pct)}%`;
    }
    const set = (sel, text) => {
      const el = box.querySelector(sel);
      if (el) el.textContent = text;
    };
    set("[data-prog-pct]", `${Math.round(pct)}%`);
    set("[data-prog-speed]", fmtRate(p.speedBps));
    set("[data-prog-eta]", p.etaSeconds > 0 ? `${fmtDuration(p.etaSeconds)} left` : (p.stage ?? ""));
    set("[data-prog-bytes]", p.bytesTotal > 0 ? `${fmtBytes(p.bytesDone)} of ${fmtBytes(p.bytesTotal)}` : fmtBytes(p.bytesDone));
    set("[data-prog-segs]", p.segsTotal > 0 ? `${p.segsDone}/${p.segsTotal} segments` : "");
  });
}

// The job page's Pieces panel: a torrent-style grid per track, drawn on a
// canvas (HLS can have thousands of segments), with a legend, the share each
// carrier took, a tooltip per cell (pointer or arrow keys) and a text summary
// for screen readers. The map is fetched once (GET /jobs/{id}/pieces) and
// kept current from "pieces" events; a delta that does not fit, or a resync,
// fetches it again. Nothing animates: cells are redrawn when the map changes,
// so prefers-reduced-motion has nothing to stop, and a finished map is still.

import { applyDelta, describe, fillOf, fmtBytes, grid, stateOf, summary, STATES } from "./piecemap.js";

const CELL = 10, GAP = 2, STEP = CELL + GAP;

// Colours come from the kit's tokens, read again when the theme changes.
const TOKENS = { d: "--ok", r: "--ok-tint", a: "--accent", ".": "--surface-sunk", f: "--down", s: "--warn-tint", line: "--line", tint: "--accent-tint", focus: "--ink", resumedEdge: "--ok", skippedEdge: "--warn" };

export function mountPieces(root, id) {
  if (!root || !id) return null;
  const tracksEl = root.querySelector("[data-pieces-tracks]");
  const summaryEl = root.querySelector("[data-pieces-summary]");
  const carriersEl = root.querySelector("[data-pieces-carriers]");
  const tip = root.querySelector("[data-pieces-tip]");
  const url = `/jobs/${encodeURIComponent(id)}/pieces`;
  let map = null, views = [], colors = {}, frame = 0, fetching = null, lastSummary = 0;

  const readColors = () => {
    const cs = getComputedStyle(root);
    colors = Object.fromEntries(Object.entries(TOKENS).map(([k, v]) => [k, cs.getPropertyValue(v).trim() || "#888"]));
  };
  readColors();
  matchMedia("(prefers-color-scheme: dark)").addEventListener("change", () => { readColors(); schedule(); });
  new MutationObserver(() => { readColors(); schedule(); }).observe(document.documentElement, { attributes: true, attributeFilter: ["data-theme", "class"] });

  async function refetch() {
    if (fetching) return fetching;
    fetching = (async () => {
      try {
        const res = await fetch(url, { credentials: "same-origin", headers: { Accept: "application/json" } });
        if (res.status === 404) return;
        if (!res.ok) return;
        set(await res.json());
      } catch { /* the next event or resync retries */ } finally { fetching = null; }
    })();
    return fetching;
  }

  function set(m) {
    const shape = (x) => (x?.tracks ?? []).map((t) => `${t.name}:${t.count}:${t.bucket}`).join("|");
    const rebuild = shape(m) !== shape(map);
    map = m;
    root.hidden = !map.tracks?.length;
    if (rebuild) build();
    schedule();
  }

  function build() {
    tracksEl.replaceChildren();
    views = map.tracks.map((t, ti) => {
      const wrap = document.createElement("div");
      wrap.className = "app-pieces__track";
      const name = document.createElement("p");
      name.className = "app-pieces__name pb-mono";
      const unit = t.unit === "seconds" ? "segments" : "parts";
      name.textContent = `${t.name} · ${t.count} ${unit}${t.bucket > 1 ? ` · ${t.bucket} per cell` : ""}`;
      const canvas = document.createElement("canvas");
      canvas.className = "app-pieces__grid";
      canvas.tabIndex = 0;
      canvas.setAttribute("role", "img");
      canvas.setAttribute("aria-describedby", "pieces-summary");
      canvas.setAttribute("aria-label", `${t.name} pieces; arrow keys move between them`);
      wrap.append(name, canvas);
      tracksEl.append(wrap);
      const v = { ti, canvas, focus: -1, cols: 1 };
      bindPointer(v);
      return v;
    });
  }

  function schedule() {
    if (frame) return;
    frame = requestAnimationFrame(() => { frame = 0; draw(); });
  }

  function draw() {
    if (!map) return;
    const dpr = window.devicePixelRatio || 1;
    for (const v of views) {
      const t = map.tracks[v.ti];
      if (!t) continue;
      const width = Math.max(tracksEl.clientWidth, STEP);
      const { cols, rows } = grid(t.cells.length, width + GAP, STEP);
      v.cols = cols;
      const w = cols * STEP - GAP, h = rows * STEP - GAP;
      if (v.canvas.width !== Math.round(w * dpr) || v.canvas.height !== Math.round(h * dpr)) {
        v.canvas.width = Math.round(w * dpr);
        v.canvas.height = Math.round(h * dpr);
        v.canvas.style.width = `${w}px`;
        v.canvas.style.height = `${h}px`;
      }
      const g = v.canvas.getContext("2d");
      g.setTransform(dpr, 0, 0, dpr, 0, 0);
      g.clearRect(0, 0, w, h);
      for (let i = 0; i < t.cells.length; i++) {
        const x = (i % cols) * STEP, y = Math.floor(i / cols) * STEP;
        const ch = t.cells[i];
        if (ch === "a") {
          g.fillStyle = colors.tint;
          g.fillRect(x, y, CELL, CELL);
          const f = fillOf(t, i);
          g.fillStyle = colors.a;
          if (f === null) g.fillRect(x, y + CELL - 3, CELL, 3); // size not known yet: a bar along the bottom
          else g.fillRect(x, y + CELL * (1 - f), CELL, CELL * f); // fills from the bottom
          g.strokeStyle = colors.a; // the outline keeps a cell that has barely started visible
          g.lineWidth = 1;
          g.strokeRect(x + 0.5, y + 0.5, CELL - 1, CELL - 1);
          continue;
        }
        g.fillStyle = colors[ch] ?? colors["."];
        g.fillRect(x, y, CELL, CELL);
        if (ch === "." || ch === "r" || ch === "s") { // light fills get an edge, so they read on any surface
          g.strokeStyle = ch === "r" ? colors.resumedEdge : ch === "s" ? colors.skippedEdge : colors.line;
          g.lineWidth = 1;
          g.strokeRect(x + 0.5, y + 0.5, CELL - 1, CELL - 1);
        }
      }
      if (v.focus >= 0 && v.focus < t.cells.length && document.activeElement === v.canvas) {
        const x = (v.focus % cols) * STEP, y = Math.floor(v.focus / cols) * STEP;
        g.strokeStyle = colors.focus;
        g.lineWidth = 2;
        g.strokeRect(x - 1, y - 1, CELL + 2, CELL + 2);
      }
    }
    paintLegend();
    paintCarriers();
    const now = Date.now();
    if (map.final || now - lastSummary > 5000) { // a live region that changed twice a second would only be noise
      lastSummary = now;
      summaryEl.textContent = summary(map);
    }
  }

  function paintLegend() {
    const totals = {};
    for (const t of map.tracks) for (const [k, n] of Object.entries(t.counts ?? {})) totals[k] = (totals[k] ?? 0) + n;
    for (const s of STATES) {
      const el = root.querySelector(`[data-count="${CSS.escape(s.ch)}"]`);
      if (el) el.textContent = String(totals[s.ch] ?? 0);
      el?.closest("li")?.toggleAttribute("hidden", !totals[s.ch] && (s.ch === "s" || s.ch === "r" || s.ch === "f"));
    }
  }

  function paintCarriers() {
    const list = (map.carriers ?? []).filter((c) => c.bytes > 0 || c.pieces > 0);
    carriersEl.hidden = list.length === 0;
    if (!list.length) return;
    const total = list.reduce((s, c) => s + c.bytes, 0) || 1;
    const body = carriersEl.querySelector("tbody");
    const rows = list.slice().sort((a, b) => b.bytes - a.bytes).map((c) => {
      const tr = document.createElement("tr");
      const td = (text, cls) => { const el = document.createElement("td"); el.textContent = text; if (cls) el.className = cls; return el; };
      const bar = document.createElement("progress");
      bar.className = "pb-progressbar app-pieces__share";
      bar.max = total;
      bar.value = c.bytes;
      const pct = Math.round((c.bytes / total) * 100);
      bar.textContent = `${pct}%`;
      bar.setAttribute("aria-label", `${c.carrier}: ${pct}% of the bytes`);
      const share = document.createElement("td");
      share.className = "app-nowrap";
      share.append(bar, document.createTextNode(` ${pct}%`));
      tr.append(td(c.carrier, "pb-mono"), td(String(c.pieces), "pb-mono"), td(fmtBytes(c.bytes), "pb-mono app-nowrap"), share);
      return tr;
    });
    body.replaceChildren(...rows);
  }

  // ---- tooltip ----
  let tipFor = "", tipTimer = 0;
  function cellAt(v, ev) {
    const r = v.canvas.getBoundingClientRect();
    const cx = Math.floor((ev.clientX - r.left) / STEP), cy = Math.floor((ev.clientY - r.top) / STEP);
    const i = cy * v.cols + cx;
    return cx >= 0 && cx < v.cols && i >= 0 && i < (map?.tracks[v.ti]?.cells.length ?? 0) ? i : -1;
  }
  function placeTip(v, cell) {
    const r = v.canvas.getBoundingClientRect(), host = root.getBoundingClientRect();
    const x = r.left - host.left + (cell % v.cols) * STEP, y = r.top - host.top + Math.floor(cell / v.cols) * STEP;
    tip.style.left = `${Math.max(0, Math.min(x - 8, host.width - tip.offsetWidth))}px`;
    tip.style.top = `${y + STEP + 4}px`;
  }
  function showTip(v, cell) {
    if (cell < 0) { hideTip(); return; }
    const t = map.tracks[v.ti];
    const piece = cell * t.bucket;
    const key = `${v.ti}:${piece}:${map.seq}`;
    clearTimeout(tipTimer);
    tipTimer = setTimeout(async () => {
      tipFor = key;
      let text = `${t.name} ${t.unit === "seconds" ? "segment" : "part"} ${piece + 1}${t.bucket > 1 ? `–${Math.min(piece + t.bucket, t.count)}` : ""} · ${stateOf(t.cells[cell]).label}`;
      try {
        const res = await fetch(`${url}?track=${v.ti}&piece=${piece}`, { credentials: "same-origin", headers: { Accept: "application/json" } });
        if (res.ok) {
          const d = describe(await res.json());
          if (d) text = t.bucket > 1 ? `${d} (cell of ${t.bucket})` : d;
        }
      } catch { /* the outline text above stands */ }
      if (tipFor !== key) return;
      tip.textContent = text;
      tip.hidden = false;
      placeTip(v, cell);
    }, 120);
  }
  function hideTip() { clearTimeout(tipTimer); tipFor = ""; tip.hidden = true; }

  function bindPointer(v) {
    v.canvas.addEventListener("pointermove", (ev) => showTip(v, cellAt(v, ev)));
    v.canvas.addEventListener("pointerleave", hideTip);
    v.canvas.addEventListener("focus", () => { if (v.focus < 0) v.focus = 0; schedule(); showTip(v, v.focus); });
    v.canvas.addEventListener("blur", () => { hideTip(); schedule(); });
    v.canvas.addEventListener("keydown", (ev) => {
      const n = map?.tracks[v.ti]?.cells.length ?? 0;
      const step = { ArrowLeft: -1, ArrowRight: 1, ArrowUp: -v.cols, ArrowDown: v.cols, Home: -Infinity, End: Infinity }[ev.key];
      if (step === undefined) { if (ev.key === "Escape") hideTip(); return; }
      ev.preventDefault();
      v.focus = Math.max(0, Math.min(n - 1, (v.focus < 0 ? 0 : v.focus) + (Number.isFinite(step) ? step : step > 0 ? n : -n)));
      schedule();
      showTip(v, v.focus);
    });
  }

  addEventListener("resize", schedule);
  refetch();
  return {
    onDelta(d) {
      if (!d) return;
      const next = applyDelta(map, d);
      if (next) set(next);
      else refetch();
    },
    refresh: refetch,
  };
}

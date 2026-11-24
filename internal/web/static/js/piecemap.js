// The piece map's model, without the DOM (tests: test/js/piecemap.test.mjs).
// A map is { seq, final, tracks: [{ name, unit, count, bucket, cells, counts,
// active }], carriers }; cells has one state character per cell. Deltas from
// the event stream name the seq they apply to (base); one that does not fit
// means the map must be fetched again.

export const STATES = [
  { ch: "d", key: "done", label: "done" },
  { ch: "a", key: "active", label: "active" },
  { ch: ".", key: "pending", label: "pending" },
  { ch: "f", key: "failed", label: "retrying" },
  { ch: "s", key: "skipped", label: "ads skipped" },
  { ch: "r", key: "resumed", label: "resumed from disk" },
];

const byCh = Object.fromEntries(STATES.map((s) => [s.ch, s]));
export const stateOf = (ch) => byCh[ch] ?? byCh["."];

// applyDelta returns the map with delta d applied, or null when d does not
// apply to it (a reset, or a seq gap): fetch the whole map then.
export function applyDelta(map, d) {
  if (!map || !d || d.reset || d.base !== map.seq) return null;
  const tracks = map.tracks.map((t) => ({ ...t }));
  for (const td of d.tracks ?? []) {
    const t = tracks[td.t];
    if (!t) return null;
    if (td.c?.length) {
      const cells = t.cells.split("");
      for (let k = 0; k + 1 < td.c.length; k += 2) {
        const i = td.c[k];
        if (i < 0 || i >= cells.length) return null;
        cells[i] = String.fromCharCode(td.c[k + 1]);
      }
      t.cells = cells.join("");
    }
    t.active = td.active ?? [];
    t.counts = td.counts ?? t.counts;
  }
  return { ...map, seq: d.seq, final: !!d.final, tracks, carriers: d.carriers ?? map.carriers };
}

// fillOf is how full an active cell is, 0..1, from its active pieces whose
// size is known; null when none is (a segment: its size comes with it).
export function fillOf(track, cell) {
  const lo = cell * track.bucket, hi = lo + track.bucket;
  let done = 0, total = 0;
  for (const a of track.active ?? []) {
    if (a.i >= lo && a.i < hi && a.total > 0) {
      done += a.done;
      total += a.total;
    }
  }
  return total > 0 ? Math.min(done / total, 1) : null;
}

// grid is the columns and rows for n cells of size px (gap included) in width px.
export function grid(n, width, size) {
  const cols = Math.max(1, Math.floor(width / size));
  return { cols, rows: Math.max(1, Math.ceil(n / cols)) };
}

export function fmtBytes(n) {
  if (!(n > 0)) return "0 B";
  const u = ["B", "KiB", "MiB", "GiB", "TiB"];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return `${i ? n.toFixed(1) : n} ${u[i]}`;
}

const noun = (t) => (t.unit === "seconds" ? "segments" : "parts");

// trackSummary says how a track is going, in words.
export function trackSummary(t) {
  const c = t.counts ?? {};
  const done = (c.d ?? 0) + (c.r ?? 0);
  const parts = [`${done} of ${t.count} ${noun(t)} done`];
  if (c.r) parts.push(`${c.r} from disk`);
  if (c.a) parts.push(`${c.a} active`);
  if (c.f) parts.push(`${c.f} retrying`);
  if (c.s) parts.push(`${c.s} ads skipped`);
  return `${t.name}: ${parts.join(", ")}`;
}

// summary is the whole map in words, for the live region.
export function summary(map) {
  if (!map?.tracks?.length) return "";
  const lines = map.tracks.map(trackSummary);
  const shares = (map.carriers ?? []).filter((c) => c.bytes > 0 || c.pieces > 0);
  if (shares.length) lines.push("carried by " + shares.map((c) => `${c.carrier} ${c.pieces} (${fmtBytes(c.bytes)})`).join(", "));
  return lines.join(". ") + (map.final ? ". Finished." : ".");
}

// describe is a piece's tooltip text (PieceInfo from ?track=&piece=).
export function describe(p) {
  if (!p) return "";
  const what = p.unit === "seconds" ? `segment ${p.i + 1}` : `part ${p.i + 1}`;
  const span = p.unit === "seconds"
    ? (p.to > p.from ? `${p.from.toFixed(1)}–${p.to.toFixed(1)} s` : "")
    : (p.to >= p.from && p.to > 0 ? `bytes ${fmtBytes(p.from)}–${fmtBytes(p.to + 1)}` : "");
  const st = stateOf(p.state).label;
  const prog = p.state === "a" && p.total > 0 ? ` ${Math.round((p.done / p.total) * 100)}%` : "";
  const bits = [`${p.track} ${what}`, span, `${st}${prog}`];
  if (p.carrier) bits.push(`via ${p.carrier}`);
  if (p.tries > 1) bits.push(`${p.tries} tries`);
  return bits.filter(Boolean).join(" · ");
}

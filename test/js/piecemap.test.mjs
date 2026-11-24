// The piece map's browser model (internal/web/static/js/piecemap.js): delta
// application, seq gaps, bucket fill and the text summary.
import { test } from "node:test";
import assert from "node:assert/strict";
import { applyDelta, describe, fillOf, grid, summary, trackSummary } from "../../internal/web/static/js/piecemap.js";

const base = () => ({
  seq: 4,
  tracks: [
    { name: "video", unit: "seconds", count: 6, bucket: 1, cells: "dd.a..", counts: { d: 2, ".": 3, a: 1 }, active: [{ i: 3, done: 0, carrier: "direct" }] },
    { name: "file", unit: "bytes", count: 4000, bucket: 2, cells: ".".repeat(2000), counts: { ".": 4000 }, active: [] },
  ],
  carriers: [],
});

test("a delta for this seq applies; cells, active and counts update", () => {
  const m = base();
  const d = {
    seq: 5, base: 4,
    tracks: [{ t: 0, c: [3, "d".charCodeAt(0), 4, "a".charCodeAt(0)], active: [{ i: 4, done: 10, total: 40, carrier: "203.0.113.1:80" }], counts: { d: 3, a: 1, ".": 2 } }],
    carriers: [{ carrier: "direct", pieces: 3, bytes: 300 }],
  };
  const next = applyDelta(m, d);
  assert.equal(next.seq, 5);
  assert.equal(next.tracks[0].cells, "dd.da.");
  assert.equal(next.tracks[0].active[0].i, 4);
  assert.equal(next.tracks[0].counts.d, 3);
  assert.equal(next.tracks[1].cells, m.tracks[1].cells, "untouched track kept");
  assert.equal(next.carriers[0].bytes, 300);
  assert.equal(m.tracks[0].cells, "dd.a..", "the old map is not changed");
});

test("a gap, a reset or a bad index asks for the whole map", () => {
  const m = base();
  assert.equal(applyDelta(m, { seq: 7, base: 6, tracks: [] }), null);
  assert.equal(applyDelta(m, { seq: 5, base: 4, reset: true }), null);
  assert.equal(applyDelta(m, { seq: 5, base: 4, tracks: [{ t: 0, c: [99, 100], active: [] }] }), null);
  assert.equal(applyDelta(m, { seq: 5, base: 4, tracks: [{ t: 5, c: [], active: [] }] }), null);
  assert.equal(applyDelta(null, { seq: 1, base: 0 }), null);
});

test("final is carried, and an empty delta still moves seq", () => {
  const next = applyDelta(base(), { seq: 5, base: 4, final: true, carriers: [] });
  assert.equal(next.seq, 5);
  assert.equal(next.final, true);
});

test("an active cell's fill comes from its pieces of known size", () => {
  const t = { bucket: 2, active: [{ i: 4, done: 30, total: 100 }, { i: 5, done: 70, total: 100 }, { i: 9, done: 5 }] };
  assert.equal(fillOf(t, 2), 0.5);
  assert.equal(fillOf(t, 4), null, "a segment's size is not known while it downloads");
  assert.equal(fillOf(t, 0), null);
});

test("grid wraps cells to the width", () => {
  assert.deepEqual(grid(100, 120, 12), { cols: 10, rows: 10 });
  assert.deepEqual(grid(5, 6, 12), { cols: 1, rows: 5 });
});

test("summaries read as text", () => {
  const m = base();
  assert.equal(trackSummary(m.tracks[0]), "video: 2 of 6 segments done, 1 active");
  m.carriers = [{ carrier: "direct", pieces: 2, bytes: 2048 }];
  m.final = true;
  assert.match(summary(m), /carried by direct 2 \(2\.0 KiB\)\. Finished\.$/);
  assert.equal(describe({ track: "file", i: 0, unit: "bytes", from: 0, to: 1048575, state: "d", carrier: "203.0.113.1:80", tries: 2 }),
    "file part 1 · bytes 0 B–1.0 MiB · done · via 203.0.113.1:80 · 2 tries");
  assert.equal(describe({ track: "video", i: 2, unit: "seconds", from: 8, to: 12, state: "a", tries: 1 }), "video segment 3 · 8.0–12.0 s · active");
});

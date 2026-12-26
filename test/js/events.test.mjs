import { test } from 'node:test';
import assert from 'node:assert/strict';
import { progressMeta } from '../../internal/web/static/js/events.js';

// The same cases as TestProgressMeta (internal/web/internal_test.go): the server renders the line first.
test('progressMeta says only what is known', () => {
  assert.equal(progressMeta({}), 'starting');
  assert.equal(progressMeta({ stage: 'connecting' }), 'connecting');
  assert.equal(progressMeta({ percent: 39.2, speedBps: 6_400_000, etaSeconds: 51 }), '39% · 6.4 MB/s · 0:51 left');
  assert.equal(progressMeta({ percent: 39.2, bytesDone: 212_000_000, bytesTotal: 540_000_000, segsDone: 190, segsTotal: 482, stage: 'video' }, true), '39% · 212 MB of 540 MB · 190/482 segments · video');
  assert.equal(progressMeta({ bytesDone: 5_000_000, speedBps: 1_000_000, stage: 'downloading' }, true), '5 MB · 1 MB/s · downloading');
});

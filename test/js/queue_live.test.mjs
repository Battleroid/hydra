import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mustRefresh, filterKinds, sortKey, splitTerms } from '../../internal/web/static/js/queue_live.js';

test('splitTerms keeps quoted phrases together', () => {
  assert.deepEqual(splitTerms('status:done "two words" -x'), ['status:done', '"two words"', '-x']);
  assert.deepEqual(splitTerms('  a   b '), ['a', 'b']);
  assert.deepEqual(splitTerms(''), []);
  assert.deepEqual(splitTerms(undefined), []);
});

test('filterKinds: keys, negation, text', () => {
  assert.deepEqual([...filterKinds('status:failed -host:x.com').keys].sort(), ['host', 'status']);
  assert.equal(filterKinds('status:failed').text, false);
  assert.equal(filterKinds('words').text, true);
  assert.equal(filterKinds('"a phrase"').text, true);
  assert.equal(filterKinds('-draft').text, true);
  assert.equal(filterKinds('size>1g').keys.has('size'), true);
  assert.equal(filterKinds('SIZE:>1g').keys.has('size'), true);
  assert.equal(filterKinds('https://example.com/x').text, true);
  assert.equal(filterKinds('a>b').text, true);
  const unknown = filterKinds('colour:red');
  assert.equal(unknown.keys.size, 0);
  assert.equal(unknown.text, false); // the server ignores it
  assert.equal(filterKinds('').text, false);
});

test('sortKey falls back to added like the server', () => {
  assert.equal(sortKey(''), 'added');
  assert.equal(sortKey('?sort=size&dir=asc'), 'size');
  assert.equal(sortKey('?sort=progress'), 'added');
  assert.equal(sortKey('?sort=TITLE'), 'added');
});

test('a row that is not on the page always refreshes the table', () => {
  assert.equal(mustRefresh('', false), true);
  assert.equal(mustRefresh('?sort=host', false), true);
});

test('plain queue, or fixed sorts and filters: swap the row', () => {
  assert.equal(mustRefresh('', true), false);
  assert.equal(mustRefresh('?sort=added&dir=asc', true), false);
  assert.equal(mustRefresh('?sort=host&dir=desc', true), false);
  assert.equal(mustRefresh('?hidden=1', true), false);
  assert.equal(mustRefresh('?page=2', true), false);
  assert.equal(mustRefresh('?q=host:example.com', true), false);
  assert.equal(mustRefresh('?q=-host:x.com+added:7d&sort=host', true), false);
  assert.equal(mustRefresh('?q=colour:red', true), false);
});

test('sorts that a job update can move: refresh', () => {
  for (const key of ['status', 'size', 'title', 'dest', 'updated']) {
    assert.equal(mustRefresh(`?sort=${key}`, true), true, key);
    assert.equal(mustRefresh(`?sort=${key}&dir=asc`, true), true, key);
  }
});

test('filters on what an update can change: refresh', () => {
  for (const q of ['status:failed', '-status:done', 'status:active', 'size:>1g', 'size>1g', '-size:<500m', 'kind:hls', 'rule:default',
    'host:a.com kind:dash', 'words', '"a phrase"', '-draft', 'added:7d status:failed']) {
    assert.equal(mustRefresh('?q=' + encodeURIComponent(q), true), true, q);
  }
});

test('junk in the URL is read like the server reads it', () => {
  assert.equal(mustRefresh('?sort=%3Bdrop', true), false); // falls back to added
  assert.equal(mustRefresh('?sort=size;DROP', true), false); // not the key "size": added
  assert.equal(mustRefresh('?q=', true), false);
});

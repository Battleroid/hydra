import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

const file = fileURLToPath(new URL('../../clients/userscript/hydra.user.js', import.meta.url));

function load(source = readFileSync(file, 'utf8')) {
  // Same realm as the tests so deepEqual sees ordinary prototypes.
  globalThis.__HYDRA_TEST__ = {};
  try {
    vm.runInThisContext(source, { filename: 'hydra.user.js' });
    return globalThis.__HYDRA_TEST__.exports;
  } finally {
    delete globalThis.__HYDRA_TEST__;
  }
}

const h = load();
const BASE = 'https://site.example/watch/1';

test('script loads without touching the DOM and exports helpers', () => {
  assert.equal(typeof h.classify, 'function');
  assert.equal(typeof h.buildRequest, 'function');
});

test('classify: kinds by extension on the path', () => {
  assert.deepEqual(h.classify('https://cdn.example/a/master.m3u8?token=1'), { url: 'https://cdn.example/a/master.m3u8?token=1', kind: 'hls' });
  assert.equal(h.classify('https://cdn.example/a/manifest.MPD').kind, 'dash');
  for (const ext of ['mp4', 'webm', 'm4v', 'mov']) {
    assert.equal(h.classify(`https://cdn.example/v.${ext}#t=3`).kind, 'direct', ext);
  }
  assert.equal(h.classify('/rel/v.mp4', BASE).url, 'https://site.example/rel/v.mp4');
});

test('classify: thumbnail decoys and query-only matches are rejected', () => {
  assert.equal(h.classify('https://cdn.example/x.mp4/x.mp4-9.jpg'), null);
  assert.equal(h.classify('https://cdn.example/thumbs/clip.mp4.jpg?x=1'), null);
  assert.equal(h.classify('https://cdn.example/watch?file=a.mp4'), null);
  assert.equal(h.classify('https://cdn.example/a.m3u8.png'), null);
  assert.equal(h.classify('https://cdn.example/page'), null);
});

test('classify: non-http schemes and junk are rejected', () => {
  assert.equal(h.classify('blob:https://site.example/uuid'), null);
  assert.equal(h.classify('data:video/mp4;base64,AAAA'), null);
  assert.equal(h.classify('ftp://x/a.mp4'), null);
  assert.equal(h.classify(''), null);
  assert.equal(h.classify(undefined), null);
});

test('videoSrc: blob/data filtered, extensionless kept without a kind', () => {
  assert.equal(h.videoSrc('blob:https://site.example/uuid'), null);
  assert.equal(h.videoSrc('data:video/mp4;base64,AAAA'), null);
  assert.deepEqual(h.videoSrc('https://cdn.example/stream/123'), { url: 'https://cdn.example/stream/123', kind: '' });
  assert.equal(h.videoSrc('https://cdn.example/a.m3u8').kind, 'hls');
});

test('dedupeCap: removes duplicates and caps at 20', () => {
  const items = [];
  for (let i = 0; i < 50; i++) items.push({ url: `https://c.example/${i % 30}.mp4`, kind: 'direct' });
  const out = h.dedupeCap(items, h.MAX_MEDIA);
  assert.equal(out.length, 20);
  assert.equal(new Set(out.map((m) => m.url)).size, 20);
  assert.deepEqual(h.dedupeCap([{ url: 'https://a/x', kind: '' }]), [{ url: 'https://a/x' }]);
});

function video({ currentSrc = '', src = '', sources = [] } = {}) {
  return { currentSrc, src, querySelectorAll: (sel) => (sel === 'source' ? sources.map((s) => ({ src: s })) : []) };
}

test('collect: video srcs, <source> children, resource entries, with filtering', () => {
  const page = {
    href: BASE,
    videos: [
      video({ currentSrc: 'blob:https://site.example/u', sources: ['https://cdn.example/a.mp4', '/rel/b.webm'] }),
      video({ src: 'https://cdn.example/a.mp4' }),
    ],
    resources: [
      { name: 'https://cdn.example/x.mp4/x.mp4-9.jpg' },
      { name: 'https://cdn.example/seg/1.ts' },
      { name: 'https://cdn.example/f.mp4?sig=1' },
      { name: 'https://cdn.example/master.m3u8?t=2' },
      { name: 'https://cdn.example/manifest.mpd' },
    ],
  };
  assert.deepEqual(h.collect(page), [
    { url: 'https://cdn.example/a.mp4', kind: 'direct' },
    { url: 'https://site.example/rel/b.webm', kind: 'direct' },
    { url: 'https://cdn.example/master.m3u8?t=2', kind: 'hls' },
    { url: 'https://cdn.example/manifest.mpd', kind: 'dash' },
    { url: 'https://cdn.example/f.mp4?sig=1', kind: 'direct' },
  ]);
});

test('collect: hovered video goes first and others follow', () => {
  const a = video({ currentSrc: 'https://cdn.example/a.mp4' });
  const b = video({ currentSrc: 'https://cdn.example/b.mp4' });
  const page = { href: BASE, videos: [a, b], resources: [] };
  assert.deepEqual(h.collect(page, b).map((m) => m.url), ['https://cdn.example/b.mp4', 'https://cdn.example/a.mp4']);
});

test('collect: manifests survive the cap over direct resources', () => {
  const resources = [];
  for (let i = 0; i < 30; i++) resources.push({ name: `https://c.example/f${i}.mp4` });
  resources.push({ name: 'https://c.example/late.m3u8' });
  const out = h.collect({ href: BASE, videos: [], resources });
  assert.equal(out.length, 20);
  assert.equal(out[0].url, 'https://c.example/late.m3u8');
});

test('buildRequest: matches core.Request shape', () => {
  const page = { href: BASE, title: 'A Title - Site', userAgent: 'UA/1', cookie: 'a=b', videos: [], resources: [{ name: 'https://c.example/m.m3u8' }] };
  const body = h.buildRequest(page, { maxHeight: 720 });
  assert.deepEqual(body, {
    pageUrl: BASE,
    title: 'A Title - Site',
    media: [{ url: 'https://c.example/m.m3u8', kind: 'hls' }],
    headers: { referer: BASE, userAgent: 'UA/1', cookie: 'a=b' },
    quality: { maxHeight: 720 },
  });
});

test('buildRequest: omits empty fields', () => {
  const body = h.buildRequest({ href: BASE, title: '', userAgent: '', cookie: '', videos: [], resources: [] }, { maxHeight: 0 });
  assert.deepEqual(body, { pageUrl: BASE, headers: { referer: BASE } });
});

test('snapshot: reads a document-like object', () => {
  const doc = { title: 'T', cookie: 'c=1', querySelectorAll: () => [video({ src: 'https://c.example/a.mp4' })] };
  const win = {
    location: { href: BASE },
    navigator: { userAgent: 'UA' },
    performance: { getEntriesByType: (t) => (t === 'resource' ? [{ name: 'https://c.example/m.mpd' }] : []) },
  };
  const snap = h.snapshot(doc, win);
  assert.equal(snap.href, BASE);
  assert.equal(snap.videos.length, 1);
  const body = h.buildRequest(snap, h.withDefaults({}));
  assert.deepEqual(body.media.map((m) => m.kind), ['direct', 'dash']);
});

test('settings defaults and normalisation', () => {
  const d = h.withDefaults(null);
  assert.equal(d.showButton, true);
  assert.equal(d.maxHeight, 0);
  assert.equal(d.token, '');
  assert.equal(d.server, '{{SERVER_URL}}');
  assert.equal(h.needsSetup(d), true);
  const s = h.withDefaults({ server: ' https://hydra.example.com/// ', token: ' tok ', showButton: false, maxHeight: '1080' });
  assert.deepEqual(s, { server: 'https://hydra.example.com', token: 'tok', showButton: false, maxHeight: 1080, hotkey: 'Alt+Shift+D' });
  assert.equal(h.needsSetup(s), false);
  assert.equal(h.withDefaults({ server: 'javascript:alert(1)' }).server, '');
  assert.equal(h.needsSetup({ ...s, token: '' }), true);
});

test('placeholder check survives the server substituting {{SERVER_URL}}', () => {
  const served = readFileSync(file, 'utf8').replaceAll('{{SERVER_URL}}', 'https://hydra.example.com');
  const served$ = load(served);
  const s = served$.withDefaults(null);
  assert.equal(s.server, 'https://hydra.example.com');
  assert.equal(served$.needsSetup({ ...s, token: 't' }), false);
  assert.match(served, /@downloadURL\s+https:\/\/hydra\.example\.com\/userscript\/hydra\.user\.js/);
});

test('interpret: success and error mapping', () => {
  assert.deepEqual(h.interpret(202, '{"id":"j1","status":"queued","destPath":"a/b.mp4"}'), {
    ok: true,
    job: { id: 'j1', status: 'queued', destPath: 'a/b.mp4' },
  });
  assert.equal(h.interpret(202, 'nope').ok, false);
  assert.match(h.interpret(401, '{"error":"bad token"}').error, /token/i);
  assert.equal(h.interpret(400, '{"error":"pageUrl required"}').error, 'pageUrl required');
  assert.equal(h.interpret(0, '').error, 'Cannot reach the server');
  assert.equal(h.interpret(502, '<html>').error, 'Server error 502');
  assert.equal(h.jobPageUrl('https://h.example', 'a b'), 'https://h.example/jobs/a%20b');
});

// ---- hotkey ----

const ev = (code, mods = {}) => ({ code, ctrlKey: !!mods.ctrl, altKey: !!mods.alt, shiftKey: !!mods.shift, metaKey: !!mods.meta });

test('parseCombo: modifiers in any order and case, keys by code', () => {
  assert.deepEqual(h.parseCombo('Ctrl+Alt+H'), { ctrl: true, alt: true, shift: false, meta: false, code: 'KeyH' });
  assert.deepEqual(h.parseCombo('shift+ctrl+f9'), { ctrl: true, alt: false, shift: true, meta: false, code: 'F9' });
  assert.deepEqual(h.parseCombo('Cmd+Option+7'), { ctrl: false, alt: true, shift: false, meta: true, code: 'Digit7' });
  assert.equal(h.parseCombo('Ctrl+/').code, 'Slash');
  assert.equal(h.parseCombo('Alt+Up').code, 'ArrowUp');
  assert.equal(h.parseCombo('Ctrl+Num5').code, 'Numpad5');
});

test('parseCombo: junk is null', () => {
  for (const bad of ['', '   ', 'Ctrl+', 'Ctrl+Alt', 'Ctrl+A+B', 'Ctrl+Banana', 'Ctrl+Escape', '+', undefined, null, 5]) {
    assert.equal(h.parseCombo(bad), null, String(bad));
  }
});

test('formatCombo: canonical order, round-trips, empty for null', () => {
  assert.equal(h.formatCombo({ ctrl: true, alt: true, shift: false, meta: false, code: 'KeyH' }), 'Ctrl+Alt+H');
  assert.equal(h.formatCombo({ ctrl: false, alt: false, shift: true, meta: true, code: 'ArrowLeft' }), 'Shift+Meta+Left');
  for (const text of ['Alt+Shift+D', 'Ctrl+Alt+Shift+Meta+F12', 'Ctrl+\\','Alt+`', 'Ctrl+Num0', 'Meta+Space']) {
    assert.equal(h.formatCombo(h.parseCombo(text)), text);
  }
  assert.equal(h.formatCombo(h.parseCombo('Shift+Ctrl+X')), 'Ctrl+Shift+X');
  assert.equal(h.formatCombo(null), '');
  assert.equal(h.formatCombo({ ctrl: true, code: 'ShiftLeft' }), '');
});

test('comboFromEvent: bare modifiers and unnamed keys give null', () => {
  assert.equal(h.comboFromEvent(ev('ControlLeft', { ctrl: true })), null);
  assert.equal(h.comboFromEvent(ev('Escape')), null);
  assert.deepEqual(h.comboFromEvent(ev('KeyD', { alt: true, shift: true })), h.parseCombo('Alt+Shift+D'));
});

test('matchesCombo: by code and exact modifiers, whatever the layout says the key is', () => {
  const c = h.parseCombo('Ctrl+Alt+H');
  assert.equal(h.matchesCombo(ev('KeyH', { ctrl: true, alt: true }), c), true);
  // Dvorak or AZERTY: event.key differs, event.code is what was pressed
  assert.equal(h.matchesCombo({ ...ev('KeyH', { ctrl: true, alt: true }), key: 'd' }, c), true);
  assert.equal(h.matchesCombo(ev('KeyJ', { ctrl: true, alt: true }), c), false);
  assert.equal(h.matchesCombo(ev('KeyH', { ctrl: true }), c), false, 'a missing modifier');
  assert.equal(h.matchesCombo(ev('KeyH', { ctrl: true, alt: true, shift: true }), c), false, 'an extra modifier');
  assert.equal(h.matchesCombo(ev('KeyH', { ctrl: true, alt: true }), null), false, 'disabled');
});

test('validateCombo: modifiers required except F keys, browser shortcuts refused', () => {
  const v = (t) => h.validateCombo(h.parseCombo(t));
  assert.equal(v('Ctrl+Alt+H').ok, true);
  assert.equal(v('Alt+Shift+D').ok, true);
  assert.equal(v('Meta+K').ok, true);
  assert.equal(v('F8').ok, true);
  assert.equal(v('Shift+F8').ok, true);
  assert.match(v('H').error, /Ctrl, Alt or Meta/);
  assert.equal(v('Shift+H').ok, false, 'Shift alone types a capital');
  assert.equal(v('Space').ok, false);
  for (const t of ['Ctrl+W', 'Ctrl+T', 'Ctrl+N', 'Ctrl+Q', 'Ctrl+L', 'Ctrl+R', 'Ctrl+Shift+T', 'Ctrl+Shift+N', 'F5', 'F12']) {
    const r = v(t);
    assert.equal(r.ok, false, t);
    assert.match(r.error, /browser shortcut/, t);
  }
  assert.equal(v('Ctrl+Shift+R').ok, true, 'not on the list');
  assert.equal(h.validateCombo(null).ok, true, 'none disables it');
  assert.equal(h.validateCombo('').ok, true);
  assert.equal(h.validateCombo({ ctrl: true, code: 'Escape' }).ok, false);
});

test('hotkeyAllowedIn: typing fields only for combos with Ctrl, Alt or Meta', () => {
  const input = { tagName: 'INPUT' };
  const area = { tagName: 'textarea' };
  const select = { tagName: 'SELECT' };
  const rich = { tagName: 'DIV', isContentEditable: true };
  const page = { tagName: 'BODY' };
  for (const el of [input, area, select, rich]) {
    assert.equal(h.isEditable(el), true);
    assert.equal(h.hotkeyAllowedIn(el, h.parseCombo('Shift+F8')), false);
    assert.equal(h.hotkeyAllowedIn(el, h.parseCombo('F8')), false);
    assert.equal(h.hotkeyAllowedIn(el, h.parseCombo('Ctrl+H')), true);
    assert.equal(h.hotkeyAllowedIn(el, h.parseCombo('Alt+Shift+D')), true);
    assert.equal(h.hotkeyAllowedIn(el, h.parseCombo('Meta+K')), true);
  }
  assert.equal(h.isEditable(page), false);
  assert.equal(h.hotkeyAllowedIn(page, h.parseCombo('F8')), true);
  assert.equal(h.hotkeyAllowedIn(null, h.parseCombo('F8')), true);
});

test('settings: hotkey defaults to Alt+Shift+D, "" turns it off, junk falls back', () => {
  assert.equal(h.DEFAULTS.hotkey, 'Alt+Shift+D');
  assert.equal(h.withDefaults(null).hotkey, 'Alt+Shift+D');
  assert.equal(h.withDefaults({ server: 'https://h.example', token: 't' }).hotkey, 'Alt+Shift+D', 'settings saved by 0.1.0');
  assert.equal(h.withDefaults({ hotkey: '' }).hotkey, '');
  assert.equal(h.withDefaults({ hotkey: '  ' }).hotkey, '');
  assert.equal(h.withDefaults({ hotkey: 'shift+ctrl+h' }).hotkey, 'Ctrl+Shift+H');
  assert.equal(h.withDefaults({ hotkey: 'Ctrl+W' }).hotkey, 'Alt+Shift+D');
  assert.equal(h.withDefaults({ hotkey: 'nonsense' }).hotkey, 'Alt+Shift+D');
});

test('the @version was bumped past 0.1.0', () => {
  assert.match(readFileSync(file, 'utf8'), /@version\s+0\.2\.0/);
});

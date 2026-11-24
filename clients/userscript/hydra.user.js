// ==UserScript==
// @name         Hydra
// @namespace    https://github.com/Battleroid/hls-hydra
// @version      0.2.0
// @description  Send the current page's video to your hls-hydra server.
// @match        *://*/*
// @grant        GM_xmlhttpRequest
// @grant        GM_getValue
// @grant        GM_setValue
// @grant        GM_registerMenuCommand
// @grant        GM_notification
// @connect      *
// @run-at       document-idle
// @downloadURL  {{SERVER_URL}}/userscript/hydra.user.js
// @updateURL    {{SERVER_URL}}/userscript/hydra.user.js
// ==/UserScript==

// The server serves this file at /userscript/hydra.user.js and replaces the
// placeholder above with its public URL. All traffic goes through
// GM_xmlhttpRequest: page-context fetches to a private server are blocked by
// CSP and private-network rules on many sites, and CORS does not apply here.
//
// Tests load this file with globalThis.__HYDRA_TEST__ set; the pure helpers
// are then exported on __HYDRA_TEST__.exports and nothing touches the DOM.
(function () {
  'use strict';

  // ---- pure logic ---------------------------------------------------------

  // Split so the server's {{SERVER_URL}} substitution can't also rewrite the
  // comparison that detects an unsubstituted copy.
  const PLACEHOLDER = '{{SERVER' + '_URL}}';
  const DEFAULT_SERVER = '{{SERVER_URL}}';
  const MAX_MEDIA = 20;
  const MIN_VIDEO_WIDTH = 200;

  const DEFAULT_HOTKEY = 'Alt+Shift+D';

const DEFAULTS = Object.freeze({ server: DEFAULT_SERVER, token: '', showButton: true, maxHeight: 0, hotkey: DEFAULT_HOTKEY });

  const MANIFEST_RE = /\.(m3u8|mpd)$/i;
  const DIRECT_RE = /\.(mp4|webm|m4v|mov)$/i;

  // Returns {url, kind} if u is a plausible media URL, else null. Matching is
  // on the URL path only, so "/x.mp4/x.mp4-9.jpg" (a thumbnail) and
  // "/watch?file=a.mp4" do not count.
  function classify(u, base) {
    if (typeof u !== 'string' || !u) return null;
    let url;
    try { url = new URL(u, base); } catch (e) { return null; }
    if (url.protocol !== 'http:' && url.protocol !== 'https:') return null;
    const path = url.pathname;
    let kind = null;
    const m = MANIFEST_RE.exec(path);
    if (m) kind = m[1].toLowerCase() === 'm3u8' ? 'hls' : 'dash';
    else if (DIRECT_RE.test(path)) kind = 'direct';
    return kind ? { url: url.href, kind } : null;
  }

  // A <video> src the server can use: absolute http(s), never blob:/data:.
  // Unlike classify() it accepts any extension (players often use
  // extensionless URLs); kind is set only when the path says so.
  function videoSrc(u, base) {
    if (typeof u !== 'string' || !u) return null;
    let url;
    try { url = new URL(u, base); } catch (e) { return null; }
    if (url.protocol !== 'http:' && url.protocol !== 'https:') return null;
    return classify(url.href) || { url: url.href, kind: '' };
  }

  function dedupeCap(items, cap) {
    const limit = cap || MAX_MEDIA;
    const seen = new Set();
    const out = [];
    for (const it of items) {
      if (!it || !it.url || seen.has(it.url)) continue;
      seen.add(it.url);
      out.push(it.kind ? { url: it.url, kind: it.kind } : { url: it.url });
      if (out.length >= limit) break;
    }
    return out;
  }

  function toArray(list) { return list ? Array.prototype.slice.call(list) : []; }

  // Media URLs from <video>-like objects ({currentSrc, src, querySelectorAll}).
  function videoHints(videos, base) {
    const out = [];
    for (const v of videos) {
      for (const raw of [v.currentSrc, v.src]) {
        const h = videoSrc(raw, base);
        if (h) out.push(h);
      }
      const sources = typeof v.querySelectorAll === 'function' ? toArray(v.querySelectorAll('source')) : [];
      for (const s of sources) {
        const h = videoSrc(s.src || (s.getAttribute && s.getAttribute('src')), base);
        if (h) out.push(h);
      }
    }
    return out;
  }

  // Resource-timeline entries ({name}) that look like manifests or files.
  // Manifests come first: they are the better candidates when the cap bites.
  function resourceHints(entries, base) {
    const manifests = [];
    const files = [];
    for (const e of entries || []) {
      const c = classify(e && e.name, base);
      if (!c) continue;
      (c.kind === 'direct' ? files : manifests).push(c);
    }
    return manifests.concat(files);
  }

  // page is the snapshot {href, title, userAgent, cookie, videos[], resources[]}.
  // hovered, when given, is one of the videos and goes first.
  function collect(page, hovered) {
    const base = page.href;
    const all = page.videos || [];
    const hints = videoHints(hovered ? [hovered] : all, base);
    if (hovered) hints.push.apply(hints, videoHints(all.filter((v) => v !== hovered), base));
    hints.push.apply(hints, resourceHints(page.resources, base));
    return dedupeCap(hints, MAX_MEDIA);
  }

  function buildRequest(page, settings, hovered) {
    const body = { pageUrl: page.href };
    if (page.title) body.title = page.title;
    const media = collect(page, hovered);
    if (media.length) body.media = media;
    const headers = { referer: page.href };
    if (page.userAgent) headers.userAgent = page.userAgent;
    if (page.cookie) headers.cookie = page.cookie;
    body.headers = headers;
    const mh = Number(settings && settings.maxHeight);
    if (mh > 0) body.quality = { maxHeight: Math.floor(mh) };
    return body;
  }

  // Snapshot a real or fake document/window into the plain object above.
  function snapshot(doc, win) {
    let resources = [];
    try { resources = toArray(win.performance.getEntriesByType('resource')); } catch (e) { /* ignore */ }
    let cookie = '';
    try { cookie = doc.cookie || ''; } catch (e) { /* ignore */ }
    return {
      href: win.location.href,
      title: doc.title || '',
      userAgent: (win.navigator && win.navigator.userAgent) || '',
      cookie,
      videos: toArray(doc.querySelectorAll('video')),
      resources,
    };
  }

  // Trimmed, no trailing slash, http(s) only. Returns the placeholder
  // unchanged, or '' if the value isn't a usable URL.
  function normalizeServer(v) {
    v = String(v || '').trim().replace(/\/+$/, '');
    if (v === PLACEHOLDER) return v;
    return /^https?:\/\/[^\s/]+/i.test(v) ? v : '';
  }

  // ---- hotkey -------------------------------------------------------------
  //
  // A combo is {ctrl, alt, shift, meta, code}. It is stored as text such as
  // "Ctrl+Alt+H" (modifiers in that order, then a key label). Matching is on
  // KeyboardEvent.code, so a layout change moves nothing; the label is only
  // what the dialog shows, and is the key's name on a US layout.

  const NAMED_CODES = {
    Space: 'Space', Enter: 'Enter', Backspace: 'Backspace', Delete: 'Delete', Insert: 'Insert',
    Home: 'Home', End: 'End', PageUp: 'PageUp', PageDown: 'PageDown',
    ArrowUp: 'Up', ArrowDown: 'Down', ArrowLeft: 'Left', ArrowRight: 'Right',
    Minus: '-', Equal: '=', BracketLeft: '[', BracketRight: ']', Backslash: '\\', Semicolon: ';',
    Quote: "'", Backquote: '`', Comma: ',', Period: '.', Slash: '/',
  };
  const LABEL_TO_CODE = {};
  const CODE_TO_LABEL = {};
  (function () {
    for (const code of Object.keys(NAMED_CODES)) { CODE_TO_LABEL[code] = NAMED_CODES[code]; LABEL_TO_CODE[NAMED_CODES[code].toLowerCase()] = code; }
    for (let i = 0; i < 26; i++) {
      const ch = String.fromCharCode(65 + i);
      CODE_TO_LABEL['Key' + ch] = ch; LABEL_TO_CODE[ch.toLowerCase()] = 'Key' + ch;
    }
    for (let i = 0; i < 10; i++) {
      CODE_TO_LABEL['Digit' + i] = String(i); LABEL_TO_CODE[String(i)] = 'Digit' + i;
      CODE_TO_LABEL['Numpad' + i] = 'Num' + i; LABEL_TO_CODE['num' + i] = 'Numpad' + i;
    }
    for (let i = 1; i <= 24; i++) { CODE_TO_LABEL['F' + i] = 'F' + i; LABEL_TO_CODE['f' + i] = 'F' + i; }
  })();

  const MOD_NAMES = { ctrl: 'ctrl', control: 'ctrl', alt: 'alt', option: 'alt', shift: 'shift', meta: 'meta', cmd: 'meta', command: 'meta', win: 'meta', super: 'meta' };
  const isFKey = (code) => /^F([1-9]|1\d|2[0-4])$/.test(code);

  // "Ctrl+Alt+H" -> combo, or null when it is empty or not understood.
  function parseCombo(text) {
    if (typeof text !== 'string') return null;
    const parts = text.split('+').map((p) => p.trim()).filter(Boolean);
    if (!parts.length) return null;
    const c = { ctrl: false, alt: false, shift: false, meta: false, code: '' };
    for (const raw of parts) {
      const t = raw.toLowerCase();
      if (MOD_NAMES[t]) { c[MOD_NAMES[t]] = true; continue; }
      const code = LABEL_TO_CODE[t];
      if (!code || c.code) return null; // unknown key, or a second key
      c.code = code;
    }
    return c.code ? c : null;
  }

  // combo -> "Ctrl+Alt+Shift+Meta+H"; '' for null.
  function formatCombo(c) {
    if (!c || !c.code || !CODE_TO_LABEL[c.code]) return '';
    const out = [];
    if (c.ctrl) out.push('Ctrl');
    if (c.alt) out.push('Alt');
    if (c.shift) out.push('Shift');
    if (c.meta) out.push('Meta');
    out.push(CODE_TO_LABEL[c.code]);
    return out.join('+');
  }

  // A combo from a keydown; null for a bare modifier or a key with no name here.
  function comboFromEvent(e) {
    if (!e || !CODE_TO_LABEL[e.code]) return null;
    return { ctrl: !!e.ctrlKey, alt: !!e.altKey, shift: !!e.shiftKey, meta: !!e.metaKey, code: e.code };
  }

  function matchesCombo(e, c) {
    return !!(c && e && e.code === c.code &&
      !!e.ctrlKey === c.ctrl && !!e.altKey === c.alt && !!e.shiftKey === c.shift && !!e.metaKey === c.meta);
  }

  // Combos the browser takes before the page sees them, so they could never fire.
  const RESERVED = ['Ctrl+W', 'Ctrl+T', 'Ctrl+N', 'Ctrl+Q', 'Ctrl+L', 'Ctrl+R', 'Ctrl+Shift+T', 'Ctrl+Shift+N', 'Alt+F4', 'F5', 'F12'];

  // {ok:true} for a usable combo (or null: no hotkey), else {ok:false, error}.
  function validateCombo(c) {
    if (c === null || c === undefined || c === '') return { ok: true };
    if (!c || !CODE_TO_LABEL[c.code]) return { ok: false, error: 'That key cannot be used.' };
    if (!c.ctrl && !c.alt && !c.meta && !isFKey(c.code)) {
      return { ok: false, error: 'Hold Ctrl, Alt or Meta with the key (Shift alone is not enough), or use an F key.' };
    }
    const text = formatCombo(c);
    if (RESERVED.includes(text)) return { ok: false, error: text + ' is a browser shortcut and would never reach the page. Pick another.' };
    return { ok: true };
  }

  // Inside a text field, a hotkey with only Shift (or none) would swallow typing.
  function isEditable(el) {
    if (!el) return false;
    const tag = String(el.tagName || '').toUpperCase();
    return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || !!el.isContentEditable;
  }
  function hotkeyAllowedIn(target, c) {
    return !isEditable(target) || !!(c && (c.ctrl || c.alt || c.meta));
  }

  // The stored hotkey: '' means off, a missing or unusable one means the default.
  function normalizeHotkey(v) {
    if (v === undefined || v === null) return DEFAULT_HOTKEY;
    const text = String(v).trim();
    if (text === '') return '';
    const c = parseCombo(text);
    return c && validateCombo(c).ok ? formatCombo(c) : DEFAULT_HOTKEY;
  }

  function withDefaults(stored) {
    const s = Object.assign({}, DEFAULTS, stored || {});
    s.server = normalizeServer(s.server);
    s.token = String(s.token || '').trim();
    s.showButton = s.showButton !== false && s.showButton !== 'false';
    const mh = parseInt(s.maxHeight, 10);
    s.maxHeight = mh > 0 ? mh : 0;
    s.hotkey = normalizeHotkey(s.hotkey);
    return s;
  }

  function needsSetup(s) {
    return !s.server || s.server === PLACEHOLDER || !s.token;
  }

  function jobPageUrl(server, id) { return server + '/jobs/' + encodeURIComponent(id); }

  // Turn an HTTP result into {ok, job} or {ok:false, error}.
  function interpret(status, text) {
    let data = null;
    try { data = JSON.parse(text); } catch (e) { /* not JSON */ }
    if (status === 200 || status === 201 || status === 202) {
      if (data && data.id) return { ok: true, job: data };
      return { ok: false, error: 'Unexpected response from server' };
    }
    if (status === 0) return { ok: false, error: 'Cannot reach the server' };
    if (status === 401) return { ok: false, error: 'Unauthorized: check the API token' };
    if (status === 429) return { ok: false, error: (data && data.error) || 'Rate limited, try again shortly' };
    return { ok: false, error: (data && data.error) || 'Server error ' + status };
  }

  if (globalThis.__HYDRA_TEST__) {
    globalThis.__HYDRA_TEST__.exports = {
      DEFAULTS, DEFAULT_HOTKEY, MAX_MEDIA, MIN_VIDEO_WIDTH, PLACEHOLDER,
      classify, videoSrc, dedupeCap, videoHints, resourceHints, collect,
      buildRequest, snapshot, withDefaults, parseCombo, formatCombo, comboFromEvent, matchesCombo, validateCombo, isEditable, hotkeyAllowedIn, normalizeHotkey,
      normalizeServer, needsSetup, jobPageUrl, interpret,
    };
    return;
  }

  // ---- runtime ------------------------------------------------------------

  if (window.top !== window.self) return; // UI lives in the top frame only

  const KEY = 'hydra.settings';
  const loadSettings = () => withDefaults(GM_getValue(KEY, null));
  const saveSettings = (s) => GM_setValue(KEY, withDefaults(s));
  let hotkey = parseCombo(loadSettings().hotkey);
  // Another tab may have changed it: look again when this one gets focus.
  window.addEventListener('focus', () => { hotkey = parseCombo(loadSettings().hotkey); });

  function request(opts) {
    return new Promise((resolve) => {
      GM_xmlhttpRequest(Object.assign({
        timeout: 20000,
        onload: (r) => resolve({ status: r.status, text: r.responseText || '' }),
        onerror: () => resolve({ status: 0, text: '' }),
        ontimeout: () => resolve({ status: 0, text: '' }),
      }, opts));
    });
  }

  // One closed shadow root holds the button, toast and dialog.
  const host = document.createElement('div');
  host.style.cssText = 'all:initial;position:fixed;inset:0;z-index:2147483647;pointer-events:none;';
  const root = host.attachShadow({ mode: 'closed' });

  const style = document.createElement('style');
  style.textContent = `
    :host { all: initial; }
    * { box-sizing: border-box; font: 13px/1.4 system-ui, sans-serif; }
    .btn { position: fixed; display: none; pointer-events: auto; cursor: pointer; border: 0; border-radius: 6px;
      padding: 5px 10px; color: #fff; background: rgba(20,20,24,.85); box-shadow: 0 1px 6px rgba(0,0,0,.5); }
    .btn:hover { background: #2b6cb0; }
    .toast { position: fixed; right: 16px; bottom: 16px; max-width: 360px; display: none; pointer-events: auto;
      padding: 10px 14px; border-radius: 8px; color: #fff; background: #1f2937; box-shadow: 0 4px 16px rgba(0,0,0,.45); cursor: pointer; }
    .toast.err { background: #9b2c2c; }
    .toast b { display: block; margin-bottom: 2px; }
    .toast span { word-break: break-all; opacity: .9; }
    .dlg { position: fixed; inset: 0; display: none; pointer-events: auto; background: rgba(0,0,0,.45); align-items: center; justify-content: center; }
    .dlg.open { display: flex; }
    form { width: min(380px, 92vw); padding: 16px; border-radius: 10px; color: #e5e7eb; background: #111827; box-shadow: 0 8px 32px rgba(0,0,0,.6); }
    h2 { margin: 0 0 10px; font-size: 15px; }
    label { display: block; margin: 8px 0 2px; }
    label.chk { display: flex; gap: 8px; align-items: center; }
    input[type=text], input[type=password], input[type=number] { width: 100%; padding: 6px 8px; color: inherit; background: #1f2937; border: 1px solid #374151; border-radius: 5px; }
    .row { display: flex; justify-content: flex-end; gap: 8px; margin-top: 14px; }
    button { padding: 6px 12px; border-radius: 5px; border: 1px solid #374151; color: #e5e7eb; background: #1f2937; cursor: pointer; }
    .hk { display: flex; gap: 6px; }
    .hk input { flex: 1; min-width: 0; cursor: pointer; font-family: ui-monospace, monospace; }
    .hk input:focus, .hk input.rec { outline: 2px solid #2b6cb0; border-color: #2b6cb0; }
    .hk-msg { min-height: 1.4em; margin-top: 4px; font-size: 12px; color: #9ca3af; }
    .hk-msg.err { color: #fca5a5; }
    button.primary { background: #2b6cb0; border-color: #2b6cb0; color: #fff; }
  `;
  root.appendChild(style);

  function el(tag, props, kids) {
    const n = document.createElement(tag);
    Object.assign(n, props || {});
    for (const k of kids || []) n.appendChild(typeof k === 'string' ? document.createTextNode(k) : k);
    return n;
  }

  // -- toast
  const toast = el('div', { className: 'toast', role: 'status' });
  root.appendChild(toast);
  let toastTimer = 0;
  let toastHref = null;
  function hideToast() { toast.style.display = 'none'; toastHref = null; }
  function showToast(title, detail, opts) {
    opts = opts || {};
    toast.className = 'toast' + (opts.error ? ' err' : '');
    toast.replaceChildren(el('b', { textContent: title }), el('span', { textContent: detail || '' }));
    toast.style.display = 'block';
    toastHref = opts.href || null;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(hideToast, opts.error ? 10000 : 6000);
    if (document.hidden && typeof GM_notification === 'function') {
      GM_notification({ title: 'Hydra: ' + title, text: detail || '' });
    }
  }
  toast.addEventListener('click', () => {
    if (toastHref) window.open(toastHref, '_blank', 'noopener');
    hideToast();
  });

  // -- button over <video> (declared early: the settings dialog hides it)
  const btn = el('button', { className: 'btn', type: 'button', textContent: 'Hydra', title: 'Send this page to Hydra' });
  root.appendChild(btn);
  let current = null;
  let hideTimer = 0;
  function hideButton() { btn.style.display = 'none'; current = null; }

  // -- settings dialog
  const dlg = el('div', { className: 'dlg' });
  const fServer = el('input', { type: 'text', placeholder: 'https://hydra.example.com', autocomplete: 'off' });
  const fToken = el('input', { type: 'password', autocomplete: 'off' });
  const fButton = el('input', { type: 'checkbox' });
  const fHeight = el('input', { type: 'number', min: '0', step: '1', placeholder: '0 = best' });
  const fHotkey = el('input', { type: 'text', readOnly: true, autocomplete: 'off', placeholder: 'Click, then press the keys', id: 'hydra-hotkey', spellcheck: false });
  const bHkClear = el('button', { type: 'button', textContent: 'Clear', title: 'No hotkey' });
  const bHkReset = el('button', { type: 'button', textContent: 'Reset', title: 'Back to ' + DEFAULT_HOTKEY });
  const hkMsg = el('div', { className: 'hk-msg', role: 'status' });
  const bCancel = el('button', { type: 'button', textContent: 'Cancel' });
  const bSave = el('button', { type: 'submit', className: 'primary', textContent: 'Save' });
  const form = el('form', null, [
    el('h2', { textContent: 'Hydra settings' }),
    el('label', { textContent: 'Server URL' }), fServer,
    el('label', { textContent: 'API token' }), fToken,
    el('label', { textContent: 'Max height (px)' }), fHeight,
    el('label', { className: 'chk' }, [fButton, 'Show button over videos']),
    el('label', { textContent: 'Hotkey: send this page', htmlFor: 'hydra-hotkey' }),
    el('div', { className: 'hk' }, [fHotkey, bHkClear, bHkReset]), hkMsg,
    el('div', { className: 'row' }, [bCancel, bSave]),
  ]);
  dlg.appendChild(form);
  root.appendChild(dlg);

  // -- hotkey recorder. hotkeyDraft is the combo text ('' = off) until Save.
  let hotkeyDraft = DEFAULT_HOTKEY;
  function showHotkey(msg, isErr) {
    fHotkey.value = hotkeyDraft || 'None';
    hkMsg.textContent = msg || (hotkeyDraft ? '' : 'The hotkey is off.');
    hkMsg.className = 'hk-msg' + (isErr ? ' err' : '');
  }
  const isModifierCode = (code) => /^(Control|Alt|Shift|Meta|OS)(Left|Right)?$/.test(code);
  fHotkey.addEventListener('focus', () => { fHotkey.classList.add('rec'); hkMsg.className = 'hk-msg'; hkMsg.textContent = 'Press the keys, Backspace to clear, Esc to stop.'; });
  fHotkey.addEventListener('blur', () => { fHotkey.classList.remove('rec'); showHotkey(); });
  fHotkey.addEventListener('keydown', (e) => {
    if (e.key === 'Tab') return; // keep keyboard navigation
    e.preventDefault();
    e.stopPropagation();
    if (e.repeat || e.isComposing) return;
    const bare = !e.ctrlKey && !e.altKey && !e.shiftKey && !e.metaKey;
    if (bare && e.code === 'Escape') { fHotkey.blur(); return; }
    if (bare && (e.code === 'Backspace' || e.code === 'Delete')) { hotkeyDraft = ''; showHotkey(); return; }
    if (isModifierCode(e.code)) { // show what is held so far
      fHotkey.value = [e.ctrlKey && 'Ctrl', e.altKey && 'Alt', e.shiftKey && 'Shift', e.metaKey && 'Meta'].filter(Boolean).join('+') + '+';
      return;
    }
    const combo = comboFromEvent(e);
    const v = validateCombo(combo);
    if (!v.ok) { fHotkey.value = formatCombo(combo) || e.code; hkMsg.className = 'hk-msg err'; hkMsg.textContent = v.error; return; }
    hotkeyDraft = formatCombo(combo);
    showHotkey('Recorded ' + hotkeyDraft + '. Save to use it.');
  });
  bHkClear.addEventListener('click', () => { hotkeyDraft = ''; showHotkey(); });
  bHkReset.addEventListener('click', () => { hotkeyDraft = DEFAULT_HOTKEY; showHotkey('Back to ' + DEFAULT_HOTKEY + '. Save to use it.'); });

  function openSettings() {
    const s = loadSettings();
    fServer.value = s.server === PLACEHOLDER ? '' : s.server;
    fToken.value = s.token;
    fHeight.value = s.maxHeight || '';
    fButton.checked = s.showButton;
    hotkeyDraft = s.hotkey;
    showHotkey();
    dlg.classList.add('open');
    fServer.focus();
  }
  function closeSettings() { dlg.classList.remove('open'); }
  form.addEventListener('submit', (e) => {
    e.preventDefault();
    const server = normalizeServer(fServer.value);
    if (!server || server === PLACEHOLDER) {
      fServer.focus();
      showToast('Invalid server URL', 'Use http:// or https://', { error: true });
      return;
    }
    saveSettings({ server, token: fToken.value, showButton: fButton.checked, maxHeight: fHeight.value, hotkey: hotkeyDraft });
    hotkey = parseCombo(hotkeyDraft);
    closeSettings();
    if (!fButton.checked) hideButton();
    showToast('Settings saved', '');
  });
  bCancel.addEventListener('click', closeSettings);
  dlg.addEventListener('mousedown', (e) => { if (e.target === dlg) closeSettings(); });
  dlg.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') closeSettings();
    e.stopPropagation(); // keep site hotkeys out of the dialog
  });

  // -- sending
  let sending = false;
  async function send(video) {
    const s = loadSettings();
    if (needsSetup(s)) { openSettings(); return; }
    if (sending) return;
    sending = true;
    try {
      const page = snapshot(document, window);
      const body = buildRequest(page, s, video || null);
      showToast('Sending to Hydra...', page.href);
      const r = await request({
        method: 'POST',
        url: s.server + '/api/v1/jobs',
        headers: { 'Content-Type': 'application/json', Authorization: 'Bearer ' + s.token },
        data: JSON.stringify(body),
      });
      const res = interpret(r.status, r.text);
      if (res.ok) {
        showToast('Queued', res.job.destPath || res.job.id, { href: jobPageUrl(s.server, res.job.id) });
      } else {
        showToast('Hydra error', res.error, { error: true });
      }
    } finally {
      sending = false;
    }
  }

  // -- hover button behaviour
  function placeButton() {
    if (!current || !current.isConnected) { hideButton(); return; }
    const r = current.getBoundingClientRect();
    if (r.width < MIN_VIDEO_WIDTH || r.bottom < 0 || r.top > window.innerHeight) { btn.style.display = 'none'; return; }
    btn.style.display = 'block';
    const w = btn.offsetWidth || 60;
    btn.style.top = Math.max(4, r.top + 8) + 'px';
    btn.style.left = Math.max(4, Math.min(window.innerWidth - w - 4, r.right - w - 8)) + 'px';
  }

  function videoAt(x, y) {
    for (const v of document.querySelectorAll('video')) {
      const r = v.getBoundingClientRect();
      if (r.width >= MIN_VIDEO_WIDTH && x >= r.left && x <= r.right && y >= r.top && y <= r.bottom) return v;
    }
    return null;
  }

  let lastMove = 0;
  document.addEventListener('mousemove', (e) => {
    const now = Date.now();
    if (now - lastMove < 120) return;
    lastMove = now;
    if (!loadSettings().showButton) { if (current) hideButton(); return; }
    const v = videoAt(e.clientX, e.clientY);
    if (v) {
      clearTimeout(hideTimer);
      hideTimer = 0;
      current = v;
      placeButton();
    } else if (current && !hideTimer) {
      hideTimer = setTimeout(() => { hideTimer = 0; hideButton(); }, 600);
    }
  }, { passive: true });
  window.addEventListener('scroll', placeButton, { capture: true, passive: true });
  window.addEventListener('resize', placeButton, { passive: true });
  btn.addEventListener('mouseenter', () => { clearTimeout(hideTimer); hideTimer = 0; });
  btn.addEventListener('click', (e) => { e.preventDefault(); e.stopPropagation(); send(current); });

  // -- triggers
  GM_registerMenuCommand('Send page to Hydra', () => send(null));
  GM_registerMenuCommand('Hydra settings', openSettings);
  // Capture phase on window so the page's own handlers cannot swallow it; it
  // stops the event only when the hotkey matches. Not while the dialog is open
  // (the recorder lives there) and not while typing, unless the combo has a
  // Ctrl, Alt or Meta in it.
  window.addEventListener('keydown', (e) => {
    if (!hotkey || e.repeat || e.isComposing || dlg.classList.contains('open')) return;
    if (!matchesCombo(e, hotkey)) return;
    const target = typeof e.composedPath === 'function' ? e.composedPath()[0] : e.target;
    if (!hotkeyAllowedIn(target, hotkey)) return;
    e.preventDefault();
    e.stopPropagation();
    send(null);
  }, true);

  document.documentElement.appendChild(host);
})();

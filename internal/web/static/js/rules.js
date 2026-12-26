// The rules editor. The kit's CodeArea hook highlights the textarea and
// numbers its lines; the test panel is htmx (templates/rules/index.html).
// Here:
//   - Ctrl/Cmd+S saves, and leaving with unsaved edits asks first
//   - a "Wrap lines" switch, remembered per browser. The kit's CodeArea has no
//     wrap option, so it toggles a class that lets both the highlighted layer
//     and the textarea wrap the same way. A wrapped line is taller than one
//     row, so the line numbers are rebuilt with a block per line as tall as
//     that line, and the error band is placed from the same heights.
//   - the line a rule-file error points at is marked in the gutter and behind
//     the text, and "Go to line" selects it
//   - the example buttons insert a rule before the default rule

import { pbToast } from "../vendor/patchbay/patchbay.mjs";

const form = document.getElementById("rules-form");
const text = document.getElementById("rules-text");
const code = form?.querySelector("[data-rules-code]");
if (form && text && code) {
  const saved = text.value;
  let submitting = false;

  text.addEventListener("keydown", (e) => {
    if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "s") {
      e.preventDefault();
      form.requestSubmit();
    }
  });
  form.addEventListener("submit", () => { submitting = true; });

  // Say when the editor differs from the file.
  const state = form.querySelector("[data-rules-state]");
  const hint = state.textContent;
  text.addEventListener("input", () => {
    const clean = text.value === saved;
    state.toggleAttribute("data-dirty", !clean);
    const say = clean ? hint : "Unsaved changes. Ctrl+S or \u2318S saves.";
    if (state.textContent !== say) state.textContent = say;
  });

  // The guide stays closed once it has been closed.
  const guide = document.querySelector("[data-rules-guide]");
  const GUIDE = "hydra.rules.guide";
  try { if (localStorage.getItem(GUIDE) === "closed") guide.open = false; } catch { /* no storage */ }
  guide.addEventListener("toggle", () => {
    try { localStorage.setItem(GUIDE, guide.open ? "open" : "closed"); } catch { /* no storage */ }
  });
  addEventListener("beforeunload", (e) => {
    if (!submitting && text.value !== saved) e.preventDefault();
  });

  const edit = code.querySelector(".pb-code__edit");
  const hl = edit.querySelector(".pb-code__hl");
  const gutter = code.querySelector(".pb-code__gutter");
  const wrapBox = code.querySelector("[data-rules-wrap]");

  // The error band sits behind the text; the mirror measures wrapped lines.
  const band = document.createElement("div");
  band.className = "app-errline";
  band.hidden = true;
  band.setAttribute("aria-hidden", "true");
  edit.prepend(band);
  const mirror = document.createElement("pre");
  mirror.className = "pb-code__hl app-code-hl app-measure";
  mirror.setAttribute("aria-hidden", "true");
  edit.append(mirror);

  let errLine = Number(code.dataset.errLine) || 0;
  let rows = [];
  let lineHeight = 21;
  let padTop = 12;

  // layout rebuilds the line numbers and places the error band.
  function layout() {
    const lines = text.value.split("\n");
    const cs = getComputedStyle(hl);
    lineHeight = parseFloat(cs.lineHeight) || 21;
    padTop = parseFloat(cs.paddingTop) || 0;
    rows = lines.map(() => 1);
    if (code.classList.contains("app-code--wrap")) {
      mirror.replaceChildren(...lines.map((l) => {
        const d = document.createElement("div");
        d.textContent = l || " ";
        return d;
      }));
      rows = [...mirror.children].map((d) => Math.max(1, Math.round(d.getBoundingClientRect().height / lineHeight)));
      mirror.replaceChildren();
    }
    gutter.replaceChildren(...lines.map((_, i) => {
      const s = document.createElement("span");
      s.className = "app-ln";
      s.textContent = String(i + 1);
      if (rows[i] > 1) s.style.height = `${rows[i] * lineHeight}px`;
      if (i + 1 === errLine) s.classList.add("app-ln--err");
      return s;
    }));
    const n = errLine > 0 && errLine <= lines.length ? errLine : 0;
    band.hidden = !n;
    if (n) {
      band.style.top = `${padTop + rows.slice(0, n - 1).reduce((a, b) => a + b, 0) * lineHeight}px`;
      band.style.height = `${rows[n - 1] * lineHeight}px`;
    }
  }
  let queued = false;
  const relayout = () => {
    if (queued) return;
    queued = true;
    requestAnimationFrame(() => { queued = false; layout(); });
  };
  // The kit rewrites the numbers on every input; this runs after it.
  text.addEventListener("input", relayout);
  new ResizeObserver(relayout).observe(edit);
  document.fonts?.ready.then(relayout);

  // ---- wrap lines ----
  const KEY = "hydra.rules.wrap";
  function setWrap(on, persist) {
    code.classList.toggle("app-code--wrap", on);
    wrapBox.checked = on;
    if (persist) {
      try { localStorage.setItem(KEY, on ? "1" : "0"); } catch { /* private mode: the switch still works for this visit */ }
    }
    layout();
  }
  let want = false;
  try { want = localStorage.getItem(KEY) === "1"; } catch { /* no storage */ }
  wrapBox.addEventListener("change", () => setWrap(wrapBox.checked, true));
  // The switch is not an edit: keep it from re-running the test panel.
  wrapBox.addEventListener("input", (e) => e.stopPropagation());
  setWrap(want, false);

  // ---- where a line is ----
  function lineRange(n) {
    const lines = text.value.split("\n");
    const i = Math.min(Math.max(n, 1), lines.length) - 1;
    const start = lines.slice(0, i).reduce((a, l) => a + l.length + 1, 0);
    return { i, start, end: start + lines[i].length };
  }
  function reveal(i) {
    const top = edit.getBoundingClientRect().top + scrollY + padTop + rows.slice(0, i).reduce((a, b) => a + b, 0) * lineHeight;
    scrollTo({ top: Math.max(0, top - innerHeight / 3) });
  }
  function goTo(n) {
    const { i, start, end } = lineRange(n);
    text.focus({ preventScroll: true });
    text.setSelectionRange(start, end);
    reveal(i);
  }

  // The test panel names the line a rule-file error points at.
  form.addEventListener("htmx:afterSwap", (e) => {
    if (e.target?.id !== "rules-preview") return;
    errLine = Number(e.target.querySelector("[data-rules-error]")?.dataset.line) || 0;
    layout();
  });
  form.addEventListener("click", (e) => {
    const b = e.target.closest("[data-goto-line]");
    if (b) goTo(Number(b.dataset.gotoLine));
  });

  // ---- example rules ----
  const names = () => [...text.value.matchAll(/^\s*-\s+name:\s*['"]?([^\s'"#]+)/gm)].map((m) => m[1]);

  function insertRule(yaml) {
    let name = /name:\s*(\S+)/.exec(yaml)?.[1] ?? "rule";
    const taken = new Set(names());
    for (let n = 2; taken.has(name); n++) name = `${name.replace(/-\d+$/, "")}-${n}`;
    yaml = yaml.replace(/(name:\s*)\S+/, `$1${name}`);

    const lines = text.value.split("\n");
    let at = -1;
    let indent = "  ";
    lines.forEach((l, i) => {
      const m = /^(\s*)-\s+name:/.exec(l);
      if (m) { at = i; indent = m[1]; }
    });
    const block = yaml.split("\n").map((l) => indent + l);
    if (at >= 0) {
      // Before the default rule, and before the comments that introduce it.
      while (at > 0 && /^\s*#/.test(lines[at - 1])) at--;
      lines.splice(at, 0, ...block, "");
    } else {
      let r = lines.findIndex((l) => /^rules:\s*$/.test(l));
      if (r < 0) {
        if (lines.length && lines[lines.length - 1] !== "") lines.push("");
        lines.push("rules:");
        r = lines.length - 1;
      }
      lines.splice(r + 1, 0, ...block);
      at = r + 1;
    }
    text.value = lines.join("\n");
    text.dispatchEvent(new Event("input", { bubbles: true })); // highlight, numbers, test panel
    const start = lineRange(at + 1);
    text.focus({ preventScroll: true });
    text.setSelectionRange(start.start, lineRange(at + block.length).end);
    layout();
    reveal(at);
    return name;
  }

  form.closest("[data-rules]").addEventListener("click", (e) => {
    const b = e.target.closest("[data-rules-snippet]");
    if (!b) return;
    const name = insertRule(b.dataset.yaml);
    for (const [id, v] of [["t-url", b.dataset.sampleUrl], ["t-title", b.dataset.sampleTitle]]) {
      const f = document.getElementById(id);
      if (f && v !== undefined) {
        f.value = v;
        f.dispatchEvent(new Event("input", { bubbles: true }));
      }
    }
    pbToast({ status: "ok", title: `Added rule ${name}`, body: "It sits before the default rule and is not saved yet. The test panel now tries it." });
  });
}

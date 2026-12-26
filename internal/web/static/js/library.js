// The library page: the kit's FileBrowser (the folder's list), TreeView (the
// folders) and FilePreview (the selected file).
//
// A folder is one fetch: GET /library/folder?path= returns the pane (toolbar,
// list, count) and replaces #lib-pane, then the kit binds it. The tree loads a
// branch the first time it opens (GET /library/tree?path=). Nothing here walks
// the whole library, so a folder of thousands of files is one listing.
//
// Selection drives everything: the toolbar and the context menu enable what
// the selection allows, one file shows in the preview, and delete asks the
// server how much it will take (GET /library/tally) before it confirms.
// Rename, move and delete post to the same endpoints a plain form would, and
// the server answers with the refreshed pane.

import { pbToast, pbConfirm } from "../vendor/patchbay/patchbay.mjs";
import { init } from "./kit.js";
import { post } from "./actions.js";

const page = document.querySelector("[data-library]");
if (page) {
  const pane = page.querySelector("[data-lib-pane]");
  const tree = page.querySelector("[data-lib-tree]");
  const preview = page.querySelector("[data-lib-preview]");
  const previewDl = page.querySelector("[data-lib-preview-download]");
  const dialog = document.getElementById("move-dialog");
  const moveForm = dialog.querySelector("form");

  const files = () => pane.querySelector("[data-files]");
  const here = () => files()?.dataset.libPath ?? "";
  const selected = () => (files()?.pbSelected?.() ?? []);
  const parentOf = (p) => (p.includes("/") ? p.slice(0, p.lastIndexOf("/")) : "");
  const pageHref = (p) => (p ? `/library?path=${encodeURIComponent(p)}` : "/library");
  const pathOfHref = (href) => new URL(href, location.href).searchParams.get("path") ?? "";
  const shown = (el) => el.getClientRects().length > 0; // false under display:none

  // ---- toolbar, menu and preview follow the selection ----

  const actions = (name) => [...pane.querySelectorAll(`[data-lib-action="${name}"]`)];
  const enable = (name, on) => actions(name).forEach((b) => { if (b.tagName === "BUTTON") b.disabled = !on; });
  function setDownload(href) {
    for (const a of actions("download")) {
      if (href) {
        a.href = href;
        a.removeAttribute("aria-disabled");
        a.removeAttribute("tabindex");
        a.classList.remove("app-disabled");
      } else {
        a.href = "#";
        a.setAttribute("aria-disabled", "true");
        a.tabIndex = -1;
        a.classList.add("app-disabled");
      }
      if (a.closest("[data-lib-menu]")) a.hidden = !href; // a menu lists only what applies
    }
  }

  // The preview pane opens when one file is selected and closes otherwise.
  // Closing it with its own button keeps it closed until the selection is cleared.
  const inner = page.querySelector(".app-lib__inner");
  let dismissed = false;
  preview.addEventListener("pb:close", () => {
    dismissed = true;
    inner.dataset.preview = "off";
  });

  // A video that finishes loading fires a "resize" event, which the kit's context menu takes for the
  // window resizing and closes on. So while the menu is open, the preview waits.
  let menuHeld = false;
  function showPreview(rows) {
    if (!preview.pbShow || menuHeld) return;
    if (!rows.length) dismissed = false;
    const one = rows.length === 1 && rows[0].dataset.dir !== "true" ? rows[0] : null;
    if (!one || dismissed) {
      inner.dataset.preview = "off";
      preview.pbShow(null);
      return;
    }
    inner.dataset.preview = "on";
    if (!shown(preview)) return; // narrow screens have no preview pane: do not fetch media nobody sees
    const name = one.dataset.name;
    const ext = name.includes(".") ? name.split(".").pop().toUpperCase() : "";
    preview.pbShow({
      name,
      kind: one.dataset.pkind,
      size: one.querySelector(".pb-files__size")?.textContent,
      date: one.dataset.date,
      src: one.dataset.href,
      path: one.dataset.path,
      type: ext,
    });
    previewDl.href = one.dataset.download;
    const acts = preview.querySelector(".pb-fpreview__acts");
    if (acts) acts.hidden = false;
  }

  function onSelect(rows) {
    const one = rows.length === 1 ? rows[0] : null;
    enable("open", !!one);
    enable("move", !!one);
    enable("delete", rows.length > 0);
    setDownload(one?.dataset.download ?? "");
    showPreview(rows);
  }

  // ---- opening folders ----

  let navSeq = 0;
  async function load(p) {
    const seq = ++navSeq;
    let res;
    try {
      res = await fetch(`/library/folder${p ? `?path=${encodeURIComponent(p)}` : ""}`, { credentials: "same-origin", headers: { "HX-Request": "true" } });
    } catch {
      pbToast({ status: "down", title: "Could not reach the server" });
      return false;
    }
    if (seq !== navSeq) return false;
    if (!res.ok) {
      pbToast({ status: "down", title: "Could not open that folder", body: res.status === 404 ? "It is not there any more." : `The server answered ${res.status}.` });
      return false;
    }
    swap(await res.text());
    return true;
  }

  async function open(p, { push = true } = {}) {
    if (!(await load(p))) return;
    if (push) history.pushState({ lib: p }, "", pageHref(p));
    document.title = `${p ? p.split("/").pop() : "Library"} · ${document.title.split(" · ").pop()}`;
  }

  // swap puts a pane the server rendered in place and binds it. After a move or a delete the
  // server may have gone up a folder (the one shown was removed): its HX-Push-Url says where.
  function swap(html, res) {
    pane.innerHTML = html;
    init(pane);
    bindPane();
    onSelect([]);
    reveal(here());
    if (res && pageHref(here()) !== location.pathname + location.search) history.replaceState({ lib: here() }, "", pageHref(here()));
  }

  function openRow(row) {
    if (row.dataset.dir === "true") open(row.dataset.path);
    else window.open(row.dataset.href, "_blank", "noopener");
  }

  window.addEventListener("popstate", (e) => {
    if (e.state && typeof e.state.lib === "string") load(e.state.lib);
    else if (location.pathname === "/library") load(pathOfHref(location.href));
  });
  history.replaceState({ lib: here() }, "");

  // ---- the file pane (rebound after every swap) ----

  // The list or grid choice is kept per browser.
  const VIEW = "hydra.library.view";

  function bindPane() {
    const f = files();
    if (!f) return;
    const radios = [...f.querySelectorAll("[data-files-view] input")];
    let view = "list";
    try { view = localStorage.getItem(VIEW) === "grid" ? "grid" : "list"; } catch { /* no storage */ }
    radios.find((r) => r.value === view)?.click();
    radios.forEach((r) => r.addEventListener("change", () => {
      try { localStorage.setItem(VIEW, r.value); } catch { /* no storage */ }
    }));
    f.addEventListener("pb:select", (e) => onSelect(e.detail ?? []));
    f.addEventListener("pb:open", (e) => openRow(e.detail));
    // A right-click picks the row under the pointer, as in a file manager.
    f.addEventListener("contextmenu", (e) => {
      const row = e.target.closest(".pb-files__row");
      if (!row || row.getAttribute("aria-selected") === "true") return;
      menuHeld = true;
      row.click();
    }, true);
    f.querySelector("[data-lib-menu]")?.addEventListener("toggle", (e) => {
      if (e.newState !== "closed") return;
      menuHeld = false;
      showPreview(selected());
    });
    f.addEventListener("keydown", (e) => {
      if (e.target.closest("input, textarea, [contenteditable]")) return;
      if (e.key === "F2") { e.preventDefault(); rename(); }
      else if (e.key === "Delete") { e.preventDefault(); remove(); }
    });
  }

  pane.addEventListener("click", (e) => {
    const nav = e.target.closest("a[data-lib-nav]");
    if (nav) {
      if (e.metaKey || e.ctrlKey || e.shiftKey || e.button) return;
      e.preventDefault();
      open(pathOfHref(nav.href));
      return;
    }
    const b = e.target.closest("[data-lib-action]");
    if (!b || b.disabled || b.getAttribute("aria-disabled") === "true") return;
    const rows = selected();
    switch (b.dataset.libAction) {
      case "open": if (rows[0]) openRow(rows[0]); break;
      case "move": rename(); break;
      case "delete": remove(); break;
      default: // download is a plain link
    }
  });

  // ---- rename or move ----

  function rename() {
    const rows = selected();
    if (rows.length !== 1) return;
    const row = rows[0];
    moveForm.querySelector("[data-move-from]").value = row.dataset.path;
    moveForm.querySelector("[data-move-back]").value = here();
    const to = moveForm.querySelector("input[name=to]");
    to.value = row.dataset.path;
    dialog.showModal();
    to.focus();
    // Select the name, so typing renames in place and keeps the folder.
    const name = row.dataset.name ?? "";
    to.setSelectionRange(to.value.length - name.length, to.value.length);
  }

  moveForm.addEventListener("submit", async (e) => {
    if (e.submitter?.formMethod === "dialog") return; // Cancel and the close button end the dialog, nothing more
    e.preventDefault();
    const body = new URLSearchParams({
      from: moveForm.querySelector("[data-move-from]").value,
      to: moveForm.querySelector("input[name=to]").value,
      back: moveForm.querySelector("[data-move-back]").value,
    });
    const submit = moveForm.querySelector("[type=submit]");
    submit.disabled = true;
    const res = await post("/library/move", { body });
    submit.disabled = false;
    if (!res) return; // the toast says why; the dialog stays for another try
    dialog.close();
    swap(await res.text(), res);
    reloadBranch(parentOf(body.get("to")));
    reloadBranch(here());
  });

  // ---- delete ----

  async function remove() {
    const rows = selected();
    if (!rows.length) return;
    const q = new URLSearchParams();
    rows.forEach((r) => q.append("path", r.dataset.path));
    let t;
    try {
      const res = await fetch(`/library/tally?${q}`, { credentials: "same-origin" });
      t = await res.json();
      if (!res.ok) {
        pbToast({ status: "down", title: "Could not count what is selected", body: t.error });
        return;
      }
    } catch {
      pbToast({ status: "down", title: "Could not reach the server" });
      return;
    }
    if (t.busy) {
      pbToast({ status: "warn", title: "A download is still writing there", body: "Cancel it or wait for it to finish, then delete the folder." });
      return;
    }
    const folders = rows.filter((r) => r.dataset.dir === "true");
    const noun = (n, one, many) => `${n} ${n === 1 ? one : many}`;
    const what = [noun(t.files, "file", "files")];
    if (t.dirs) what.push(noun(t.dirs, "folder", "folders"));
    const names = rows.slice(0, 3).map((r) => r.dataset.name).join(", ") + (rows.length > 3 ? `, and ${rows.length - 3} more` : "");
    const ok = await pbConfirm({
      title: rows.length === 1 ? `Delete ${rows[0].dataset.name}?` : `Delete ${rows.length} items?`,
      body: `${names}: this permanently deletes ${what.join(" and ")} (${t.size}).${folders.length ? " Folders go with everything in them." : ""} It cannot be undone.`,
      confirm: "Delete",
      danger: true,
      typeToConfirm: folders.length && t.files > 0 ? "delete" : undefined,
    });
    if (!ok) return;
    const body = new URLSearchParams({ back: here(), recursive: "1" });
    rows.forEach((r) => body.append("path", r.dataset.path));
    const res = await post("/library/delete", { body });
    if (!res) return;
    swap(await res.text(), res);
    reloadBranch(here());
  }

  // ---- the folder tree ----

  const rootItem = tree.querySelector(':scope > [role=treeitem]');
  const items = (li) => [...li.querySelectorAll(":scope > ul > [role=treeitem]")];
  const find = (p) => [...tree.querySelectorAll("[role=treeitem]")].find((li) => li.dataset.path === p);

  // loadBranch fills a branch the first time it opens.
  async function loadBranch(li) {
    if (!li.hasAttribute("data-lazy")) return;
    li.setAttribute("aria-busy", "true");
    try {
      const res = await fetch(`/library/tree${li.dataset.path ? `?path=${encodeURIComponent(li.dataset.path)}` : ""}`, { credentials: "same-origin", headers: { "HX-Request": "true" } });
      if (!res.ok) throw new Error(String(res.status));
      const ul = li.querySelector(":scope > ul");
      ul.innerHTML = await res.text();
      ul.querySelectorAll("[role=treeitem]").forEach((n) => { n.tabIndex = -1; });
      li.removeAttribute("data-lazy");
      if (!ul.children.length) li.removeAttribute("aria-expanded"); // nothing below: a leaf
    } catch {
      pbToast({ status: "down", title: "Could not list that folder" });
      li.setAttribute("aria-expanded", "false");
    } finally {
      li.removeAttribute("aria-busy");
    }
  }

  // reloadBranch forgets what a branch holds and loads it again (after a move or a delete).
  async function reloadBranch(p) {
    const li = find(p);
    if (!li || li.hasAttribute("data-lazy")) return;
    const wasOpen = li.getAttribute("aria-expanded") === "true";
    li.setAttribute("data-lazy", "");
    li.querySelector(":scope > ul").replaceChildren();
    li.setAttribute("aria-expanded", String(wasOpen));
    if (wasOpen) await loadBranch(li);
  }

  let revealSeq = 0;
  // reveal opens the branches down to p and marks it selected.
  async function reveal(p) {
    if (!rootItem || !shown(tree)) return;
    const seq = ++revealSeq;
    let li = rootItem;
    let acc = "";
    for (const seg of p ? p.split("/") : []) {
      await loadBranch(li);
      if (seq !== revealSeq) return;
      li.setAttribute("aria-expanded", "true");
      acc = acc ? `${acc}/${seg}` : seg;
      li = items(li).find((n) => n.dataset.path === acc);
      if (!li) return;
    }
    tree.querySelectorAll('[aria-selected="true"]').forEach((n) => n.setAttribute("aria-selected", "false"));
    li.setAttribute("aria-selected", "true");
    await loadBranch(li);
    if (seq === revealSeq && li.hasAttribute("aria-expanded")) li.setAttribute("aria-expanded", "true");
  }

  tree.addEventListener("pb:expand", (e) => loadBranch(e.detail));
  tree.addEventListener("pb:select", (e) => {
    const p = e.detail.dataset.path ?? "";
    if (p !== here()) open(p);
  });

  // ---- start ----

  bindPane();
  onSelect([]);
}

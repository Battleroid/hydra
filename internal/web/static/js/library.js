// The library page: the kit FileBrowser selects rows; the toolbar acts on the
// selection. Rows are links too, so opening a folder or a file works without
// script. Move and delete post ordinary forms (the server redirects back).

import { pbConfirm } from "../vendor/patchbay/patchbay.mjs";

const root = document.querySelector("[data-files]");
if (root) {
  const btn = (name) => root.querySelector(`[data-lib-action="${name}"]`);
  const move = btn("move"), download = btn("download"), del = btn("delete");
  let rows = [];

  const setDownload = (href) => {
    if (href) {
      download.href = href;
      download.removeAttribute("aria-disabled");
      download.removeAttribute("tabindex");
      download.classList.remove("app-disabled");
    } else {
      download.href = "#";
      download.setAttribute("aria-disabled", "true");
      download.tabIndex = -1;
      download.classList.add("app-disabled");
    }
  };

  root.addEventListener("select", (e) => {
    rows = (e.detail ?? []).filter((r) => !r.hasAttribute("data-up"));
    move.disabled = rows.length !== 1;
    del.disabled = rows.length === 0;
    setDownload(rows.length === 1 ? rows[0].dataset.download : "");
  });

  root.addEventListener("open", (e) => {
    const href = e.detail?.dataset?.href;
    if (href) location.assign(href);
  });

  move.addEventListener("click", () => {
    if (rows.length !== 1) return;
    const dialog = document.getElementById("move-dialog");
    dialog.querySelector("[data-move-from]").value = rows[0].dataset.path;
    const to = dialog.querySelector("input[name=to]");
    to.value = rows[0].dataset.path;
    dialog.showModal();
    to.focus();
    // Select the file name, so typing replaces it and keeps the folder.
    const name = rows[0].dataset.name ?? "";
    to.setSelectionRange(to.value.length - name.length, to.value.length);
  });

  del.addEventListener("click", async () => {
    if (!rows.length) return;
    const folders = rows.filter((r) => r.dataset.dir === "true").length;
    const names = rows.slice(0, 3).map((r) => r.dataset.name).join(", ") + (rows.length > 3 ? `, and ${rows.length - 3} more` : "");
    const ok = await pbConfirm({
      title: rows.length === 1 ? `Delete ${rows[0].dataset.name}?` : `Delete ${rows.length} items?`,
      body: `${names}. ${folders ? "Folders are deleted with everything in them. " : ""}This cannot be undone.`,
      confirm: "Delete",
      danger: true,
      typeToConfirm: folders ? "delete" : undefined,
    });
    if (!ok) return;
    const f = document.getElementById("delete-form");
    const holder = f.querySelector("[data-delete-paths]");
    holder.replaceChildren();
    for (const r of rows) {
      const i = document.createElement("input");
      i.type = "hidden";
      i.name = "path";
      i.value = r.dataset.path;
      holder.append(i);
    }
    f.requestSubmit();
  });
}

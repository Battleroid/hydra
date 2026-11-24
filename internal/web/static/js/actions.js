// Job actions: any button with data-job-action (retry, pause, resume, cancel,
// hide, unhide, delete, delete-file) in a queue row or the detail header.
// Buttons with data-confirm-title ask first. The server answers with the
// row's new HTML, the detail page's parts, or nothing when the row is gone.

import { pbToast, pbConfirm } from "../vendor/patchbay/patchbay.mjs";
import { init, csrfToken } from "./kit.js";

// post sends a same-origin POST the way htmx would, and returns the response,
// or null when it was handled here (a redirect, a toast, a failure).
export async function post(url, { body, parts = false } = {}) {
  const headers = { "X-CSRF-Token": csrfToken(), "HX-Request": "true" };
  if (parts) headers["HX-Target"] = "job-parts";
  if (body) headers["Content-Type"] = "application/x-www-form-urlencoded";
  let res;
  try {
    res = await fetch(url, { method: "POST", credentials: "same-origin", headers, body });
  } catch {
    pbToast({ status: "down", title: "Could not reach the server" });
    return null;
  }
  const redirect = res.headers.get("HX-Redirect");
  if (redirect) {
    location.assign(redirect);
    return null;
  }
  const trig = res.headers.get("HX-Trigger");
  if (trig) {
    try {
      const t = JSON.parse(trig)["hydra:toast"];
      if (t) pbToast(t);
    } catch { /* not ours */ }
  }
  if (!res.ok) {
    pbToast({ status: "down", title: "That did not work", body: `The server answered ${res.status}.` });
    return null;
  }
  return res.headers.get("HX-Reswap") === "none" ? null : res;
}

// ask shows the confirm dialog a button describes with data-confirm-*.
export async function ask(b) {
  if (!b.dataset.confirmTitle) return true;
  return pbConfirm({
    title: b.dataset.confirmTitle,
    body: b.dataset.confirmBody,
    confirm: b.dataset.confirmLabel,
    typeToConfirm: b.dataset.confirmText,
    danger: b.hasAttribute("data-confirm-danger"),
  });
}

// swapRow replaces a table row with the server's new one, keeping its checkbox.
export function swapRow(row, html) {
  if (!html.trim()) {
    row.remove();
    document.dispatchEvent(new CustomEvent("hydra:rowswap"));
    return null;
  }
  const tpl = document.createElement("template");
  tpl.innerHTML = html.trim();
  const next = tpl.content.firstElementChild;
  if (!next) return null;
  const was = row.querySelector("[data-check]")?.checked;
  row.replaceWith(next);
  const box = next.querySelector("[data-check]");
  if (box && was) box.checked = true;
  init(next);
  document.dispatchEvent(new CustomEvent("hydra:rowswap"));
  return next;
}

document.addEventListener("click", async (e) => {
  const b = e.target.closest?.("[data-job-action]");
  if (!b || b.disabled) return;
  e.preventDefault();
  if (!(await ask(b))) return;
  const row = b.closest("tr[data-id]");
  const id = row?.dataset.id ?? document.querySelector("[data-job]")?.dataset.id;
  if (!id) return;
  const hidden = new URLSearchParams(location.search).get("hidden") === "1" ? "?hidden=1" : "";
  const parts = b.hasAttribute("data-parts");
  b.disabled = true;
  const res = await post(`/jobs/${encodeURIComponent(id)}/${encodeURIComponent(b.dataset.jobAction)}${hidden}`, { parts });
  b.disabled = false;
  if (!res) return;
  const html = await res.text();
  if (parts) {
    const box = document.getElementById("job-parts");
    if (box) {
      box.innerHTML = html;
      init(box);
      document.dispatchEvent(new CustomEvent("hydra:partsswap"));
    }
  } else if (row) {
    swapRow(row, html);
  }
});

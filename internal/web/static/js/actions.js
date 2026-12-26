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

// focusIn says which control of a row has the focus, so a new copy of the row
// can take it over ("" when none has).
export function focusIn(row) {
  const el = document.activeElement;
  if (!el || !row?.contains(el)) return "";
  if (el.matches("[data-check]")) return "[data-check]";
  if (el.matches("[data-job-action]") && !el.closest("[popover]")) return `[data-job-action="${el.dataset.jobAction}"]`;
  if (el.matches("a.pb-table__name")) return "a.pb-table__name";
  return "[popovertarget]";
}

// refocus puts the focus on that control, or on the row's menu button when the
// new row has no such control (Pause became Resume).
export function refocus(row, sel) {
  if (sel) (row?.querySelector(sel) ?? row?.querySelector("[popovertarget]"))?.focus({ preventScroll: true });
}

// swapRow replaces a table row with the server's new one, keeping its checkbox
// and the focus. focus names the control to focus when the row lost it (the
// button that was pressed is disabled while its action runs).
export function swapRow(row, html, focus = focusIn(row)) {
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
  refocus(next, focus);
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
  const focus = b.closest("[popover]") ? "[popovertarget]" : `[data-job-action="${b.dataset.jobAction}"]`;
  const near = row?.nextElementSibling ?? row?.previousElementSibling;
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
    // A live update may have replaced the row while the action ran.
    const now = row.isConnected ? row : [...document.querySelectorAll("tr[data-id]")].find((r) => r.dataset.id === id);
    const lost = document.activeElement === document.body || now?.contains(document.activeElement);
    if (now) swapRow(now, html, lost ? focus : "");
    // The row went (deleted, or hidden from this view): carry on from its neighbor.
    if (lost && !html.trim()) refocus(near, "a.pb-table__name");
  }
});

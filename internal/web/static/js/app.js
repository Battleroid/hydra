// Behaviour for every page, loaded as an ES module. The kit's behaviours are
// bound by kit.js; what is here is hydra's own: CSRF for htmx and forms,
// flash toasts, confirm buttons and dialogs. Templates carry no inline
// handlers; everything is wired by attribute.

import { pbToast, pbConfirm } from "../vendor/patchbay/patchbay.mjs";
import { init, csrfToken } from "./kit.js";

init(document);
document.addEventListener("htmx:load", (e) => init(e.detail?.elt ?? e.target));

// htmx sends the CSRF token as a header on every request.
document.addEventListener("htmx:configRequest", (e) => {
  e.detail.headers["X-CSRF-Token"] = csrfToken();
});
// Forms that post without htmx carry it as a field: the page's own forms
// have one already; this adds it to forms the partials render.
document.addEventListener("submit", (e) => {
  const f = e.target;
  if (!(f instanceof HTMLFormElement) || (f.method || "").toLowerCase() !== "post") return;
  if (f.querySelector('input[name="_csrf"]')) return;
  const i = document.createElement("input");
  i.type = "hidden";
  i.name = "_csrf";
  i.value = csrfToken();
  f.append(i);
}, true);

// Flash messages from the server ({{template "pb.flash"}}) show as toasts.
document.querySelectorAll("[data-toast]").forEach((el) => {
  pbToast({ status: el.dataset.toast, title: el.dataset.title, body: el.dataset.body });
  el.remove();
});

// A server response can ask for a toast with HX-Trigger: {"hydra:toast": {...}}.
document.addEventListener("hydra:toast", (e) => pbToast(e.detail ?? {}));
document.addEventListener("htmx:responseError", (e) => {
  if (e.detail?.xhr?.status === 401) return; // HX-Redirect takes the page to the login
  pbToast({ status: "down", title: "That did not work", body: `The server answered ${e.detail?.xhr?.status ?? "with an error"}.` });
});
document.addEventListener("htmx:sendError", () => pbToast({ status: "down", title: "Could not reach the server" }));

const on = (root, sel, type, fn) =>
  root.addEventListener(type, (e) => {
    const el = e.target.closest?.(sel);
    if (el && root.contains(el)) fn(e, el);
  });

// Dialogs: [data-dialog-open=id] opens a <dialog>, [data-dialog-close] closes the one it is in.
on(document, "[data-dialog-open]", "click", (_e, b) => document.getElementById(b.dataset.dialogOpen)?.showModal());

on(document, "[data-dialog-close]", "click", (_e, b) => b.closest("dialog")?.close());

// Shared confirm ({{template "confirm"}}): a submit button with
// data-confirm-title asks first (the kit's pbConfirm), then submits its form
// as itself. Buttons that run a job action ask for themselves (actions.js).
on(document, "button[data-confirm-title]:not([data-job-action]):not([data-bulk])", "click", async (e, b) => {
  e.preventDefault();
  const ok = await pbConfirm({
    title: b.dataset.confirmTitle,
    body: b.dataset.confirmBody,
    confirm: b.dataset.confirmLabel,
    typeToConfirm: b.dataset.confirmText,
    danger: b.hasAttribute("data-confirm-danger") || b.matches(".pb-btn--danger, .pb-menu__item--danger"),
  });
  if (ok && b.form) b.form.requestSubmit(b);
});

// Confirm buttons come disabled (nothing irreversible is sent unconfirmed
// without script); enable them now the handler above is wired.
function enableConfirms(root) {
  const list = [...root.querySelectorAll("button[data-confirm-enable]")];
  if (root instanceof Element && root.matches("button[data-confirm-enable]")) list.push(root);
  for (const b of list) {
    b.disabled = false;
    b.removeAttribute("data-confirm-enable");
  }
}
enableConfirms(document);
document.addEventListener("htmx:load", (e) => enableConfirms(e.detail?.elt ?? e.target));

// Menus: choosing an item closes the popover.
on(document, ".pb-menu [role=menuitem]", "click", (_e, item) => {
  const menu = item.closest("[popover]");
  if (menu?.matches(":popover-open")) menu.hidePopover();
});

// The kit's behaviours (vendor/patchbay/patchbay.mjs) for every page, bound
// with the hooks hydra leaves out. app.js runs init(document) on load and
// init(el) on htmx:load; scripts that add markup call init(el) too. pbInit
// binds each element once, so a second call on the same markup does nothing.

import pbInit from "../vendor/patchbay/patchbay.mjs";

// Hooks hydra does not take from the kit:
//   table   the queue sorts and pages on the server
//   inbox   there is no notification inbox
export const SKIP = ["table", "inbox"];

// init binds the kit hooks under root.
export function init(root = document) {
  pbInit(root, { skip: SKIP });
}

// csrfToken is the page token every state-changing request must carry. It lives
// here, not in app.js: the page loads app.js with a ?v= hash, so importing it
// from another module would run it a second time.
export const csrfToken = () => document.querySelector('meta[name="csrf-token"]')?.content ?? "";

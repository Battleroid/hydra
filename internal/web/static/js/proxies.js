// The Proxies page. Everything works without this file: the filter is a GET
// form, the actions are POST forms. Here: the state select applies at once,
// typing in the filter box narrows the rows already on the page (Enter asks
// the server, which filters every page), the sort select applies at once (and
// drops a carried direction, so the new order starts in its natural one), and
// the paste box counts its lines.

const form = document.getElementById("proxies-filter");
const rows = () => [...document.querySelectorAll("tr[data-proxy]")];

if (form) {
  // before the autosubmit below, which sends the form
  form.querySelector("[data-proxies-sort]")?.addEventListener("change", () =>
    form.querySelector("[data-proxies-dir]")?.remove());

  form.querySelectorAll("[data-proxies-autosubmit]").forEach((el) =>
    el.addEventListener("change", () => form.requestSubmit()));

  const q = form.querySelector("[data-proxies-q]");
  q?.addEventListener("input", () => {
    const needle = q.value.trim().toLowerCase();
    for (const tr of rows()) tr.hidden = needle !== "" && !tr.textContent.toLowerCase().includes(needle);
  });
}

const paste = document.querySelector("[data-proxies-paste]");
const count = document.querySelector("[data-proxies-paste-count]");
if (paste && count) {
  const idle = count.textContent;
  paste.addEventListener("input", () => {
    const n = paste.value.split("\n").map((l) => l.trim()).filter((l) => l && !l.startsWith("#")).length;
    count.textContent = n ? `${n} ${n === 1 ? "line" : "lines"} to add` : idle;
  });
}

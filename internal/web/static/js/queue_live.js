// Whether a live job update may be swapped into the table in place, or the
// table has to be fetched again. Pure, so node can test it (test/js).
//
// A row swap keeps the row where it is. That is only right while the job could
// not have changed its place or its membership: when the table is ordered by
// something that is fixed once the job exists (when it was added, its host), and
// every filter is on something fixed too. Anything else (status, size, title,
// destination and last change all move; status, size, kind, rule and the words
// of the title and destination move a job in or out of a filter) asks for a
// refresh, which the page debounces.

// What a job never changes after it is added, by sort key and by filter key.
const FIXED_SORTS = new Set(["added", "host"]);
const FIXED_FILTERS = new Set(["host", "added"]);
// Every key the query box knows; others are ignored by the server (it shows a hint).
const KNOWN_FILTERS = new Set(["status", "host", "rule", "kind", "added", "size"]);

// splitTerms splits a query on whitespace outside "quotes", like the server.
export function splitTerms(q) {
  const out = [];
  let cur = "";
  let inQuote = false;
  let has = false;
  for (const ch of q ?? "") {
    if (ch === '"') {
      inQuote = !inQuote;
      has = true;
      cur += ch;
    } else if (/\s/.test(ch) && !inQuote) {
      if (has) out.push(cur);
      cur = "";
      has = false;
    } else {
      has = true;
      cur += ch;
    }
  }
  if (has) out.push(cur);
  return out;
}

// filterKinds says what a query filters on: the keys it uses, and whether it has free text.
export function filterKinds(q) {
  const keys = new Set();
  let text = false;
  for (const term of splitTerms(q)) {
    const m = /^-?([A-Za-z][\w.-]*)([:<>])(.*)$/.exec(term);
    if (!m) {
      text = text || term.replace(/^-/, "").replaceAll('"', "") !== "";
      continue;
    }
    const key = m[1].toLowerCase();
    if (KNOWN_FILTERS.has(key) && (m[2] === ":" || key === "size" || key === "added")) keys.add(key);
    else if (m[2] === ":" && m[3].startsWith("//")) text = true; // a URL
    else if (m[2] !== ":" && !KNOWN_FILTERS.has(key)) text = true; // a>b
    // else an unknown key: the server ignores it
  }
  return { keys, text };
}

// sortKey is the column the page is ordered by, as the server reads ?sort=.
export function sortKey(search) {
  const s = new URLSearchParams(search).get("sort");
  return ["title", "host", "status", "size", "dest", "added", "updated"].includes(s) ? s : "added";
}

// mustRefresh decides for one job update: true to fetch the table again, false
// to swap just that row. search is location.search; rowShown says whether the
// job is a row on this page.
export function mustRefresh(search, rowShown) {
  if (!rowShown) return true; // a new job, or one that moved onto this page
  if (!FIXED_SORTS.has(sortKey(search))) return true;
  const { keys, text } = filterKinds(new URLSearchParams(search).get("q") ?? "");
  if (text) return true;
  for (const k of keys) if (!FIXED_FILTERS.has(k)) return true;
  return false;
}

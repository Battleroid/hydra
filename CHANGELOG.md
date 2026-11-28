# Changelog

## [0.3.1](https://github.com/Battleroid/hydra/compare/v0.3.0...v0.3.1) (2026-11-28)


### Features

* Renamed to hydra: module `github.com/Battleroid/hydra`, image `ghcr.io/battleroid/hydra`.
* **proxies:** reload one free list, or all of them, on demand (Proxies › Lists and `POST /api/v1/proxies/sources:reload`); raising the pool's maximum size reloads every list by itself.

### Bug fixes

* **proxies:** a proxy banned for TLS interception is never evicted to make room, so a list fetch can't add it back as new.

## [0.3.0](https://github.com/Battleroid/hydra/compare/v0.2.0...v0.3.0) (2026-11-24)


### Features

* **settings:** live settings saved in SQLite (saved > env > default): jobs at once, jobs per site, segments per job, a bandwidth cap, and the proxy pool's switch and knobs, applied without a restart.
* **proxies:** `direct: never | fallback | mix`: continue over the direct connection when proxies fail, or use it as one more slot beside them; `HYDRA_POOL=off` removes the pool.
* **jobs:** a live piece map on the job page, with each carrier's share.
* **queue:** sortable columns and filter keys (`rule:`, `kind:`, `added:`, `size:`, negation, quoted phrases).
* **userscript:** a configurable hotkey.
* **proxies:** a readable Proxies page (tabs, fewer columns, details per row).

### Bug fixes

* **proxies:** a TLS ban survives late piece successes and "check all"; only a re-check by name lifts it.

## [0.2.0](https://github.com/Battleroid/hydra/compare/v0.1.0...v0.2.0) (2026-11-24)


### Features

* **proxies:** a free-proxy pool from list URLs, a pasted list and `/config/proxies.txt`, health-checked and scored on real downloads; rules opt in with `pool: single | spread`, and spread splits a file's ranges or segments across proxies.
* **library:** the Patchbay FileBrowser, and deleting folders with their contents.
* **rules:** guidance, a reference of keys, variables and functions, insertable examples, and a line-wrap toggle.

### Bug fixes

* **proxies:** TLS-intercepting proxies are banned; a part keeps trying other proxies; retries resume finished parts and segments.
* **deploy:** an exec tmpfs for yt-dlp, and no live proxy line in the example rules.

## 0.1.0 (2026-11-24)


### Features

* The Go rewrite: an extraction chain (client hints, page, site resolvers, HTML, headless browser, yt-dlp) that validates every candidate; HLS/DASH/direct downloads muxed with ffmpeg; a rule router with a sandboxed library; a Patchbay UI; a Violentmonkey userscript; and a compose stack behind Caddy.

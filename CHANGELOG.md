# Changelog

## [0.3.3](https://github.com/Battleroid/hydra/compare/v0.3.2...v0.3.3) (2026-12-26)


### Bug fixes

* **web:** update Patchbay and fix dialog, queue and phone problems ([#14](https://github.com/Battleroid/hydra/issues/14)) ([2a1c3aa](https://github.com/Battleroid/hydra/commit/2a1c3aad3c1f7e66dd102776b9005df33c9f85c5))

## [0.3.2](https://github.com/Battleroid/hydra/compare/v0.3.1...v0.3.2) (2026-12-26)


### Dependencies

* **deps:** bump alpine from 3.24.4 to 3.25.0 in the docker-minor-patch group ([#5](https://github.com/Battleroid/hydra/issues/5)) ([d5c1515](https://github.com/Battleroid/hydra/commit/d5c1515dd5806b25a77930f11a1a37ed204fae07))
* **deps:** bump chromedp/headless-shell from 159.0.8154.13 to 159.0.8154.34 in /deploy ([#4](https://github.com/Battleroid/hydra/issues/4)) ([1836d3a](https://github.com/Battleroid/hydra/commit/1836d3a8ea43a7b09a8dd643454342854689fea5))
* **deps:** bump chromedp/headless-shell from 159.0.8154.34 to 160.0.8195.19 in /deploy ([#12](https://github.com/Battleroid/hydra/issues/12)) ([0e199bf](https://github.com/Battleroid/hydra/commit/0e199bf4ce08f1119e77a9de60c0d7cc3815f471))
* **deps:** bump golang from 1.27.4-alpine3.24 to 1.27.5-alpine3.24 in /docker in the docker-minor-patch group ([#8](https://github.com/Battleroid/hydra/issues/8)) ([311e7b0](https://github.com/Battleroid/hydra/commit/311e7b0df6f4adf223ab5d740ccadacf69ee7e71))
* **deps:** bump the docker-minor-patch group across 1 directory with 2 updates ([#13](https://github.com/Battleroid/hydra/issues/13)) ([7a4fdc4](https://github.com/Battleroid/hydra/commit/7a4fdc44f133ee26ef9d6d7ea073bfab6aa8f93c))
* **deps:** bump the go-minor-patch group across 1 directory with 4 updates ([#6](https://github.com/Battleroid/hydra/issues/6)) ([43d368f](https://github.com/Battleroid/hydra/commit/43d368ff3047771f71106d06293869fe1ca37ecf))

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

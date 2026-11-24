# Vendored browser files

| Path | Package | Version | Source | Integrity |
|---|---|---|---|---|
| `patchbay/` | Patchbay design kit: `patchbay.css`, `patchbay.mjs` (ES module; `pbInit` and the kit behaviours, loaded by `js/kit.js`), `pb-theme-boot.js` (blocking theme boot in `<head>`), `tokens.json`, `fonts/` (SIL OFL 1.1, `fonts/OFL.txt`), `LICENSE` (MIT). Icons are data URIs inside the CSS. | `main`, commit `7d59475ede30f7e1b20754f75e1724a29b48aec6` | https://github.com/Battleroid/patchbay-ui-kit | per file below, checked by `TestVendoredFileHashes` |
| `htmx/htmx.min.js`, `htmx/LICENSE` | htmx.org | 2.0.11 | https://registry.npmjs.org/htmx.org/-/htmx.org-2.0.11.tgz (the same file snap-share vendors) | per file below |

## Patchbay files

Copied byte for byte from the commit above (`git archive 7d59475 patchbay.css patchbay.mjs pb-theme-boot.js tokens.json LICENSE fonts`). Update a file and its line here together.

| File | sha256 |
|---|---|
| `htmx/LICENSE` | `d3d2456f76414f2456104660ebd65aff1c04cd7966b942bdabd63f3cdb316a38` |
| `htmx/htmx.min.js` | `d6fdc75f204e6bdefa99b69bf1e6d4ac69b8a364f77929f45c13476b4000f717` |
| `patchbay/LICENSE` | `82cf35057df8e0d5cf86be124cd2db163ca4613a5b1a4c6cbf603e2d5b6add3b` |
| `patchbay/fonts/OFL.txt` | `55d463b463e4673f2255163d4d123055285dc0209af3564185f18dcbe0316e5e` |
| `patchbay/fonts/ObelMono-Italic-VF.woff2` | `a59638d917e31e3a7a1a5ea07937142911a7bdb8900fd86a78ab956a16212476` |
| `patchbay/fonts/ObelMono-VF.woff2` | `d1fd3dfb55420d2d39414ea4a9757e427718910009131527eedf911ae702fb0f` |
| `patchbay/fonts/SourceSerif4-Italic-Variable.woff2` | `96e6393209728ab93c334ae739af8a040cd2006c82e8614d6465a8084db88f89` |
| `patchbay/fonts/SourceSerif4-Variable.woff2` | `f2ea9c12d2fe9bd3a9589b02ad2c0909da88f30938c91adc838c4f4098f9f9e0` |
| `patchbay/patchbay.css` | `62363fb8a01c70a23b247ef9ce22d9f0f2b4ef7c426f7cfdda94fb8c489ee777` |
| `patchbay/patchbay.mjs` | `7667d5c9e9d9b0858ce1042b00cbe4255d237a634394c740e518a70349bed9c9` |
| `patchbay/pb-theme-boot.js` | `83521b2a6af88ff92fcefc07296804f24ba34a9ee767708e88697b30de8b5f9e` |
| `patchbay/tokens.json` | `11caecf912b37c297243adc5cd74cb56fb61836a3396c5e127e116d08cc596aa` |

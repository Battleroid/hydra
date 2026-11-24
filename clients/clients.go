// Package clients embeds the browser-side clients the server hands out.
package clients

import _ "embed"

// Userscript is the Violentmonkey/Tampermonkey script, with {{SERVER_URL}}
// placeholders the server replaces with its public URL.
//
//go:embed userscript/hydra.user.js
var Userscript []byte

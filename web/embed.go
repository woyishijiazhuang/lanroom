package web

import "embed"

// FS holds the complete browser UI: no framework, no external assets, fully offline.
//
//go:embed index.html app.css app.js
var FS embed.FS

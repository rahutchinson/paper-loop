// Package paperloop embeds files from the repo root; the program is cmd/paperloop.
package paperloop

import _ "embed"

// ExampleConfig is shown as help text on the settings site.
//
//go:embed paperloop.example.toml
var ExampleConfig []byte

// RenderScript lets a lone binary (go install) run without scripts/ beside it.
//
//go:embed scripts/render_rm.py
var RenderScript []byte

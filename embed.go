// Package paperloop holds files embedded into the binary from the repo
// root. The program itself is cmd/paperloop.
package paperloop

import _ "embed"

// ExampleConfig is paperloop.example.toml: every key with its default and
// documentation (the settings site shows it as help text).
//
//go:embed paperloop.example.toml
var ExampleConfig []byte

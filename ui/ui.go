// Package ui holds the web UI's files, built into the binary.
package ui

import "embed"

//go:embed templates/index.html
var Templates embed.FS

//go:embed static
var Static embed.FS

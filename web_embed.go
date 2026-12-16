//go:build embed_frontend

// file: web_embed.go
// guid: 4d5e6f7a-8b9c-0d1e-2f3a-4b5c6d7e8f9a

package main

import (
	"embed"

	"github.com/falkcorp/mediacore/ui"
)

//go:embed web/dist
var WebFS embed.FS

// UIBundle is the embedded web UI (07 §7.6.3): the kernel's ui.Handler
// serves it as the "/" owner. It panics on a bundle without the mediacore
// vite preset's metas, which the build would have to have dropped.
func UIBundle() ui.Bundle { return ui.MustFromFS(WebFS, "web/dist") }

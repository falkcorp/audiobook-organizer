//go:build !embed_frontend

// file: web_nonembed.go
// guid: 5e6f7a8b-9c0d-1e2f-3a4b-5c6d7e8f9a0b

package main

import "github.com/falkcorp/mediacore/ui"

// UIBundle is the zero Bundle in a build without the embedded frontend: the
// kernel then answers "/" with core's placeholder page.
func UIBundle() ui.Bundle { return ui.Bundle{} }

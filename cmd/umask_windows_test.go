// file: cmd/umask_windows_test.go
// version: 0.1.0
// guid: 8a155299-fab8-40dd-8a2d-65a76e5cfe1c
// last-edited: 2026-11-29

package cmd

import "testing"

// keepProcessUmask is a no-op on Windows, where setUmask is one too.
func keepProcessUmask(t *testing.T) { t.Helper() }

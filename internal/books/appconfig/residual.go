// file: internal/books/appconfig/residual.go
// guid: c8d3a1f6-5e72-4b09-9a4d-0f1b6e7c2d85

package appconfig

import "github.com/falkcorp/audiobook-organizer/internal/config"

// Option configures New.
type Option func(*Engine)

// WithBase gives the Engine the Config the rows start from: the value of every
// field no row stores (class x, and the never-stored database path). Without it
// they stay zero.
func WithBase(f func() config.Config) Option { return func(e *Engine) { e.base = f } }

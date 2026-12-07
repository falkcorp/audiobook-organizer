// file: internal/plugins/acoustid/register.go
// version: 1.3.3
// guid: 26480480-20ca-4dd1-88e0-4a747df80a96
// last-edited: 2026-12-06

// Service registry registration for the acoustid UOS plugin (W5/W7).
//
// Mirrors the dedup plugin's registration shape — needs the dedup engine
// + embedding store. Build returns nil when deps are unavailable.
// PostInit self-registers the plugin's op-defs.

package acoustid

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/serviceregistry"
)

// ServiceDefs returns this package's service definitions for the composition
// root's one explicit list (06 §6.11.1 step 3).
func ServiceDefs() []serviceregistry.ServiceDef {
	return []serviceregistry.ServiceDef{
		{
			Name:   "acoustidplugin",
			Needs:  []string{serviceregistry.KeyStore, serviceregistry.KeyDedup, serviceregistry.KeyEmbeddingStore},
			Groups: []string{"plugins"},
			Build: func(c *serviceregistry.Container) (any, error) {
				engine, _ := serviceregistry.TryGet[*dedupengine.Engine](c, serviceregistry.KeyDedup)
				embStore, _ := serviceregistry.TryGet[*database.EmbeddingStore](c, serviceregistry.KeyEmbeddingStore)
				if engine == nil || embStore == nil {
					return (*Plugin)(nil), nil
				}
				return New(), nil
			},
		},
	}
}

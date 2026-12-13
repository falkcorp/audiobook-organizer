// file: internal/quarantine/register.go

package quarantine

import (
	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/serviceregistry"
)

// ServiceDefs returns this package's service definitions for the composition
// root's one explicit list (06 §6.11.1 step 3).
func ServiceDefs() []serviceregistry.ServiceDef {
	return []serviceregistry.ServiceDef{
		{
			Name:   serviceregistry.KeyQuarantine,
			Needs:  []string{serviceregistry.KeyStore, serviceregistry.KeyConfig, serviceregistry.KeyBookEvents},
			Groups: []string{"core"},
			Build: func(c *serviceregistry.Container) (any, error) {
				store := serviceregistry.Get[Store](c, serviceregistry.KeyStore)
				cfg := config.GetConfig(c)
				// Books' publisher (server.WithBookEvents), an Override.
				events := serviceregistry.Get[topics.Publisher](c, serviceregistry.KeyBookEvents)
				return NewQuarantineService(store, cfg, events), nil
			},
		},
	}
}

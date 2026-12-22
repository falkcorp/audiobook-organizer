// file: internal/repairs/export_test.go
// guid: e3b36aeb-8ade-41d3-bfa4-f000273c621f

package repairs

import (
	"slices"

	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// WriterMethodRows is writerMethodRows for the external tests: the resources
// each write method of the Writer writes, by the name its refusal check uses
// (see writerMethodStores). A fresh map.
func WriterMethodRows() map[string][]ops.Resource {
	out := map[string][]ops.Resource{}
	for m, r := range writerMethodRows() {
		out[m] = slices.Clone(r)
	}
	return out
}

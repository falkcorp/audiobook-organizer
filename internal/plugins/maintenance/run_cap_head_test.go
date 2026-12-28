// file: internal/plugins/maintenance/run_cap_head_test.go
// guid: 37d44566-dd8e-4e88-8466-8c4b85b0c6a2

package maintenance

import (
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"

	"github.com/falkcorp/audiobook-organizer/internal/operations/runcap"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headparams"
)

// headRunCap takes the spent count a HEAD resume carries in params (headparams.
// ParamKey) out of raw, before the op decodes its own params, and pairs it with
// the reporter's checkpoint.
func headRunCap(raw json.RawMessage, reporter taskkit.Reporter) (runcap.Resume, json.RawMessage, error) {
	applied, rest, err := headparams.TakeRunCap(raw)
	if err != nil {
		return runcap.Resume{}, raw, fmt.Errorf("invalid params: %w", err)
	}
	return runcap.Resume{Applied: applied, Save: reporter.Checkpoint}, rest, nil
}

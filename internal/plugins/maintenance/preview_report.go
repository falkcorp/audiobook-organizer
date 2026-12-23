// file: internal/plugins/maintenance/preview_report.go
// guid: e65c8127-8d2f-4853-98e3-a743ac0e21a1

package maintenance

import (
	"encoding/json"
	"fmt"

	"github.com/falkcorp/mediacore/tasks"
)

// previewReportFits refuses a Preview whose result is larger than core can store
// for this run (limit is rc.ResultLimit). A Preview writes no file, so the
// result is the only copy of its report: core would drop an oversized one and
// store the run as failed, without saying where the report went. Nothing is
// trimmed to fit, because the report is the whole list or it is not the report.
func previewReportFits(limit func() (int, bool), kind tasks.Kind, result any) error {
	n, ok := limit()
	if !ok {
		return nil
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("%s: encode the preview report: %w", kind, err)
	}
	if len(raw) > n {
		return fmt.Errorf("%s: the preview report is %d bytes and this run's result holds %d; "+
			"raise core.storage.max_batch_bytes and run the preview again", kind, len(raw), n)
	}
	return nil
}

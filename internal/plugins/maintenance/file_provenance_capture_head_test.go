// file: internal/plugins/maintenance/file_provenance_capture_head_test.go
// guid: bc5e1eda-6c9c-4198-8d76-b28fe7730542

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
)

func (p *Plugin) fileProvenanceCaptureDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.file-provenance-capture",
		Preview: previewtest.PreviewSpec{Params: fileProvCaptureParams{}},
		Run: func(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
			return p.runFileProvenanceCapture(ctx, raw, reporter)
		},
	}
}

// fileProvenanceCaptureHeadEnv builds the env HEAD's shells give the core: the
// provenance store resolved off the deps (nil when no layer implements it).
func (p *Plugin) fileProvenanceCaptureHeadEnv(reporter taskkit.Reporter, apply bool) fileProvCaptureEnv {
	prov := p.deps.FileProvenanceStore()
	return fileProvCaptureEnv{t6g4Base: t6g4HeadBase(reporter, apply,
		headT6G4Store{deps: p.deps, prov: prov}, headT6G4Writer{prov: prov})}
}

// runFileProvenanceCapture is the v2 shell around runFileProvenanceCaptureCore (rule R2 item 2).
func (p *Plugin) runFileProvenanceCapture(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	params, err := decodeFileProvCaptureParams(rawParams)
	if err != nil {
		return err
	}
	_, err = p.runFileProvenanceCaptureCore(ctx, params, p.fileProvenanceCaptureHeadEnv(reporter, params.Apply))
	return err
}

// decodeFileProvCaptureParams is the params decode both HEAD entry points share.
func decodeFileProvCaptureParams(rawParams json.RawMessage) (fileProvCaptureParams, error) {
	var params fileProvCaptureParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fileProvCaptureParams{}, fmt.Errorf("file-provenance-capture: decode params: %w", err)
		}
	}
	return params, nil
}

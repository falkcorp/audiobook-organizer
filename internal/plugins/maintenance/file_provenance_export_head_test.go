// file: internal/plugins/maintenance/file_provenance_export_head_test.go
// guid: 6b466210-c35c-491a-985e-0403cab8eed0

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
)

func (p *Plugin) fileProvenanceExportDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.file-provenance-export",
		Preview: previewtest.PreviewSpec{Params: fileProvExportParams{}},
		Run: func(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
			return p.runFileProvenanceExport(ctx, raw, reporter)
		},
	}
}

// runFileProvenanceExport is the v2 shell around runFileProvenanceExportCore (rule R2 item 2).
func (p *Plugin) runFileProvenanceExport(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	params, err := decodeFileProvExportParams(rawParams)
	if err != nil {
		return err
	}
	_, err = p.runFileProvenanceExportCore(ctx, params, p.fileProvenanceExportHeadEnv(reporter, params.Apply))
	return err
}

// fileProvenanceExportHeadEnv builds the env HEAD's shell gives the core: the
// provenance store resolved off the deps (nil when no layer implements it).
func (p *Plugin) fileProvenanceExportHeadEnv(reporter taskkit.Reporter, apply bool) fileProvExportEnv {
	prov := p.deps.FileProvenanceStore()
	return fileProvExportEnv{t6g4Base: t6g4HeadBase(reporter, apply,
		headT6G4Store{deps: p.deps, prov: prov}, headT6G4Writer{prov: prov})}
}

// decodeFileProvExportParams is the params decode both HEAD entry points share.
func decodeFileProvExportParams(rawParams json.RawMessage) (fileProvExportParams, error) {
	var params fileProvExportParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fileProvExportParams{}, fmt.Errorf("file-provenance-export: decode params: %w", err)
		}
	}
	return params, nil
}

// file: internal/plugins/maintenance/file_provenance_export_head_test.go
// version: 1.0.0
// guid: 6b466210-c35c-491a-985e-0403cab8eed0
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) fileProvenanceExportDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.file-provenance-export",
		Preview:     sdk.PreviewSpec{Params: fileProvExportParams{}},
		DisplayName: "Export the file provenance ledger to append-only JSONL",
		Description: "Appends every provenance event newer than the durable export " +
			"cursor to a JSONL file, so the ledger survives corruption of the database " +
			"it lives in. Never rewrites what it has written. Reports sequence gaps and " +
			"missing rows as deletion evidence. Path is required: a file name in the library's " +
			"ledger directory (root_dir/.ledger), such as ledger.jsonl; a path anywhere " +
			"else, or one with a directory in it, is refused, and the library volume must be " +
			"mounted. The directory is created if it is missing, on a dry run too. Default " +
			"dry-run (it reads the ledger and checks the path, and appends nothing), pass " +
			"{\"apply\": true} to write.",
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.file-provenance-export",
		// ResumeRequeue: the cursor is durable, so a re-run after a restart loses no
		// ground — it picks up exactly where the last committed append stopped.
		ResumePolicy: sdk.ResumeRequeue,
		Liveness:     sdk.LivenessRunItems,
		// With apply=true this appends JSONL to the caller's path (CapFilesWrite)
		// and advances the durable export cursor in the database
		// (CapLibraryWrite). It appends no provenance event and changes no book
		// or file row. Without apply it only reads the ledger.
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite, sdk.CapFilesWrite},
		Run: func(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
			return p.runFileProvenanceExport(ctx, raw, reporter)
		},
	}
}

// runFileProvenanceExport is the v2 shell around runFileProvenanceExportCore (rule R2 item 2).
func (p *Plugin) runFileProvenanceExport(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	params, err := decodeFileProvExportParams(rawParams)
	if err != nil {
		return err
	}
	_, err = p.runFileProvenanceExportCore(ctx, params, p.fileProvenanceExportHeadEnv(reporter, params.Apply))
	return err
}

// fileProvenanceExportHeadEnv builds the env HEAD's shell gives the core: the
// provenance store resolved off the deps (nil when no layer implements it).
func (p *Plugin) fileProvenanceExportHeadEnv(reporter sdk.Reporter, apply bool) fileProvExportEnv {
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

// file: internal/plugins/maintenance/file_provenance_capture_head_test.go
// version: 1.0.0
// guid: bc5e1eda-6c9c-4198-8d76-b28fe7730542
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) fileProvenanceCaptureDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.file-provenance-capture",
		Preview:     sdk.PreviewSpec{Params: fileProvCaptureParams{}},
		DisplayName: "Capture provenance for files outside the library",
		Description: "Walks the given roots, digests each audio file, and records an " +
			"append-only provenance event so the pristine hash exists before anything " +
			"copies, moves, or retags the file. Events are orphans until the file is " +
			"imported, then adopted into its book_file chain. Roots are required; " +
			"default dry-run, pass {\"apply\": true} to write events.",
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.file-provenance-capture",
		// ResumeRequeue: re-running from the start is safe and idempotent — an
		// already-recorded observation is detected and skipped — so a re-run after
		// a restart costs re-hashing, not correctness.
		ResumePolicy: sdk.ResumeRequeue,
		Liveness:     sdk.LivenessRunItems,
		// CapLibraryWrite: no library row is touched, but this appends durable
		// records and a writing op must not claim read-only.
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run: func(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
			return p.runFileProvenanceCapture(ctx, raw, reporter)
		},
	}
}

// fileProvenanceCaptureHeadEnv builds the env HEAD's shells give the core: the
// provenance store resolved off the deps (nil when no layer implements it).
func (p *Plugin) fileProvenanceCaptureHeadEnv(reporter sdk.Reporter, apply bool) fileProvCaptureEnv {
	prov := p.deps.FileProvenanceStore()
	return fileProvCaptureEnv{t6g4Base: t6g4HeadBase(reporter, apply,
		headT6G4Store{deps: p.deps, prov: prov}, headT6G4Writer{prov: prov})}
}

// runFileProvenanceCapture is the v2 shell around runFileProvenanceCaptureCore (rule R2 item 2).
func (p *Plugin) runFileProvenanceCapture(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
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

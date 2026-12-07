// file: internal/plugins/maintenance/extract_wav_clips_head_test.go
// version: 1.0.0
// guid: d56adb72-3ea2-489c-8e70-669131857683
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/serverdecode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) extractWAVClipsDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.extract-wav-clips",
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     "Extract WAV clips for transcription cache",
		Description:     "Extracts the first 90 seconds of each book's first audio file and saves the result in {library}/.wav-cache/{hash}.wav. Also hashes the source file with the canonical book_files.file_hash digest (internal/filehash), persists it to BookFile.FileHash only when that row has none, and creates a content-stable hardlink so the transcription cache survives organize path changes.",
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.extract-wav-clips",
		Cancellable:     true,
		Timeout:         24 * time.Hour,
		ProgressTimeout: 10 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapFilesRead, sdk.CapFilesWrite},
		Run:             p.runExtractWAVClips,
	}
}

// runExtractWAVClips is the v2 shell around runExtractWAVClipsCore (rule R2 item 2).
func (p *Plugin) runExtractWAVClips(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	if err := serverdecode.Check("maintenance.extract-wav-clips"); err != nil {
		return err
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	var params extractWAVParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("maintenance.extract-wav-clips: decode params: %w", err)
		}
	}
	_, err := p.runExtractWAVClipsCore(ctx, params, extractWAVClipsEnv{
		t6g4Base: t6g4HeadBase(reporter, true,
			headT6G4Store{OpsStore: store, deps: p.deps}, headT6G4Writer{store: store}),
	})
	return err
}

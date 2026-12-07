// file: internal/plugins/maintenance/ai_journal_prune_head_test.go
// version: 1.0.0
// guid: b295b5da-ad0c-492f-9c7b-43f79b13731b
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// pruneAIJournalDef deletes whisper results older than the retention window
// from the AI result journal (internal/ai/resultjournal).
//
// WHY. transcribe-book-intros journals one entry (~1-2 KB) per distinct clip it
// transcribes -- up to ~742k -- and nothing ever removed them. An entry is only
// needed to carry a result across a restart or re-run; the transcript itself
// is on the book row, so an expired entry costs at most one re-transcription.
//
// SCOPE. Only the whisper kind ("aijournal:whisper:"). Other aijournal: kinds
// (the batch poller's aijournal:batch:, #3454; future llm results) belong to
// their owners and are never read or deleted here.
//
// MEMORY. Journal.Prune pages through the keyspace (bounded page, one synced
// delete batch per page), so a 742k-entry journal never sits in memory.
//
// SCANS. It does NOT refuse while library.scan runs, matching the other
// housekeeping ops (purge-old-logs, cleanup/nightly-compact-activity-log): it
// touches only the aijournal: keyspace, which no scan reads or writes. The
// scan interlock (refuseWhileLibraryScanActive / the stand-down lease) exists
// for apply paths that mutate book rows a scan races; this op mutates none.
//
// CONCURRENCY. Its own key: the only other writer of these keys is
// transcribe-book-intros, and a race there is harmless -- an entry written
// after the cutoff is fresh and kept; one deleted just before a Lookup is a
// miss and the clip is transcribed again.
func (p *Plugin) pruneAIJournalDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              PruneAIJournalDefID,
		Liveness:        sdk.LivenessNone,
		ProgressTimeout: time.Hour, // LivenessNone requires an explicit budget
		Plugin:          "maintenance",
		DisplayName:     "Prune AI result journal",
		Description:     "Deletes journalled whisper transcription results older than ai_journal_retention_days (default 30; 0 keeps them forever). Transcripts on books are not touched.",
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  PruneAIJournalDefID,
		Cancellable:     true,
		Isolate:         false,
		Timeout:         time.Hour,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runPruneAIJournal,
	}
}

func (p *Plugin) runPruneAIJournal(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params PruneAIJournalParams
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("prune-ai-journal: bad params: %w", err)
		}
	}
	env := pruneAIJournalEnv{
		t6g1Env:     t6g1HeadEnv(reporter, true),
		DefaultDays: p.deps.AIJournalRetentionDays(),
		Writer:      t6g1HeadWriter{p.deps.OpsStore()},
		StoreResult: func(res PruneAIJournalResult) error { return opsregistry.ReporterSetResult(reporter, res) },
	}
	_, err := pruneAIJournalCore(ctx, params, env)
	return err
}

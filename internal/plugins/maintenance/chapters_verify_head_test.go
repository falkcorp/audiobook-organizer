// file: internal/plugins/maintenance/chapters_verify_head_test.go
// version: 1.0.2
// guid: 2ca0e4d8-34ae-41d3-b2e0-6ccd7fecfa66
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/ai/resultjournal"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// chaptersVerifyStartCheck refuses at start (an HTTP 400) the cohorts
// checkChaptersVerifyCohort refuses in the run.
func chaptersVerifyStartCheck(params map[string]json.RawMessage, _ bool) error {
	var limit int
	var ids []string
	if raw, ok := params["limit"]; ok {
		if err := json.Unmarshal(raw, &limit); err != nil {
			return fmt.Errorf("limit must be a whole number")
		}
	}
	if raw, ok := params["book_ids"]; ok {
		if err := json.Unmarshal(raw, &ids); err != nil {
			return fmt.Errorf("book_ids must be a list of book ids")
		}
	}
	return checkChaptersVerifyCohort(limit, ids)
}

func (p *Plugin) chaptersVerifyDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          chaptersVerifyID,
		Preview:     sdk.PreviewSpec{Params: chaptersVerifyHeadParams{}, StartCheck: chaptersVerifyStartCheck},
		Liveness:    sdk.LivenessRunItems,
		Plugin:      "maintenance",
		DisplayName: "Check chapter boundaries against the narration",
		Description: chaptersVerifyHelpBody + " dry_run defaults to true: a run that states no mode plans the windows and reports their " +
			"cost, and calls no worker. A live run refuses to start while no worker can take timed path jobs.",
		// ResumeRequeue: a verdict lives only in this run's result, so a run cut
		// off by a restart re-runs the cohort from the start. That is cheap and
		// safe: it writes nothing but journal entries, and every window already
		// transcribed is served from the whisper journal, so the repeat asks the
		// pool for only what is left. (Drop until the native kind, F5-18 step 4c.)
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  chaptersVerifyID,
		// NO Writes declaration, on purpose, as on fileIntroTranscribeDef: the op
		// writes no book, file or chapter row, only whisper journal entries, so
		// the dispatcher's write-set gate has nothing to hold it behind.
		Cancellable:     true,
		Isolate:         false,
		Timeout:         6 * time.Hour,
		ProgressTimeout: 30 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite, sdk.CapFilesRead},
		Run:             p.runChaptersVerify,
	}
}

// chaptersVerifyHeadParams is HEAD's params: the cohort and the run's mode.
type chaptersVerifyHeadParams struct {
	opmode.DryRunParams
	chaptersVerifyParams
}

// chaptersVerifyHeadEnv fills the engine part of env from HEAD's reporter: the
// mode, log, progress, liveness and HEAD's registry.RunItems loop.
func chaptersVerifyHeadEnv(env chaptersVerifyEnv, reporter sdk.Reporter, live bool) chaptersVerifyEnv {
	env.t6g4Base = t6g4HeadBase(reporter, live, nil, nil)
	return env
}

// runChaptersVerifyHead decodes HEAD's params, resolves the mode and runs the core.
func runChaptersVerifyHead(ctx context.Context, params chaptersVerifyHeadParams, env chaptersVerifyEnv, reporter sdk.Reporter) (chaptersVerifyResult, error) {
	dryRun, err := opmode.ResolveDryRun(chaptersVerifyID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return chaptersVerifyResult{DryRun: true, Skipped: map[string]int{}, Outcomes: map[string]int{}, Rows: []chaptersVerifyRow{}}, err
	}
	return runChaptersVerifyCore(ctx, params.chaptersVerifyParams, chaptersVerifyHeadEnv(env, reporter, !dryRun))
}

func (p *Plugin) runChaptersVerify(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params chaptersVerifyHeadParams
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("%s: decode params: %w", chaptersVerifyID, err)
		}
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	env := chaptersVerifyEnv{
		Reads:      store,
		Tags:       repairsGuardTags(p.deps),
		Transcribe: transcribe.TranscribeByPathBatch,
		Resolves:   chaptersBackfillResolves,
		Preflight:  chaptersVerifyPreflight,
		Slots:      fileIntroSlots,
	}
	if r, ok := database.AsCapability[chapterReader](store); ok {
		env.Chapters = r.GetChaptersForBook
	}
	// The journal is opened only by a run that will use it: a preview calls no
	// worker and must not touch the journal keyspace.
	if dryRun, err := opmode.ResolveDryRun(chaptersVerifyID, params.DryRun, params.DryRunCamel); err == nil && !dryRun {
		if kv, ok := database.AsCapability[resultjournal.KVStore](store); ok {
			if j, jerr := resultjournal.New(kv, whisperJournalKind); jerr == nil {
				env.Journal = j
			} else {
				_ = reporter.Log(slog.LevelWarn, fmt.Sprintf("%s: whisper journal not opened, every window will be sent: %v", chaptersVerifyID, jerr))
			}
		} else {
			_ = reporter.Log(slog.LevelWarn, fmt.Sprintf("%s: the store keeps no result journal, every window will be sent", chaptersVerifyID))
		}
	}
	res, err := runChaptersVerifyHead(ctx, params, env, reporter)
	if serr := opsregistry.ReporterSetResult(reporter, res); serr != nil {
		_ = reporter.Log(slog.LevelWarn, fmt.Sprintf("could not persist result data: %v", serr))
	}
	return err
}

// chapterReader is the read half of chapterPersister. Resolve it with
// database.AsCapability, never a bare assertion (see chapterPersister).
type chapterReader interface {
	GetChaptersForBook(bookID string) ([]database.Chapter, error)
}

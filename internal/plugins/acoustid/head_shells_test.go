// file: internal/plugins/acoustid/head_shells_test.go
// version: 1.0.0
// guid: 3e9a6d17-4c52-4b8e-a0f3-7d1c5b82e946
// last-edited: 2026-12-06

package acoustid

// HEAD's v2 op shells for this plugin, kept as test fixtures only. The tasks
// flip (F5-18) runs these ops as native kinds (kinds*.go); step 4b deleted the
// production defs, run functions and registry registration, and moved them
// here so the parity tests keep comparing each native kind with the HEAD shell
// it came from. Step 4c (engine removal) deletes HEAD's registry and converts
// these tests off it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"
)

// headPlugin is HEAD's Plugin: the deps its v2 run functions read, over the
// live Plugin state (tools, scan probe, worker hub).
type headPlugin struct {
	Plugin
	engine         *dedupengine.Engine
	store          pluginStore
	embeddingStore *database.EmbeddingStore
	// resetCandidates replaces embeddingStore for acoustid.reset-all's
	// candidate pass in tests, so a failing batch can be injected into a store
	// that is otherwise a concrete Pebble-backed struct.
	resetCandidates resetCandidateStore
}

// newHeadPlugin is HEAD's New.
func newHeadPlugin(engine *dedupengine.Engine, store pluginStore, embeddingStore *database.EmbeddingStore) *headPlugin {
	return &headPlugin{engine: engine, store: store, embeddingStore: embeddingStore}
}

// OperationDefs returns every OperationDef this plugin registers, independent
// of whether its dependencies are wired. Register gates on those dependencies;
// this does not, so the op-ID ledger guard (internal/server
// TestOpIDs_NoRenameWithoutAlias) can enumerate the plugin's IDs and FormerIDs
// from a zero-value Plugin. Keep Register's list and this one the same list.
func (p *headPlugin) OperationDefs() []sdk.OperationDef {
	return []sdk.OperationDef{
		p.scanDef(),
		p.backfillDef(),
		p.fingerprintRescanDef(),
		p.resetAllDef(),
		p.lshBackfillDef(),
		p.onlineLookupDef(),
		p.durationBackfillDef(),
		p.windowBackfillDef(),
	}
}

func (p *headPlugin) backfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "acoustid.backfill",
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "acoustid",
		DisplayName:     "AcoustID backfill",
		Description:     backfillHelp,
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "acoustid.fingerprint",
		// Writes verified 2026-08-07: UpdateBookFile (fingerprint columns,
		// whole-row) and GetBookByID→mutate→UpdateBook (whole-row write-back).
		// Declared so the dispatcher's write-set gate serializes this against
		// other Book/BookFile writers (e.g. maintenance.repair-transcribe-status)
		// instead of silently losing fields via concurrent read-modify-write.
		Writes: []sdk.Resource{sdk.ResBooks, sdk.ResBookFiles},
		// No Schedule. The "0 3 * * *" this def carried until 2026-09-12 was
		// read by nothing — OperationDef.Schedule is never evaluated as a cron
		// — so the op never ran unattended. The schedule now lives in the
		// TaskScheduler (internal/scheduler/tasks.go, "acoustid_backfill",
		// disabled by default). The string's one live effect was making
		// EnqueueOp silently fold a second request into the queued run by def
		// id. That is deliberately NOT carried over via DedupeQueuedRuns: that
		// flag is an audited opt-in (internal/server/op_dedupe_decision_test.go)
		// and a silent no-op on a manual enqueue is the failure class it guards.
		// Tick pile-up is prevented visibly by the scheduler's previousRunID
		// guard, and ConcurrencyKey keeps a second run queued, not concurrent.
		Isolate: false, // DISABLED 2026-05-29: PR #1172 child-mode wire-up cannot work because Pebble is single-writer; child re-open fails. See MAYDEPLOY-A revisit.
		Timeout: 24 * time.Hour,
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead,
			sdk.CapLibraryWrite,
			sdk.CapFilesRead,
			sdk.CapFilesExecute,
			sdk.CapSubprocessSpawn,
		},
		Run: p.runBackfill,
	}
}

func (p *headPlugin) runBackfill(ctx context.Context, params json.RawMessage, reporter sdk.Reporter) error {
	_, err := backfillCore(ctx, params, p.headBackfillEnv(reporter))
	return err
}

// headBackfillEnv is HEAD's env: the plugin's store for reads and writes, HEAD's
// own worker knob and fpcalc probe. A plugin with no store hands the core a nil
// Store, which it refuses with HEAD's message (after the engine and fpcalc
// gates, as HEAD ordered them).
func (p *headPlugin) headBackfillEnv(reporter sdk.Reporter) backfillEnv {
	env := backfillEnv{kindEnv: headEnv(reporter, true), Workers: backfillWorkers, HasEngine: p.engine != nil, Host: headHostHooks()}
	if p.store != nil {
		env.Store = p.store
		env.Writer = headKindWriter{store: p.store}
	}
	return env
}

func (p *headPlugin) durationBackfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		// Renamed from "acoustid.duration-backfill" on 2026-09-21. That name sat
		// next to maintenance.duration-backfill and read as its twin, when the
		// two share nothing: this one re-runs fpcalc (a full audio DECODE) to
		// repopulate BookFile.AcoustIDFingerprintDurationSec, while the
		// maintenance op fills in book durations from values already stored.
		// They are sequential stages — this one produces the field the
		// maintenance op prefers as its first source of truth — not duplicates.
		ID:              "acoustid.fingerprint-duration-repair",
		Preview:         sdk.PreviewSpec{Params: DurationBackfillParams{}},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "acoustid",
		DisplayName:     "Repair fingerprint duration (re-runs fpcalc)",
		Description:     durationRepairHelp,
		ResumePolicy:    sdk.ResumeDrop,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "acoustid.fingerprint",
		Isolate:         false,
		Timeout:         6 * time.Hour,
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead,
			sdk.CapLibraryWrite,
			sdk.CapFilesRead,
			sdk.CapFilesExecute,
			sdk.CapSubprocessSpawn,
		},
		Run: p.runDurationBackfill,
	}
}

// runDurationBackfill is the v2 shell: HEAD's lenient params decode (a bad
// body is logged and means a dry run) over durationRepairCore.
func (p *headPlugin) runDurationBackfill(ctx context.Context, params json.RawMessage, reporter sdk.Reporter) error {
	env := p.headDurationRepairEnv(reporter)
	if env.Store != nil {
		var req DurationBackfillParams
		if len(params) > 0 {
			if err := json.Unmarshal(params, &req); err != nil {
				reporter.Logger().Error("failed to unmarshal params", "error", err)
				req = DurationBackfillParams{}
			}
		}
		env.Live = req.Live
		if req.Live {
			env.Writer = headKindWriter{store: p.store}
		}
	}
	_, err := durationRepairCore(ctx, env)
	return err
}

// headDurationRepairEnv is HEAD's env before the params are read: the plugin's
// store for reads (a plugin with no store hands the core a nil Store, which it
// refuses with HEAD's message), a dry run, and no writer.
func (p *headPlugin) headDurationRepairEnv(reporter sdk.Reporter) durationRepairEnv {
	env := durationRepairEnv{kindEnv: headEnv(reporter, false), Host: headHostHooks()}
	if p.store != nil {
		env.Store = p.store
	}
	return env
}

func (p *headPlugin) fingerprintRescanDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "acoustid.fingerprint-rescan",
		Liveness:        sdk.LivenessManual,
		Plugin:          "acoustid",
		DisplayName:     "Fingerprint rescan",
		Description:     fingerprintRescanHelp,
		ResumePolicy:    sdk.ResumeDrop,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "acoustid.fingerprint",
		Isolate:         false, // DISABLED 2026-05-29: PR #1172 child-mode wire-up cannot work because Pebble is single-writer; child re-open fails. See MAYDEPLOY-A revisit.
		Timeout:         12 * time.Hour,
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead,
			sdk.CapLibraryWrite,
			sdk.CapFilesRead,
			sdk.CapFilesExecute,
			sdk.CapSubprocessSpawn,
		},
		Run: p.runFingerprintRescan,
	}
}

func (p *headPlugin) runFingerprintRescan(ctx context.Context, params json.RawMessage, reporter sdk.Reporter) error {
	_, err := fingerprintRescanCore(ctx, params, p.headFingerprintRescanEnv(reporter))
	return err
}

// headFingerprintRescanEnv is HEAD's env: the plugin's store for reads and
// writes and HEAD's own process hooks and hand-rolled pool. A plugin with no
// store hands the core a nil Store, which it refuses with HEAD's message (after
// the server-decode refusal, as HEAD ordered them).
func (p *headPlugin) headFingerprintRescanEnv(reporter sdk.Reporter) fingerprintRescanEnv {
	env := fingerprintRescanEnv{kindEnv: headEnv(reporter, true), Host: headHostHooks()}
	if p.store != nil {
		env.Store = p.store
		env.Writer = headKindWriter{store: p.store}
	}
	return env
}

func (p *headPlugin) onlineLookupDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "acoustid.lookup-online",
		Liveness:        sdk.LivenessManual,
		Plugin:          "acoustid",
		DisplayName:     "Look up fingerprints on AcoustID.org",
		Description:     onlineLookupHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "acoustid.online",
		Cancellable:     true,
		Timeout:         24 * time.Hour,
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead,
			sdk.CapLibraryWrite,
		},
		Run: p.runOnlineLookup,
	}
}

func (p *headPlugin) runOnlineLookup(ctx context.Context, params json.RawMessage, reporter sdk.Reporter) error {
	_, err := onlineLookupCore(ctx, params, p.headOnlineLookupEnv(reporter))
	return err
}

// headOnlineLookupEnv is HEAD's env: the plugin's store for reads and the write,
// and HEAD's own config and client. A plugin with no store hands the core a nil
// Store, which it refuses with HEAD's message.
func (p *headPlugin) headOnlineLookupEnv(reporter sdk.Reporter) onlineLookupEnv {
	env := onlineLookupEnv{kindEnv: headEnv(reporter, true), Lookup: LookupDeps{}.hooks()}
	if p.store != nil {
		env.Store = p.store
		env.Writer = headKindWriter{store: p.store}
	}
	return env
}

// lshBackfillDef registers acoustid.lsh-backfill — the one-shot admin op
// that walks every BookFile with a whole-file fingerprint and forces
// the LSH secondary index (`fpidx:` + `fpidx_meta:`) to be (re)written.
//
// The index hook fires inside PebbleStore.UpdateBookFile, so the operation
// itself does nothing fancy: it filters for rows that have a whole-file fp
// but no existing fpidx_meta entry, then re-saves them. Safe to re-run — if
// the index is already present the row is skipped (via HasLSHIndex when the
// store implements it) or harmlessly rewritten (when it does not).
//
// Gate uses AcoustIDFingerprintDurationSec (>0 ⇒ a whole-file fingerprint
// exists) rather than len(AcoustIDFingerprint) == 0, because
// GetAllBookFilesCore returns BookFileCore — the raw AcoustIDFingerprint blob
// is a heavy field that never exists on Core. DurationSec is the KEPT proxy.
//
// The row we re-save is hydrated via GetBookFiles(bookID) first and the
// UpdateBookFile call writes THAT full row — not the Core candidate (which
// has no fingerprint bytes at all and can't be passed to UpdateBookFile
// without either a compile error or a hand-built BookFile{} literal that
// would wipe the stored fingerprint). This drops the prior reliance on
// PebbleStore.UpdateBookFile's preserve-on-empty guard, which only restores
// AcoustIDFingerprint — not the diagnostic fields
// (FingerprintFailureReason/Detail/DiagnosticJSON) — so a hydrate-then-write
// here also closes that residual gap for this op. See
// docs/audits/2026-07-05-updatebookfile-memdb-writeback-fingerprint-wipe.md.
//
// Use after deploying the LSH index code to populate the existing ~308K
// fingerprinted rows without re-running fpcalc.
func (p *headPlugin) lshBackfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "acoustid.lsh-backfill",
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "acoustid",
		DisplayName:     "Backfill LSH fingerprint index",
		Description:     lshBackfillHelp,
		ResumePolicy:    sdk.ResumeDrop,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "acoustid.fingerprint",
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead,
			sdk.CapLibraryWrite,
		},
		Run: p.runLSHBackfill,
	}
}

func (p *headPlugin) runLSHBackfill(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	_, err := lshBackfillCore(ctx, p.headLSHBackfillEnv(reporter))
	return err
}

// headLSHBackfillEnv is HEAD's env: the plugin's store for reads and for the
// write. A plugin with no store hands the core a nil Store, which it refuses
// with HEAD's message.
func (p *headPlugin) headLSHBackfillEnv(reporter sdk.Reporter) lshBackfillEnv {
	env := lshBackfillEnv{kindEnv: headEnv(reporter, true)}
	if p.store != nil {
		env.Store = p.store
		env.Writer = headKindWriter{store: p.store}
	}
	return env
}

// resetAllDef registers acoustid.reset-all — the "nuke everything and start
// over" admin op for AcoustID fingerprint state. Use when stored fingerprints
// are suspected bad (e.g. sentinel "AQAAAA" pollution that pairs every book
// with a single anchor at similarity 1.0).
//
// The op:
//  1. Clears AcoustIDSeg0..6 on every BookFile (also drops the
//     book_file_acoustid: secondary index entries via UpdateBookFile).
//  2. Deletes all pending dedup candidates on the "acoustid" layer.
//  3. Enqueues a forced acoustid.fingerprint-rescan so the library
//     recomputes from scratch with the new write-time guards in place.
func (p *headPlugin) resetAllDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "acoustid.reset-all",
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "acoustid",
		DisplayName:     "Reset all AcoustID fingerprints",
		Description:     resetAllHelp,
		ResumePolicy:    sdk.ResumeDrop,
		DefaultPriority: sdk.PriorityHigh,
		ConcurrencyKey:  "acoustid.fingerprint",
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead,
			sdk.CapLibraryWrite,
		},
		Run: p.runResetAll,
	}
}

func (p *headPlugin) runResetAll(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	_, err := resetAllCore(ctx, p.headResetAllEnv(reporter))
	return err
}

// headResetAllEnv is HEAD's env: the plugin's store for reads, and a writer over
// the same store whose candidate deletes go to the reset candidate store (or,
// failing that, the embedding store), as HEAD chose. A plugin with no store
// hands the core a nil Store, which it refuses with HEAD's message.
func (p *headPlugin) headResetAllEnv(reporter sdk.Reporter) resetAllEnv {
	env := resetAllEnv{kindEnv: headEnv(reporter, true)}
	if p.store == nil {
		return env
	}
	var candidates resetCandidateStore
	switch {
	case p.resetCandidates != nil:
		candidates = p.resetCandidates
	case p.embeddingStore != nil:
		candidates = p.embeddingStore
	}
	env.Store = p.store
	env.Writer = headKindWriter{store: p.store, cands: candidates}
	if candidates != nil {
		env.Candidates = candidates
	}
	return env
}

func (p *headPlugin) scanDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "acoustid.scan",
		Liveness:        sdk.LivenessManual,
		Plugin:          "acoustid",
		DisplayName:     "AcoustID fingerprint scan",
		Description:     scanHelp,
		ResumePolicy:    sdk.ResumeDrop,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "acoustid.fingerprint",
		Isolate:         false, // DISABLED 2026-05-29: PR #1172 child-mode wire-up cannot work because Pebble is single-writer; child re-open fails. See MAYDEPLOY-A revisit.
		Timeout:         6 * time.Hour,
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead,
			sdk.CapFilesRead,
			sdk.CapFilesExecute,
			sdk.CapSubprocessSpawn,
		},
		Run: p.runAcoustIDScan,
	}
}

func (p *headPlugin) runAcoustIDScan(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	_, err := scanCore(ctx, p.headScanEnv(reporter))
	return err
}

// headScanEnv is HEAD's env for the scan. A plugin with no engine or no
// embedding store hands the core a nil interface (not a typed-nil pointer in
// one), which the core refuses (engine) or skips (candidates) as HEAD did.
func (p *headPlugin) headScanEnv(reporter sdk.Reporter) scanEnv {
	env := scanEnv{kindEnv: headEnv(reporter, true)}
	if p.engine != nil {
		env.Engine = p.engine
	}
	if p.embeddingStore != nil {
		env.Candidates = p.embeddingStore
	}
	return env
}

func (p *headPlugin) windowBackfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          windowBackfillDefID,
		Preview:     sdk.PreviewSpec{Params: WindowBackfillParams{}},
		Liveness:    sdk.LivenessRunItems,
		Plugin:      "acoustid",
		DisplayName: "AcoustID window backfill",
		Description: windowBackfillHelp,
		// ResumeRestart re-dispatches with the last checkpoint, which is the
		// caller's params plus the cursor. The plan is rebuilt on resume and
		// already skips every file whose windows are current, so the cursor
		// only narrows the tier being worked; nothing is redone.
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		// Shared with acoustid.backfill, rescan, scan, reset-all, lsh- and
		// duration-backfill (design (e)): never runs beside another
		// fingerprint writer, and so never competes with the head backfill for
		// the same disks. It is NOT library.scan's key and takes no stand-down:
		// it writes no book or book_file row.
		ConcurrencyKey: "acoustid.fingerprint",
		// No Writes declaration: the fpwin: sidecar is not a Book/BookFile
		// resource, and declaring ResBookFiles would serialize this multi-hour
		// read-mostly op against every book_file writer for nothing.
		Timeout: 72 * time.Hour,
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead,
			sdk.CapLibraryWrite,
			sdk.CapFilesRead,
			sdk.CapFilesExecute,
			sdk.CapSubprocessSpawn,
		},
		Run: p.runWindowBackfill,
	}
}

func (p *headPlugin) runWindowBackfill(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	if p.store == nil {
		return errors.New("database store not available")
	}
	var params WindowBackfillParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			// Fail closed: a garbled params blob must not silently become a
			// dry run or, worse, lose the Live flag's absence.
			return fmt.Errorf("window-backfill params: %w", err)
		}
	}
	res, err := p.windowBackfill(ctx, reporter, params)
	if err != nil {
		return err
	}
	if res.writeErrors > 0 {
		return fmt.Errorf("window-backfill: %d file(s) could not be written; see log", res.writeErrors)
	}
	return nil
}

// windowBackfill runs the op body. Split from runWindowBackfill so tests get
// the counts back.
func (p *headPlugin) windowBackfill(ctx context.Context, reporter sdk.Reporter, params WindowBackfillParams) (*windowRunResult, error) {
	return windowBackfillCore(ctx, params, p.headWindowEnv(reporter, params.Live))
}

// headWindowEnv fills the env from HEAD's plugin and reporter.
func (p *headPlugin) headWindowEnv(rep sdk.Reporter, live bool) windowEnv {
	e := windowEnv{kindEnv: headEnv(rep, live), Host: p.windowHooks(WindowKindDeps{})}
	if p.store != nil {
		e.Store = p.store
		e.Writer = headKindWriter{store: p.store}
	}
	return e
}

// registryItemsOptions is the one place a kindItemsOptions becomes HEAD's
// RunItemsOptions, so a test of a core's options (backfillRunOptions,
// windowRunOptions) runs the very conversion HEAD's pool does.
func registryItemsOptions(par tasks.Parallelism, o kindItemsOptions) opsregistry.RunItemsOptions {
	lbl := o.Label
	if lbl == nil {
		lbl = o.PureLabel
	}
	return opsregistry.RunItemsOptions{
		Concurrency:       par.Workers(),
		ProgressOffset:    o.ProgressBase,
		ProgressTotal:     o.ProgressTotal,
		Label:             lbl,
		CheckpointEvery:   o.CheckpointEvery,
		CheckpointStateFn: o.CheckpointState,
	}
}

// headItems is HEAD's pool: registry.RunItems over the indexes with the worker
// count the parallelism names (RunItems clamps below 1 up to 1, so a Sequential
// parallelism is the plain loop it was).
func headItems(rep sdk.Reporter) kindItemsFunc {
	return func(ctx context.Context, par tasks.Parallelism, n int, o kindItemsOptions, fn func(ctx context.Context, i int) error) error {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		return opsregistry.RunItems(ctx, rep, idx, func(ctx context.Context, i int) error {
			return fn(ctx, i)
		}, registryItemsOptions(par, o))
	}
}

// headPool is HEAD's hand-rolled pool, exactly as fingerprint-rescan and
// fingerprint-duration-repair wrote it: a buffered-channel semaphore of the
// worker count, one goroutine per item (sync.WaitGroup.Go), a ctx check before
// every dispatch, and on cancel a wait for the in-flight items and ctx.Err().
// fn's error is not part of this shape (those bodies return nothing from an
// item); a non-nil one is dropped, as HEAD had nothing to return it to.
func headPool() kindItemsFunc {
	return func(ctx context.Context, par tasks.Parallelism, n int, _ kindItemsOptions, fn func(ctx context.Context, i int) error) error {
		sem := make(chan struct{}, par.Workers())
		var wg sync.WaitGroup
		for i := range n {
			select {
			case <-ctx.Done():
				wg.Wait()
				return ctx.Err()
			default:
			}
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				_ = fn(ctx, i)
			})
		}
		wg.Wait()
		return nil
	}
}

// headEnv fills the env from HEAD's Reporter.
//
// A nil reporter gives an env with no hooks set: a HEAD run that refuses before
// it reports anything (the server-decode guard is tested with a nil reporter)
// never reaches one.
func headEnv(rep opsregistry.Reporter, live bool) kindEnv {
	if rep == nil {
		return kindEnv{Live: live}
	}
	progress := func(current, total int, msg string) {
		_ = rep.UpdateProgress(current, total, msg)
	}
	return kindEnv{
		Live:         live,
		Progress:     progress,
		ItemProgress: progress,
		Canceled:     rep.IsCanceled,
		Logger:       rep.Logger(),
		Items:        headItems(rep),
		Pool:         headPool(),
		Checkpoint:   rep.Checkpoint,
	}
}

// headKindWriter is HEAD's kindWriter: each method calls exactly what HEAD's
// body called, on HEAD's own store (rule R10 item 5). cands is the candidate
// store the reset pass deletes from (nil when the plugin has none).
type headKindWriter struct {
	store pluginStore
	cands resetCandidateStore
}

var _ kindWriter = headKindWriter{}

func (w headKindWriter) UpdateBookFile(id string, f *database.BookFile) error {
	return w.store.UpdateBookFile(id, f)
}

func (w headKindWriter) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	return w.store.ModifyBook(id, fn)
}

func (w headKindWriter) ClearBookSignature(id string) error { return w.store.ClearBookSignature(id) }

func (w headKindWriter) ReplaceFingerprintWindows(ref database.FingerprintWindowRef, ws []database.FingerprintWindow) error {
	return w.store.ReplaceFingerprintWindows(ref, ws)
}

func (w headKindWriter) RecordFingerprintWindowFailure(f *database.FingerprintWindowFailure) error {
	return w.store.RecordFingerprintWindowFailure(f)
}

func (w headKindWriter) DeleteCandidates(ids []int64) (int, error) {
	return w.cands.DeleteCandidates(ids)
}

// FingerprintResetter is the batched wipe resolved through the decorator walk
// HEAD used (resolveFingerprintResetter), nil on a backend without it.
func (w headKindWriter) FingerprintResetter() fingerprintResetter {
	return resolveFingerprintResetter(w.store)
}

// setScanProbe wires a scan probe so the op yields to a library.scan. HEAD's
// PostInit wired the registry here; under the tasks flip nothing does (the
// scan runs on core), so only tests set it.
func (p *Plugin) setScanProbe(sp libraryScanProbe) {
	p.toolsMu.Lock()
	defer p.toolsMu.Unlock()
	p.scanProbe = sp
}

// file: core/kernel/restore_owed.go
// version: 0.2.0
// guid: 7c3a9e15-d024-4b8f-a6e1-5f0b2d9c8a47
// last-edited: 2026-11-29

package kernel

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"
	"strings"

	"github.com/falkcorp/mediacore/backup/journal"
	"github.com/falkcorp/mediacore/internal/bootseam"
	"github.com/falkcorp/mediacore/internal/restoreswap"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// This file is the identity boot's read of the restore journals an earlier boot
// left owing their hooks (F5-18 PR B; the evidence is PR A's restorejournal.Evidence):
// an offline restore (storage restore-offline) applies a store and no hook runs
// until the next identity boot, which is this one.
//
// A journal is OPEN when it owes the hooks (restoreswap.Owes) and has no
// restore/<id>/hooks.done. Nothing but that mark, or a Done record of the
// journal's own hook run under exactly restore:<id>:seq:<n> (n the seq of a line
// of this host's verified revocation journal whose RestoreID is the journal's:
// restoreLine's search, hookRunKey) for the SOLE open journal whose store is
// provably live, closes one. A newer journal never closes an older one.
//
// What an open journal makes the boot do:
//
//   - no P0a restore boot, one open journal: the boot ADOPTS it as its restore
//     boot (restoreBoot.Adopted, class restore_boot): the restore line, the hooks
//     and the markers of a restore boot, no journal edge walked, then its mark.
//   - no P0a restore boot, several open journals: the same, one run for all of
//     them, under the newest one's name, every mark after it, FAIL-CLOSED.
//   - a P0a restore boot R and an older open journal: R's run takes the older
//     journals along, FAIL-CLOSED, and writes their marks after R's `applied`.
//
// FAIL-CLOSED is restoreBoot.PreSwapDir "": no pre-swap store, so no audit
// copy-forward and no journal coverage, every key needs confirmation and every
// session is deleted.
//
// The one run that is not fail-closed is the SOLE open journal whose store is
// provably live, whose set-aside directory (restore/<id>/previous/, the store the
// restore replaced) exists and opens, as the P0a path takes coverage from it:
// the revocations journaled after the restored source's seq (the journal seq the
// restore recorded: Evidence.SourceJournalSeq) are re-applied to the keys. A seq
// that was not recorded (an archive restored offline states none) is the FOREIGN
// shape: the pre-swap store is open and no revocation is derived.

func (rb *restoreBoot) adopted() bool { return rb != nil && rb.Adopted }

// noteLiveGeneration reads, at the end of P0a, the generation the store holds
// before this boot opens it, when a restore journal is open: the evidence the
// provably-live check needs (a read after the open would see the boot's own bump
// of the generation). A P0a restore boot places its own store, so it reads none.
func (k *Kernel) noteLiveGeneration(ctx context.Context) error {
	// Only the identity boot adopts a journal, so a build before the flip neither
	// reads the journals nor refuses to boot over them.
	if k.swap == nil || k.swap.out.Boot == restoreswap.BootRestore || !k.identityBootDeclared() {
		return nil
	}
	all, err := restoreswap.ListRestores(bootseam.FS(ctx), k.cfg.StateDir)
	if err != nil {
		return fmt.Errorf("kernel: read the restore journals: %w", err)
	}
	if !slices.ContainsFunc(all, restoreswap.RestoreSummary.Open) {
		return nil
	}
	if g, ok := k.generationBeforeOpen(ctx); ok {
		k.swap.liveGen = &g
	}
	return nil
}

// owedRestores is what the boot read of the restore journals.
type owedRestores struct {
	// Open are the open owed journals other than the P0a restore's own.
	Open []restoreswap.RestoreSummary
	// All is every restore journal, for the duplicate-generation check.
	All []restoreswap.RestoreSummary
	// Live is the generation the store held before this boot opened it; nil when
	// it could not be read.
	Live *uint64
}

// provablyLive is whether the store this boot opens is the placed store the
// journal recorded: the generation it held before this boot is the recorded one
// (this is the first start since the restore), or the one after it (at least one
// start of the build before the flip, any number of them, as a rollback does,
// bumped it once for its new directory), and no other journal could claim the same
// store. A recorded generation that is missing (an online-staged restore, a
// store whose generation could not be read, a build before the field), a live
// generation that could not be read, one further from the recorded than that,
// and an ambiguity (two restores of one archive place the same generation, or a
// journal placed after this one has its own window holding the live one) cannot
// be proven.
//
// The generation is read before this boot's open (generationBeforeOpen). A crash
// between the hooks and the mark leaves the store one generation on, which this
// window still admits, so the boot after it closes the journal on the run's own
// Done record (never a skipped run: the record is written only by a run that went
// through every hook, and it is keyed by this restore's ID).
func (o owedRestores) provablyLive(s restoreswap.RestoreSummary) bool {
	if s.Generation == nil || o.Live == nil {
		return false
	}
	live := *o.Live
	if live != *s.Generation && live != *s.Generation+1 {
		return false
	}
	for _, other := range o.All {
		if other.ID == s.ID || other.Generation == nil {
			continue
		}
		g := *other.Generation
		// Two journals that recorded one generation placed stores that cannot be told
		// apart by it, whichever came first.
		if g == *s.Generation {
			return false
		}
		// A journal placed AFTER s replaced s's store, so its own window holding the
		// live generation (it recorded it, or the one before it) means the live store
		// can be that journal's. An OLDER journal cannot be: s replaced its store, and
		// its window reaching the live generation is only what an earlier covered
		// restore leaves behind (it closed at the generation a later checkpoint
		// restore then placed), which must not strip a later restore's coverage.
		if newerRestore(other, s) && (g == live || g+1 == live) {
			return false
		}
	}
	return true
}

// newerRestore is whether a was journaled after b: by its first record, then by
// ID, the order adoptOwedRestores names the run by.
func newerRestore(a, b restoreswap.RestoreSummary) bool {
	if a.First != b.First {
		return a.First > b.First
	}
	return a.ID > b.ID
}

// closeMark is restoreBoot.Close: the journal's hooks.done mark.
func (k *Kernel) closeMark(ctx context.Context, id string) error {
	return restoreswap.MarkHooksDone(ctx, bootseam.FS(ctx), k.cfg.StateDir, id)
}

// planOwedRestores reads the restore journals and settles how this boot treats
// them: restore is the P0a restore boot (nil for a plain boot). It returns the
// restore boot the run uses, which is restore itself, or the one it adopted, or
// nil when nothing is owed.
func (k *Kernel) planOwedRestores(ctx context.Context, restore *restoreBoot) (*restoreBoot, error) {
	own := ""
	if restore != nil {
		own = restore.ID
	}
	all, err := restoreswap.ListRestores(bootseam.FS(ctx), k.cfg.StateDir)
	if err != nil {
		return nil, fmt.Errorf("kernel: read the restore journals: %w", err)
	}
	o := owedRestores{All: all}
	if k.swap != nil {
		o.Live = k.swap.liveGen
	}
	for _, s := range all {
		if s.ID != own && s.Open() {
			o.Open = append(o.Open, s)
		}
	}
	if restore != nil {
		return k.foldOlderIntoRestore(restore, o), nil
	}
	if len(o.Open) == 0 {
		return nil, nil
	}
	return k.adoptOwedRestores(ctx, o), nil
}

// foldOlderIntoRestore is a P0a restore boot R with open journals that predate
// it. R's own journal reads open too when the restore was journaled applied before
// its hooks ran (marker_written{HooksOwed}, restoreBoot.Owed): it closes with the
// run, as the older ones do.
func (k *Kernel) foldOlderIntoRestore(restore *restoreBoot, o owedRestores) *restoreBoot {
	if restore.Owed && slices.ContainsFunc(o.All, func(s restoreswap.RestoreSummary) bool { return s.ID == restore.ID && s.Open() }) {
		restore.CloseAfter = append(restore.CloseAfter, restore.ID)
	}
	restore.Close = k.closeMark
	if len(o.Open) == 0 {
		return restore
	}
	ids := make([]string, 0, len(o.Open))
	for _, s := range o.Open {
		ids = append(ids, s.ID)
		k.coreLog("backup").Warn("kernel: an older restore journal is still open: its hooks run with this restore's, fail-closed (every key needs confirmation, every session is deleted, no audit copy-forward)",
			"restore", restore.ID, "older_restore", s.ID, "why", s.Why)
	}
	slices.Sort(ids)
	restore.PreSwapDir = ""
	restore.CloseAfter = append(restore.CloseAfter, ids...)
	return restore
}

// adoptOwedRestores makes the restore boot of the open journals of a boot with no
// P0a restore. With one open journal, whose store is provably live, a Done record
// of its hook run closes it (TrustDone) and its set-aside store gives the run
// coverage when it can; with several, or a store that is not provably live, the
// hooks run, fail-closed.
func (k *Kernel) adoptOwedRestores(ctx context.Context, o owedRestores) *restoreBoot {
	open := slices.Clone(o.Open)
	// The newest journal names the run (its restore line, its completion key): a
	// crash and the boot after it find the same name again.
	slices.SortFunc(open, func(a, b restoreswap.RestoreSummary) int {
		switch {
		case a.First < b.First:
			return -1
		case a.First > b.First:
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	run := open[len(open)-1]
	rb := &restoreBoot{
		ID: run.ID, Kind: journalKind(run.Kind), Owed: true, Adopted: true, Records: run.Records,
		Close: k.closeMark,
	}
	if ev := run.Evidence; ev != nil {
		rb.ArchiveID = ev.ArchiveID
	}
	log := k.coreLog("backup")
	live := len(open) == 1 && o.provablyLive(run)
	rb.TrustDone = live
	covered := live && k.coverFromSetAside(ctx, rb, run, log)
	// The journal covers the keys only when the set-aside store is there and opens
	// (the hooks open it, after this) and the restore stated the journal seq the
	// coverage starts at: with no seq (foreign) the set-aside store is read but no
	// revocation is derived from the journal. This is what the run sets out to do:
	// a store that does not open is logged where it fails, and the run goes
	// fail-closed.
	journalCovered := covered && !rb.Foreign
	for _, s := range open {
		rb.CloseAfter = append(rb.CloseAfter, s.ID)
		log.Warn("kernel: a restore journal is open: no boot ran its restore hooks, so this boot runs them"+coverageText(covered, rb.Foreign),
			"restore", s.ID, "why", s.Why, "open_journals", len(open), "cover_attempted", journalCovered)
	}
	return rb
}

// coverageText is what a WARN says of the run's coverage, before anything has
// opened the set-aside store (the hooks do, later, and log where it fails): what
// the run is set to do. setAside is whether the store the restore replaced is
// there for the hooks to open, foreign whether the restore stated no journal seq,
// which leaves the journal covering nothing.
func coverageText(setAside, foreign bool) string {
	switch {
	case setAside && foreign:
		return ", set to read the store the restore replaced but with no journal coverage of the API keys (the restore recorded no journal seq): every key needs confirmation"
	case setAside:
		return ", set to cover the run with the store the restore replaced (if that store does not open, the hooks say so and every key needs confirmation)"
	}
	return ", fail-closed (every key needs confirmation, every session is deleted, no audit copy-forward)"
}

// coverFromSetAside gives the adopted run of run its coverage: the set-aside
// store as the pre-swap store, the recorded journal seq as the boundary, as
// deriveRestoreBoot does for a P0a restore. It reports whether the run has any:
// false when the set-aside store is not there (a host loss has none), which
// leaves it fail-closed. (The hooks fall back to fail-closed too when the store
// does not open: restoreHooksInput.run.)
//
// A seq that was not recorded is the FOREIGN shape, the pre-swap store open and no
// revocation derived (rb.Foreign). The audit copy-forward copies the pre-swap
// records above the restored store's own high-water mark, which no offline restore
// states: a checkpoint is this install's own earlier store, so P0a's value (0)
// re-copies records both stores hold, byte for byte; any other source could hold
// other records at those seqs, so nothing is copied (math.MaxUint64).
func (k *Kernel) coverFromSetAside(ctx context.Context, rb *restoreBoot, s restoreswap.RestoreSummary, log *slog.Logger) bool {
	dbPath := k.cfg.StoragePath
	if s.Evidence != nil && s.Evidence.DBPath != "" {
		dbPath = s.Evidence.DBPath
	}
	prev := restorejournal.SetAsideDest(k.cfg.StateDir, k.cfg.StoragePath, s.ID, dbPath)
	if _, err := bootseam.FS(ctx).Stat(prev); err != nil {
		if !os.IsNotExist(err) {
			log.Warn("kernel: the set-aside store of an open restore journal could not be probed: its hooks run fail-closed", "restore", s.ID, "path", prev, "err", err)
		}
		return false
	}
	rb.PreSwapDir = prev
	ev := s.Evidence
	if ev == nil || ev.SourceJournalSeq == nil {
		rb.Foreign = true
	} else {
		rb.SourceSeq = *ev.SourceJournalSeq
	}
	switch {
	case ev != nil && ev.SourceAuditHighWater != nil:
		rb.AuditHighWater = *ev.SourceAuditHighWater
	case s.Kind == restorejournal.KindCheckpoint:
		rb.AuditHighWater = 0
	default:
		rb.AuditHighWater = math.MaxUint64
	}
	return true
}

// journalKind is the revocation journal's name for a restore journal's kind: an
// unreadable journal has none, and reads as an external restore.
func journalKind(k restorejournal.Kind) journal.RestoreKind {
	switch k {
	case restorejournal.KindArchive:
		return journal.KindArchive
	case restorejournal.KindRevert:
		return journal.KindRevert
	case restorejournal.KindCheckpoint:
		return journal.KindCheckpoint
	}
	return journal.KindExternal
}

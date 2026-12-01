// file: core/kernel/restore_owed.go
// version: 0.1.0
// guid: 7c3a9e15-d024-4b8f-a6e1-5f0b2d9c8a47
// last-edited: 2026-11-29

package kernel

import (
	"context"
	"fmt"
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
//     them, under the newest one's name, every mark after it.
//   - a P0a restore boot R and an older open journal: R's run takes the older
//     journals along, and writes their marks after R's `applied`.
//
// Every one of those runs is FAIL-CLOSED (restoreBoot.PreSwapDir "": no audit
// copy-forward and no journal coverage, so every key needs confirmation and every
// session is deleted) because the boot has no pre-swap store to take coverage
// from: an offline restore's set-aside holds what the failed store was, and
// nothing derives a boundary for it (an archive restored offline states no
// journal seq). Coverage for the newest store-changing journal is the follow-up
// that derives it.

func (rb *restoreBoot) adopted() bool { return rb != nil && rb.Adopted }

// owedRestores is what the boot read of the restore journals.
type owedRestores struct {
	// Open are the open owed journals other than the P0a restore's own.
	Open []restoreswap.RestoreSummary
	// All is every restore journal, for the duplicate-generation check.
	All []restoreswap.RestoreSummary
}

// readOwedRestores lists the restore journals under the state directory.
func (k *Kernel) readOwedRestores(ctx context.Context, own string) (owedRestores, error) {
	all, err := restoreswap.ListRestores(bootseam.FS(ctx), k.cfg.StateDir)
	if err != nil {
		return owedRestores{}, err
	}
	o := owedRestores{All: all}
	for _, s := range all {
		if s.ID != own && s.Open() {
			o.Open = append(o.Open, s)
		}
	}
	return o, nil
}

// provablyLive is whether the store the boot runs at is the placed store the
// journal recorded: the live generation equals the recorded one and no other
// journal records it. A recorded generation that is missing (an online-staged
// restore, a store whose generation could not be read, a build before the field),
// a mismatch and a duplicate (two restores of one archive place the same
// generation) cannot be proven, and a Done record then closes nothing.
//
// The live generation is the one the store runs at (Admin.StoreIdentity().Epoch).
// A store that booted with a new directory identity runs at one more than the
// record it was placed with, so after the boot that ran the hooks the two differ
// and a crash before the mark costs a second run, never a skipped one.
func (o owedRestores) provablyLive(s restoreswap.RestoreSummary, live uint64) bool {
	if s.Generation == nil || *s.Generation != live {
		return false
	}
	for _, other := range o.All {
		if other.ID != s.ID && other.Generation != nil && *other.Generation == *s.Generation {
			return false
		}
	}
	return true
}

// closeMark is restoreBoot.Close: the journal's hooks.done mark.
func (k *Kernel) closeMark(ctx context.Context, id string) error {
	return restoreswap.MarkHooksDone(ctx, bootseam.FS(ctx), k.cfg.StateDir, id)
}

// planOwedRestores reads the restore journals and settles how this boot treats
// them: restore is the P0a restore boot (nil for a plain boot), live the
// generation the store runs at. It returns the restore boot the run uses, which is
// restore itself, or the one it adopted, or nil when nothing is owed.
func (k *Kernel) planOwedRestores(ctx context.Context, restore *restoreBoot, live uint64) (*restoreBoot, error) {
	own := ""
	if restore != nil {
		own = restore.ID
	}
	o, err := k.readOwedRestores(ctx, own)
	if err != nil {
		return nil, fmt.Errorf("kernel: read the restore journals: %w", err)
	}
	if restore != nil {
		return k.foldOlderIntoRestore(restore, o)
	}
	if len(o.Open) == 0 {
		return nil, nil
	}
	return k.adoptOwedRestores(o, live), nil
}

// foldOlderIntoRestore is a P0a restore boot R with open journals that predate
// it. R's own journal reads open too when the restore was journaled applied before
// its hooks ran (marker_written{HooksOwed}, restoreBoot.Owed): it closes with the
// run, as the older ones do.
func (k *Kernel) foldOlderIntoRestore(restore *restoreBoot, o owedRestores) (*restoreBoot, error) {
	if restore.Owed {
		restore.CloseAfter = append(restore.CloseAfter, restore.ID)
	}
	if len(o.Open) == 0 {
		restore.Close = k.closeMark
		return restore, nil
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
	restore.Close = k.closeMark
	return restore, nil
}

// adoptOwedRestores makes the restore boot of the open journals of a boot with no
// P0a restore. With one open journal a Done record of its hook run closes it when
// the journal's store is provably live (TrustDone); with several, or a store that
// is not provably live, the hooks run.
func (k *Kernel) adoptOwedRestores(o owedRestores, live uint64) *restoreBoot {
	open := slices.Clone(o.Open)
	// The newest journal names the run (its restore line, its completion key): a
	// crash and the boot after it find the same name again.
	slices.SortFunc(open, func(a, b restoreswap.RestoreSummary) int {
		if a.First != b.First {
			if a.First < b.First {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	run := open[len(open)-1]
	rb := &restoreBoot{
		ID: run.ID, Kind: journalKind(run.Kind), Owed: true, Adopted: true, Records: run.Records,
		TrustDone: len(open) == 1 && o.provablyLive(run, live),
		Close:     k.closeMark,
	}
	if ev := run.Evidence; ev != nil {
		rb.ArchiveID = ev.ArchiveID
		if ev.SourceJournalSeq != nil {
			rb.SourceSeq = *ev.SourceJournalSeq
		}
	}
	log := k.coreLog("backup")
	for _, s := range open {
		rb.CloseAfter = append(rb.CloseAfter, s.ID)
		log.Warn("kernel: a restore journal is open: no boot ran its restore hooks, so this boot runs them, fail-closed (every key needs confirmation, every session is deleted, no audit copy-forward)",
			"restore", s.ID, "why", s.Why, "open_journals", len(open))
	}
	return rb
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

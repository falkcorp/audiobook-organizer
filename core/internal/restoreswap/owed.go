// file: core/internal/restoreswap/owed.go
// version: 0.1.0
// guid: 2e9b7d40-5c18-4a63-b0f7-d3a41c86e952
// last-edited: 2026-11-29

package restoreswap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/internal/bootseam"
	"github.com/falkcorp/mediacore/storage/restorejournal"
)

// HooksDoneMark is the state-directory mark, restore/<id>/hooks.done, that a
// restore's hooks ran. It is the one thing, with a bounded completion record
// (the kernel's closure rule), that closes a restore journal the next identity
// boot found owing them. A journal with it is never read as owed again.
//
// The mark has the same custody as the restore journal itself: it lives in the
// state directory beside the intent's ID and the run ID, never in the store. A
// hooks.done copied INTO a state directory for hooks that never ran needs write
// access to that directory, and whoever has that already owns the keyring.
const HooksDoneMark = "hooks.done"

// LabelHooksMark is the crash-matrix label of the mark's write.
const LabelHooksMark = "swap.hooks.mark"

// RestoreSummary is one restore journal under the state directory, as the next
// identity boot reads it: what it says, never what it did to a store.
type RestoreSummary struct {
	ID string
	// Kind is the intent kind of the journal's staged record; "" for a journal
	// that could not be read.
	Kind restorejournal.Kind
	// Owed is whether the journal owes the restore hooks (Owes): it holds a
	// record of a restore applied with them still to run, and no later swap-back
	// undid it. A journal that could not be read is owed.
	Owed bool
	// Why says what made it owed, or not, for the log.
	Why string
	// Marked is true when restore/<id>/hooks.done exists: the journal is closed.
	Marked bool
	// Generation is the placed store's generation the journal's Evidence
	// recorded; nil when it recorded none (a restore from a build before the
	// field, an online-staged restore, or a store whose generation could not be
	// read).
	Generation *uint64
	// Evidence is the Evidence of the journal's owed record, nil when it has none.
	Evidence *restorejournal.Evidence
	// Records is the journal, for the restore boot that adopts it; nil when it
	// could not be read.
	Records []restorejournal.Record
	// First orders the journals (the time of the first record, in nanoseconds).
	First int64
	// Err is why the journal could not be read.
	Err error
}

// Open is a journal that owes the hooks and has not been closed by its mark.
func (s RestoreSummary) Open() bool { return s.Owed && !s.Marked }

func witnessName(w restorejournal.Witness) string {
	if w == restorejournal.WitnessSeen {
		return "seen"
	}
	return "unreadable"
}

// Owes reports whether the record of a restore that was applied with its hooks
// still to run (step is applied_offline, or marker_written with HooksOwed)
// says they are owed: any of the three witnesses read seen or unreadable (any
// value but absent, with or without an install ID), or the restore's source
// already said so (hooksOwed, the checkpoint record's hooks_owed).
//
// No Evidence reads as owed for a marker_written{HooksOwed} (an online-staged
// restore gathers none). For an applied_offline it reads as owed if and only if
// its HooksOwed is true: that is an explicit owed signal from the build that
// wrote it (a build before the evidence field), and honouring it is the
// fail-closed direction. One with no HooksOwed key is the known gap, which only
// the store classifier decides.
func Owes(step string, hooksOwed bool, ev *restorejournal.Evidence) (owed bool, why string) {
	if ev == nil {
		if step == StepMarkerWritten {
			return true, "a restore with no evidence recorded (staged online) owes the hooks"
		}
		if hooksOwed {
			return true, "applied offline by a build that recorded no evidence, with its hooks owed"
		}
		return false, "applied offline by a build that recorded no evidence and no hooks owed"
	}
	// Seen and unreadable both owe, with or without an install ID: no field of
	// the record clears a restore. Only a witness read absent does. Any value
	// but "absent" is read here, an unknown one included.
	for _, w := range []struct {
		name string
		v    restorejournal.Witness
	}{{"location file", ev.LocationFile}, {"outgoing store", ev.OutgoingStore}, {"incoming store", ev.IncomingStore}} {
		if w.v != restorejournal.WitnessAbsent {
			return true, fmt.Sprintf("the %s read %s", w.name, witnessName(w.v))
		}
	}
	if hooksOwed {
		return true, "the restore's source owed its hooks"
	}
	return false, "every recorded witness reads absent"
}

// ListRestores is every restore journal (archive, revert and checkpoint kinds)
// under stateDir, sorted by ID. A directory that is not a restore journal (a
// reset's, M8's, one with no journal file) is left out. A journal that cannot
// be read is returned with Err and counts as owed. It is the one scan the next
// identity boot makes, and writes nothing.
func ListRestores(fsys vfs.FS, stateDir string) ([]RestoreSummary, error) {
	dir := restorejournal.Dir(stateDir)
	names, err := fsys.List(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("restoreswap: list %s: %w", dir, err)
	}
	slices.Sort(names)
	var out []RestoreSummary
	for _, n := range names {
		if !restorejournal.ValidID(n) {
			continue
		}
		if fi, err := fsys.Stat(filepath.Join(dir, n)); err != nil || !fi.IsDir() {
			continue
		}
		s, ok := summarize(fsys, stateDir, n)
		if !ok {
			continue
		}
		s.Marked, err = exists(fsys, filepath.Join(restorejournal.JournalDir(stateDir, n), HooksDoneMark))
		if err != nil {
			return nil, fmt.Errorf("restoreswap: probe the hooks.done mark of %s: %w", n, err)
		}
		out = append(out, s)
	}
	return out, nil
}

func restoreKind(k restorejournal.Kind) bool {
	switch k {
	case restorejournal.KindArchive, restorejournal.KindRevert, restorejournal.KindCheckpoint:
		return true
	}
	return false
}

// summarize reads journal id; ok is false for one that is not a restore's.
func summarize(fsys vfs.FS, stateDir, id string) (RestoreSummary, bool) {
	recs, err := ReadJournal(fsys, stateDir, id)
	if err != nil {
		// A journal that does not read cannot be shown not to owe its hooks. Its
		// first record, when it still decodes, says whether it is a restore's.
		if first, ok := firstRecord(fsys, journalPath(stateDir, id)); ok && !restoreKind(restorejournal.Kind(first.Note)) {
			return RestoreSummary{}, false
		}
		return RestoreSummary{ID: id, Owed: true, Why: "its journal cannot be read: " + err.Error(), Err: err}, true
	}
	if len(recs) == 0 || recs[0].Step != StepStaged || !restoreKind(restorejournal.Kind(recs[0].Note)) {
		return RestoreSummary{}, false
	}
	s := RestoreSummary{ID: id, Kind: restorejournal.Kind(recs[0].Note), First: recs[0].At.UnixNano(), Records: recs}
	for _, r := range recs {
		if r.Evidence != nil {
			s.Generation = r.Evidence.PlacedGeneration
		}
	}
	// The owed record: a restore applied with its hooks still to run. The walk
	// of a restore boot that runs them (restore_line .. marker_written, no
	// HooksOwed) never writes one.
	owedAt := -1
	for i, r := range recs {
		if r.Step == StepAppliedOffline || (r.Step == StepMarkerWritten && r.HooksOwed) {
			owedAt = i
		}
	}
	if owedAt < 0 {
		s.Why = "no record of a restore applied with its hooks owed"
		return s, true
	}
	for _, r := range recs[owedAt+1:] {
		if r.Step == StepSwappedBack {
			s.Why = "the restore was swapped back"
			return s, true // a swap-back is not a store change
		}
	}
	s.Evidence = recs[owedAt].Evidence
	s.Owed, s.Why = Owes(recs[owedAt].Step, recs[owedAt].HooksOwed, s.Evidence)
	return s, true
}

// MarkHooksDone writes restore/<id>/hooks.done, durably, once: the restore's
// hooks ran and its journal is closed. It is written after the restore boot's
// `applied` record (an interrupted run leaves the journal open, which fires its
// hooks again and fails on the closed side).
func MarkHooksDone(ctx context.Context, fsys vfs.FS, stateDir, id string) error {
	if !restorejournal.ValidID(id) {
		return fmt.Errorf("restoreswap: %q is not a restore ID", id)
	}
	path := filepath.Join(restorejournal.JournalDir(stateDir, id), HooksDoneMark)
	return bootseam.Labelled(bootseam.From(ctx), LabelHooksMark, func() error {
		ok, err := exists(fsys, path)
		if err != nil || ok {
			return err
		}
		return writeFileAtomic(fsys, path, nil, privateFile)
	})
}

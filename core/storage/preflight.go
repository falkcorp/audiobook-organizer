// file: core/storage/preflight.go
// version: 1.0.2
// guid: 17127bd3-ef79-4077-aaf5-aac159db016d
// last-edited: 2026-11-12

package storage

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"

	"github.com/falkcorp/mediacore/storage/keys"
)

// The cutover preflight (05-storage §5S.3.13 "Cutover blockers"; 06 §6.5.1
// P4 (a); §5S.4 step 5a): at P4a, before the headroom check and the
// checkpoint, the Preflight of every pending hook step (a cutover step that
// declares a Preflight) reads its source and returns the rows that must stop
// the upgrade instead of being quarantined. The cutover is staged across
// releases (each flip adds level steps and the data steps they guard), so each
// hook step has its own state (CutoverStepStates): a done step is never
// preflighted again, and while any hook step is in progress the boot is
// resuming a started stage and runs no Preflight. Any blocker refuses the boot
// with ErrCutoverBlocked (exit 78) and nothing written: no checkpoint, no
// marker, no level, no step, so the release that served the store before this
// upgrade still opens it. The kernel drives it (kernel.CutoverPreflight);
// storage provides the per-step states, the read-only source and the report.

// CutoverStep is one registered cutover step as the preflight sees it: its
// owner, its data migration ID, the level its RaisesLevel names (the level
// step that guards it) and whether it declares a Preflight (a hook step).
type CutoverStep struct {
	Owner        Owner
	ID           string
	RaisesLevel  int
	HasPreflight bool
}

// The states of a cutover step (CutoverStepState.State).
const (
	// CutoverStepPending: no record in c/storage/dm/, and the owner's level is
	// below the step's RaisesLevel.
	CutoverStepPending = "pending"
	// CutoverStepInProgress: a record that is not done, or the owner's level
	// at or above the step's RaisesLevel (its level step committed) with no
	// record: the step's source rows may be partly imported.
	CutoverStepInProgress = "inProgress"
	// CutoverStepDone: the record is DataMigrationDone. Done wins over a
	// reached level.
	CutoverStepDone = "done"
)

// CutoverStepState is one cutover step's state on a store and what decided
// it.
type CutoverStepState struct {
	ID    string
	State string // CutoverStepPending, CutoverStepInProgress or CutoverStepDone
	// By is what decided the state: "record <state>" when the step has a
	// record, "level <n>" when the committed level n reached its
	// RaisesLevel without a record, "" for a pending step.
	By string
	// LevelOwner is the owner whose level stamp guards the step ("core" for
	// a core subsystem), Level the stamp this store holds for it, and Record
	// the record's state ("" without one).
	LevelOwner Owner
	Level      int
	Record     string
}

// reason renders what made s in progress for CutoverStartedError.
func (s CutoverStepState) reason() string {
	if s.Record != "" {
		return fmt.Sprintf("its progress record in c/storage/dm/ is %q", s.Record)
	}
	return fmt.Sprintf("%s level %d is committed", s.LevelOwner, s.Level)
}

// SplitHookStates partitions the hook steps of steps (HasPreflight) by
// state, each in steps' order. states is CutoverStepStates(steps).
func SplitHookStates(steps []CutoverStep, states []CutoverStepState) (pending, inProgress, done []CutoverStepState) {
	for i, s := range steps {
		if !s.HasPreflight || i >= len(states) {
			continue
		}
		switch st := states[i]; st.State {
		case CutoverStepDone:
			done = append(done, st)
		case CutoverStepInProgress:
			inProgress = append(inProgress, st)
		default:
			pending = append(pending, st)
		}
	}
	return pending, inProgress, done
}

// CutoverBlocker is one source row that stops the cutover: the step, the
// key (absolute), its §5S.9.1 family, the reason and the operator's way
// out. It never carries a value.
type CutoverBlocker struct {
	Step   string
	Key    []byte
	Family string
	Reason string
	Fix    string
}

// CutoverBlockedError is ErrCutoverBlocked with every blocker the preflight
// found, in step order. Compared with errors.Is(err, ErrCutoverBlocked).
type CutoverBlockedError struct {
	Blockers []CutoverBlocker
}

func (e *CutoverBlockedError) Error() string {
	return fmt.Sprintf("%v: %d blocking row(s)", ErrCutoverBlocked, len(e.Blockers))
}

// Is matches ErrCutoverBlocked.
func (e *CutoverBlockedError) Is(target error) bool { return target == ErrCutoverBlocked }

// Report is the blocker report for the boot log (and the dry run's): one
// line per blocker with its step, key, family, reason and fix, never a
// value, and a last line naming `storage cutover-blockers`.
func (e *CutoverBlockedError) Report() []string {
	return CutoverBlockerReport(e.Blockers)
}

// CutoverBlockerReport renders blockers as the report's lines: one per
// blocker, then the line naming `storage cutover-blockers`, the command
// that lists, fixes or deletes them (F4-06). An empty list renders nothing.
func CutoverBlockerReport(blockers []CutoverBlocker) []string {
	if len(blockers) == 0 {
		return nil
	}
	out := make([]string, 0, len(blockers)+1)
	for _, b := range blockers {
		out = append(out, fmt.Sprintf("blocker: step=%s key=%s family=%s reason=%q fix=%q",
			b.Step, printableKey(b.Key), b.Family, b.Reason, b.Fix))
	}
	out = append(out, fmt.Sprintf("the cutover is blocked by %d row(s): run `storage cutover-blockers` on this release, with the service stopped, to list, fix or delete them, then start it again", len(blockers)))
	return out
}

// printableKey renders a key for a report: its tuple segments when it is
// one, else the bytes quoted.
func printableKey(k []byte) string {
	if segs, err := keys.Split(k); err == nil && len(segs) > 0 {
		parts := make([]string, len(segs))
		for i, s := range segs {
			parts[i] = fmt.Sprintf("%q", []byte(s))
		}
		return strings.Join(parts, "/")
	}
	return fmt.Sprintf("%q", k)
}

// CutoverStepStates is each of steps' state on o's store, in steps' order
// (05-storage §5S.3.13 "When"): done when its c/storage/dm/ record is done;
// in progress when it has a record in any other state, or when its level
// owner's committed level is at or above its RaisesLevel (above 0) and it
// has no record; pending otherwise. Each step reads its own level owner's
// stamp ("core" for a core subsystem) against its own RaisesLevel, never
// another owner's and never the highest RaisesLevel of its owner, so a stage
// a store finished does not mark the next stage's step started. The stamps
// are the committed c/storage/level/ records, never a sidecar. It reads only;
// an unreadable record is an error naming the step, and an undecodable one is
// ErrCutoverStepUnreadable, naming the way out.
func (o *Opened) CutoverStepStates(ctx context.Context, steps []CutoverStep) ([]CutoverStepState, error) {
	db := o.db
	stamps := db.boot.stamps
	ks := db.storageKS()
	out := make([]CutoverStepState, 0, len(steps))
	for _, s := range steps {
		lo := s.Owner
		if info, ok := db.owners[s.Owner]; ok {
			lo = info.levelOwner()
		}
		st := CutoverStepState{ID: s.ID, State: CutoverStepPending, LevelOwner: lo, Level: stamps[lo]}
		raw, err := ks.Get(ctx, DataMigrationKey(s.ID))
		switch {
		case err == nil:
			rec, derr := DataMigrationCodec().Decode(raw)
			if derr != nil {
				return nil, fmt.Errorf("storage: cutover step %s's record: %w: %w: the upgrade cannot tell whether the step ran, so it stopped having written nothing, and a restart reads the same record: restore the archive taken before the upgrade (make rollback-restore) and report the record",
					s.ID, ErrCutoverStepUnreadable, ErrBookkeepingUnreadable)
			}
			st.Record, st.By = rec.State, "record "+rec.State
			st.State = CutoverStepInProgress
			if rec.State == DataMigrationDone {
				st.State = CutoverStepDone
			}
		case errors.Is(err, ErrNotFound):
			if s.RaisesLevel > 0 && stamps[lo] >= s.RaisesLevel {
				st.State, st.By = CutoverStepInProgress, fmt.Sprintf("level %d", stamps[lo])
			}
		default:
			return nil, fmt.Errorf("storage: cutover step %s's record: %w", s.ID, err)
		}
		out = append(out, st)
	}
	return out, nil
}

// PreflightSource is owner's cutover source as a Preflight reads it: its
// legacy range (a cutover step's Source is retired claims), through a
// Reader that has no write method behind it, so a Preflight cannot write
// even by a type assertion. It refuses an owner with no legacy range, and
// refuses once Prepare (or Offline) ran: the preflight is P4a's first act,
// before the headroom check, the checkpoint and the marker (§5S.4 step 5a),
// so a refusal writes nothing, and a boot that ran it after Prepare would
// refuse with the checkpoint already taken.
func (o *Opened) PreflightSource(owner Owner) (Reader, error) {
	if o.db.boot.prepared {
		return nil, errors.New("storage: the cutover preflight runs before Prepare (§5S.4 step 5a, 06 §6.5.1 P4 (a)); this boot already prepared the store")
	}
	lr, ok := o.db.Legacy(owner)
	if !ok {
		return nil, fmt.Errorf("storage: owner %s has no legacy range for a cutover preflight", owner)
	}
	return readOnlyReader{r: lr}, nil
}

// readOnlyReader exposes only Reader's methods of r.
type readOnlyReader struct{ r Reader }

func (r readOnlyReader) Get(ctx context.Context, key []byte) ([]byte, error) {
	return r.r.Get(ctx, key)
}

func (r readOnlyReader) Scan(ctx context.Context, opts ScanOptions) iter.Seq2[KV, error] {
	return r.r.Scan(ctx, opts)
}

func (r readOnlyReader) NewIterator(ctx context.Context, opts ScanOptions) (*Iterator, error) {
	return r.r.NewIterator(ctx, opts)
}

// file: core/storage/witness.go
// version: 0.1.0
// guid: 5e2a9d17-c4b8-4f63-8a01-7b9d3e6c2f54
// last-edited: 2026-11-28

package storage

import (
	"context"
	"errors"

	"github.com/falkcorp/mediacore/storage/codec"
)

// WitnessKey is one fixed presence read that an offline restore records about
// a store (F5-18): a single key of an owner's keyspace, or whether the
// keyspace holds any row at all. Its fields are unexported and only the two
// constructors build one, so a caller can ask only about a key it names
// through them; archtest.WitnessCallers allows the constructors in the
// packages that own the keys (core/backup/journal, core/internal/authstore)
// and nowhere else, and forbids a composite literal or a conversion that
// would build one by another road.
type WitnessKey struct {
	owner  Owner
	key    []byte
	anyRow bool
}

// WitnessKeyOf is the presence of key (relative to owner's keyspace).
func WitnessKeyOf(owner Owner, key []byte) WitnessKey {
	return WitnessKey{owner: owner, key: append([]byte(nil), key...)}
}

// WitnessKeyspaceOf is whether owner's keyspace holds any row.
func WitnessKeyspaceOf(owner Owner) WitnessKey { return WitnessKey{owner: owner, anyRow: true} }

// WitnessState is what a presence read found. The zero value is
// WitnessUnreadable, the side an offline restore treats as owing its hooks, so
// a result nobody filled in can never read as "absent".
type WitnessState uint8

const (
	// WitnessUnreadable: the read could not be made or failed (an owner the
	// build does not declare, a store not opened read-only before Prepare, any
	// error other than not-found).
	WitnessUnreadable WitnessState = iota
	// WitnessAbsent: the key, or every row of the keyspace, is missing.
	WitnessAbsent
	// WitnessSeen: the key, or at least one row, is present.
	WitnessSeen
)

// String is the state's name as a restore journal records it.
func (s WitnessState) String() string {
	switch s {
	case WitnessAbsent:
		return "absent"
	case WitnessSeen:
		return "seen"
	}
	return "unreadable"
}

// readOnlyUnprepared reports whether o is a store opened with
// OpenOptions.ReadOnly that nothing has prepared, taken offline or opened for
// cutover blockers: the only state a witness read is made in.
func (o *Opened) readOnlyUnprepared() bool {
	st := o.db.boot
	return o.db.readOnly && !st.prepared && !st.blockersOnly
}

// ReadWitnesses reports, for each w, whether its key (or keyspace) is present in
// a store opened with OpenOptions.ReadOnly, before Prepare, Offline or
// BeginCutoverBlockers; in any other state every entry reads
// WitnessUnreadable. The result has one entry per w, in order.
//
// It is presence only and must never return a row value: that is the whole
// reason it may ignore the migration plan (a read-only open of a store with
// steps pending reads these keys, which Offline would refuse), and a later
// widening to return values has to delete this sentence and gate the read on
// the plan instead.
func (o *Opened) ReadWitnesses(ctx context.Context, ws ...WitnessKey) []WitnessState {
	out := make([]WitnessState, len(ws))
	if !o.readOnlyUnprepared() {
		return out
	}
	for i, w := range ws {
		out[i] = o.readWitness(ctx, w)
	}
	return out
}

func (o *Opened) readWitness(ctx context.Context, w WitnessKey) WitnessState {
	ks, ok := o.db.Keyspace(w.owner)
	if !ok {
		return WitnessUnreadable
	}
	if !w.anyRow {
		switch _, err := ks.Get(ctx, w.key); {
		case err == nil:
			return WitnessSeen
		case errors.Is(err, ErrNotFound):
			return WitnessAbsent
		}
		return WitnessUnreadable
	}
	for _, err := range ks.Scan(ctx, ScanOptions{KeysOnly: true, Limit: 1}) {
		if err != nil {
			return WitnessUnreadable
		}
		return WitnessSeen
	}
	return WitnessAbsent
}

// WitnessGeneration is the store generation (c/storage/epoch) a read-only, unprepared
// open holds, with the state of the read: WitnessSeen with the generation,
// WitnessAbsent (and 0) for a store with no record, WitnessUnreadable (and 0)
// for any other open or any error. Like ReadWitnesses it reads nothing but
// that one record, and returns only its generation number.
func (o *Opened) WitnessGeneration(ctx context.Context) (uint64, WitnessState) {
	if !o.readOnlyUnprepared() {
		return 0, WitnessUnreadable
	}
	raw, err := o.db.storageKS().Get(ctx, epochKey())
	switch {
	case errors.Is(err, ErrNotFound):
		return 0, WitnessAbsent
	case err != nil:
		return 0, WitnessUnreadable
	}
	rec, err := codec.JSON[epochRecord](1).Decode(raw)
	if err != nil {
		return 0, WitnessUnreadable
	}
	return rec.Epoch, WitnessSeen
}

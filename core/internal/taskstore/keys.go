// file: core/internal/taskstore/keys.go
// guid: c2337f4c-99d8-4f8b-ba15-6aca8b3118e4

// Package taskstore is the key layout and the raw staging of core's one task
// store, the c/tasks/ keyspace (05-tasks 5T.6, 5T.6.1). It knows keys, index
// maintenance and the Serialized guard keys, and handles values only as
// bytes: package tasks encodes the typed records (codec.JSON of the core
// type) and holds every rule about what a write means. taskstore never
// imports tasks, so tasks.NativeStores can call into it without a cycle.
//
// Every key is a keys.Join tuple; the table's "/" separates segments:
//
//	run/<run_id>                                  RunRecord, the run's guard key (Serialized)
//	q/<^priority>/<enqueued>/<run_id>             dispatch queue entry (PrioritySystem first)
//	ix/kind/<kind>/<run_id>                       kind index
//	ix/state/<state>/<run_id>                     state index; Counts counts it
//	ix/done/<finished>/<run_id>                   terminal runs by finish time (retention)
//	page/<run_id>/{evt,intent,item,log}/<seq|key> per-run pages
//	ckpt/<run_id>/<name>                          checkpoints
//	chunk/<run_id>/<n>                            chunk ledger
//	row/<run_id>/<row_id>                         Fixer rows
//	subj/<module>/<kind>/<id>/<created>/<run_id>/<row_id>  rows by subject (keys only)
//	subjrow/<run_id>/<row_id>/<created>/<module>/<kind>/<id>  its reverse index (keys only)
//	subjix                                        the rows-by-subject index is complete
//	mark/<run_id>/<row_id>                        applied row marks
//	debounce/<kind>/<bucket>                      debounce bucket (Serialized)
//	strike/<run_id>/<n>                           watchdog strikes
//	sched/<kind>                                  schedule clock (Serialized)
//	pause                                         the pause marker
//	standdown/<key>                               stand-down markers
//	req/<module>/<kind>/<id>/<taskkind>           Requires stamps
//	req-rev/<taskkind>/<module>/<kind>/<id>       their reverse index
//	def/<kind>                                    definition snapshots (the kernel writes them)
//	idem/<kind>/<key>                             HTTP start idempotency records (Serialized; Client.Start writes them)
//	_seq/strike                                   the strike-number sequence (storage's Keyspace.Sequence key)
//
// The Serialized sub-prefixes are exactly the guard keys run/, debounce/,
// sched/ and idem/ (5T.6.1): every other family is written only in a batch
// that carries its run's guard Expect, so storage refuses a DeleteRange only
// over a guard family and allows it over the rest (05-storage §5S.3.4).
package taskstore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/keys"
)

// Owner is the storage owner of the c/tasks/ keyspace the kernel registers.
const Owner storage.Owner = "core/tasks"

// Family segments: the first segment of every key.
const (
	famRun       = "run"
	famQueue     = "q"
	famIndex     = "ix"
	famPage      = "page"
	famCkpt      = "ckpt"
	famChunk     = "chunk"
	famRow       = "row"
	famMark      = "mark"
	famDebounce  = "debounce"
	famStrike    = "strike"
	famSched     = "sched"
	famPause     = "pause"
	famStandDown = "standdown"
	famReq       = "req"
	famReqRev    = "req-rev"
	famDef       = "def"
	famIdem      = "idem"
	// famRestoreTally is the restore sweep's tally (executor.SweepRestoredRuns): what
	// the sweep did, written in the batch that did it, under the restore run's key.
	famRestoreTally = "restoretally"
	// famSubj is the rows-by-subject index, famSubjRow its per-run reverse
	// (what a run's or a row's deletion reads to find its subj/ keys) and
	// famSubjDone the marker that a full rebuild finished (RebuildSubjectIndex).
	famSubj     = "subj"
	famSubjRow  = "subjrow"
	famSubjDone = "subjix"

	ixKind  = "kind"
	ixState = "state"
	ixDone  = "done"
)

// Page names one of a run's pages: the segment under page/<run_id>/.
type Page string

// The four pages of a run.
const (
	PageEvents  Page = "evt"
	PageIntents Page = "intent"
	PageItems   Page = "item"
	PageLog     Page = "log"
)

// StorageSpec is the c/tasks/ spec the kernel registers for Owner: a core
// keyspace whose guard families, and only those, are Serialized (5T.6.1).
func StorageSpec() storage.Spec {
	return storage.Spec{Keyspace: true, Serialized: SerializedPrefixes()}
}

// SerializedPrefixes are the relative Serialized sub-prefixes: the guard
// families run/, debounce/, sched/ and idem/.
func SerializedPrefixes() []string {
	return []string{
		string(keys.Prefix(keys.Str(famRun))),
		string(keys.Prefix(keys.Str(famDebounce))),
		string(keys.Prefix(keys.Str(famSched))),
		string(keys.Prefix(keys.Str(famIdem))),
	}
}

// RunKey is run/<id>, the run's guard key.
func RunKey(id string) []byte { return keys.Join(keys.Str(famRun), keys.Str(id)) }

// RunPrefix is the run/ family.
func RunPrefix() []byte { return keys.Prefix(keys.Str(famRun)) }

// QueueKey is q/<^priority>/<enqueued>/<id>. The priority segment is the
// complement of priority, so a higher priority (PrioritySystem) sorts first;
// within a priority, the earlier enqueue time sorts first.
func QueueKey(priority uint8, enqueued time.Time, id string) []byte {
	return keys.Join(keys.Str(famQueue), keys.Bytes([]byte{^priority}), keys.Time(enqueued), keys.Str(id))
}

// QueuePrefix is the q/ family.
func QueuePrefix() []byte { return keys.Prefix(keys.Str(famQueue)) }

// KindIndexKey is ix/kind/<kind>/<id>.
func KindIndexKey(kind, id string) []byte {
	return keys.Join(keys.Str(famIndex), keys.Str(ixKind), keys.Str(kind), keys.Str(id))
}

// KindIndexPrefix is ix/kind/<kind>/.
func KindIndexPrefix(kind string) []byte {
	return keys.Prefix(keys.Str(famIndex), keys.Str(ixKind), keys.Str(kind))
}

// StateIndexKey is ix/state/<state>/<id>.
func StateIndexKey(state, id string) []byte {
	return keys.Join(keys.Str(famIndex), keys.Str(ixState), keys.Str(state), keys.Str(id))
}

// StateIndexPrefix is ix/state/<state>/, or ix/state/ for an empty state.
func StateIndexPrefix(state string) []byte {
	if state == "" {
		return keys.Prefix(keys.Str(famIndex), keys.Str(ixState))
	}
	return keys.Prefix(keys.Str(famIndex), keys.Str(ixState), keys.Str(state))
}

// DoneIndexKey is ix/done/<finished>/<id>.
func DoneIndexKey(finished time.Time, id string) []byte {
	return keys.Join(keys.Str(famIndex), keys.Str(ixDone), keys.Time(finished), keys.Str(id))
}

// DoneIndexPrefix is ix/done/.
func DoneIndexPrefix() []byte { return keys.Prefix(keys.Str(famIndex), keys.Str(ixDone)) }

// PageKey is page/<id>/<page>/<cursor>; cursor is SeqSeg(seq) for events,
// intents and log lines, and keys.Str(key) for item outcomes.
func PageKey(id string, p Page, cursor keys.Seg) []byte {
	return keys.Join(keys.Str(famPage), keys.Str(id), keys.Str(string(p)), cursor)
}

// PagePrefix is page/<id>/<page>/.
func PagePrefix(id string, p Page) []byte {
	return keys.Prefix(keys.Str(famPage), keys.Str(id), keys.Str(string(p)))
}

// SeqSeg is the segment of a page sequence number: 8 bytes big-endian, so
// the page reads in seq order.
func SeqSeg(seq uint64) keys.Seg { return keys.U64(seq) }

// CheckpointKey is ckpt/<id>/<name>.
func CheckpointKey(id, name string) []byte {
	return keys.Join(keys.Str(famCkpt), keys.Str(id), keys.Str(name))
}

// CheckpointPrefix is ckpt/<id>/.
func CheckpointPrefix(id string) []byte { return keys.Prefix(keys.Str(famCkpt), keys.Str(id)) }

// CheckpointFamilyPrefix is ckpt/.
func CheckpointFamilyPrefix() []byte { return keys.Prefix(keys.Str(famCkpt)) }

// CheckpointNamePrefix is the start of every ckpt/<id>/<name> whose name
// begins with namePrefix: the escaped bytes without the segment terminator
// (see RowIDPrefix).
func CheckpointNamePrefix(id, namePrefix string) []byte {
	k := CheckpointKey(id, namePrefix)
	return k[:len(k)-2] // drop the terminator 0x00 0x01
}

// ParseCheckpointKey is CheckpointKey's inverse.
func ParseCheckpointKey(key []byte) (id, name string, err error) {
	segs, err := parse(key, 3, famCkpt, "")
	if err != nil {
		return "", "", err
	}
	return string(segs[1]), string(segs[2]), nil
}

// ChunkKey is chunk/<id>/<n>.
func ChunkKey(id string, n uint64) []byte {
	return keys.Join(keys.Str(famChunk), keys.Str(id), keys.U64(n))
}

// ChunkPrefix is chunk/<id>/.
func ChunkPrefix(id string) []byte { return keys.Prefix(keys.Str(famChunk), keys.Str(id)) }

// RowKey is row/<id>/<rowID>.
func RowKey(id, rowID string) []byte {
	return keys.Join(keys.Str(famRow), keys.Str(id), keys.Str(rowID))
}

// RowPrefix is row/<id>/.
func RowPrefix(id string) []byte { return keys.Prefix(keys.Str(famRow), keys.Str(id)) }

// RowFamilyPrefix is row/.
func RowFamilyPrefix() []byte { return keys.Prefix(keys.Str(famRow)) }

// ParseRowKey is RowKey's inverse.
func ParseRowKey(key []byte) (id, rowID string, err error) {
	segs, err := parse(key, 3, famRow, "")
	if err != nil {
		return "", "", err
	}
	return string(segs[1]), string(segs[2]), nil
}

// RowIDPrefix is the start of every row/<id>/<rowID> whose rowID begins with
// idPrefix: the escaped bytes of idPrefix without the segment terminator.
// keys.Join escapes byte by byte, so a row ID that begins with idPrefix has
// an encoding that begins with the encoding of idPrefix.
func RowIDPrefix(id, idPrefix string) []byte {
	k := keys.Join(keys.Str(famRow), keys.Str(id), keys.Str(idPrefix))
	return k[:len(k)-2] // drop the terminator 0x00 0x01
}

// SubjKey is subj/<module>/<kind>/<id>/<created>/<run_id>/<row_id>: one row
// of a run, filed under one of its subjects. created is the run's Created, so
// a subject's entries sort oldest run first and a reverse scan reads the
// newest first.
func SubjKey(s Subject, created time.Time, runID, rowID string) []byte {
	return keys.Join(keys.Str(famSubj), keys.Str(s.Module), keys.Str(s.Kind), keys.Str(s.ID),
		keys.Time(created), keys.Str(runID), keys.Str(rowID))
}

// SubjPrefix is subj/<module>/<kind>/<id>/, or subj/<module>/<kind>/ for an
// empty id (every subject of that entity kind).
func SubjPrefix(s Subject) []byte {
	if s.ID == "" {
		return keys.Prefix(keys.Str(famSubj), keys.Str(s.Module), keys.Str(s.Kind))
	}
	return keys.Prefix(keys.Str(famSubj), keys.Str(s.Module), keys.Str(s.Kind), keys.Str(s.ID))
}

// SubjFamilyPrefix is subj/.
func SubjFamilyPrefix() []byte { return keys.Prefix(keys.Str(famSubj)) }

// ParseSubjKey splits a subj/ key.
func ParseSubjKey(key []byte) (s Subject, created time.Time, runID, rowID string, err error) {
	segs, err := parse(key, 7, famSubj, "")
	if err != nil {
		return Subject{}, time.Time{}, "", "", err
	}
	created, err = parseTimeSeg(segs[4])
	if err != nil {
		return Subject{}, time.Time{}, "", "", err
	}
	return Subject{string(segs[1]), string(segs[2]), string(segs[3])}, created, string(segs[5]), string(segs[6]), nil
}

// SubjRowKey is subjrow/<run_id>/<row_id>/<created>/<module>/<kind>/<id>, the
// reverse of SubjKey: it holds every segment of its subj/ key.
func SubjRowKey(runID, rowID string, created time.Time, s Subject) []byte {
	return keys.Join(keys.Str(famSubjRow), keys.Str(runID), keys.Str(rowID), keys.Time(created),
		keys.Str(s.Module), keys.Str(s.Kind), keys.Str(s.ID))
}

// SubjRowRunPrefix is subjrow/<run_id>/.
func SubjRowRunPrefix(runID string) []byte { return keys.Prefix(keys.Str(famSubjRow), keys.Str(runID)) }

// SubjRowPrefix is subjrow/<run_id>/<row_id>/.
func SubjRowPrefix(runID, rowID string) []byte {
	return keys.Prefix(keys.Str(famSubjRow), keys.Str(runID), keys.Str(rowID))
}

// SubjRowIDPrefix is the start of every subjrow/<run_id>/<row_id>/ whose
// row_id begins with idPrefix (see RowIDPrefix).
func SubjRowIDPrefix(runID, idPrefix string) []byte {
	k := keys.Join(keys.Str(famSubjRow), keys.Str(runID), keys.Str(idPrefix))
	return k[:len(k)-2]
}

// SubjRowFamilyPrefix is subjrow/.
func SubjRowFamilyPrefix() []byte { return keys.Prefix(keys.Str(famSubjRow)) }

// SubjKeyOfRow is the subj/ key a subjrow/ key names.
func SubjKeyOfRow(key []byte) ([]byte, error) {
	segs, err := parse(key, 7, famSubjRow, "")
	if err != nil {
		return nil, err
	}
	if len(segs[3]) != 8 {
		return nil, fmt.Errorf("%w: subject-row time of %q", ErrMalformedKey, key)
	}
	// The time segment is copied as bytes, never decoded and re-encoded.
	return keys.Join(keys.Str(famSubj), segs[4], segs[5], segs[6], segs[3], segs[1], segs[2]), nil
}

// SubjDoneKey is subjix: present once RebuildSubjectIndex has filed every
// stored row, so the index is complete.
func SubjDoneKey() []byte { return keys.Join(keys.Str(famSubjDone)) }

// MarkKey is mark/<id>/<rowID>.
func MarkKey(id, rowID string) []byte {
	return keys.Join(keys.Str(famMark), keys.Str(id), keys.Str(rowID))
}

// MarkPrefix is mark/<id>/.
func MarkPrefix(id string) []byte { return keys.Prefix(keys.Str(famMark), keys.Str(id)) }

// DebounceKey is debounce/<kind>/<bucket>.
func DebounceKey(kind, bucket string) []byte {
	return keys.Join(keys.Str(famDebounce), keys.Str(kind), keys.Str(bucket))
}

// DebouncePrefix is debounce/<kind>/, or debounce/ for an empty kind.
func DebouncePrefix(kind string) []byte {
	if kind == "" {
		return keys.Prefix(keys.Str(famDebounce))
	}
	return keys.Prefix(keys.Str(famDebounce), keys.Str(kind))
}

// StrikeKey is strike/<id>/<n>.
func StrikeKey(id string, n uint64) []byte {
	return keys.Join(keys.Str(famStrike), keys.Str(id), keys.U64(n))
}

// StrikePrefix is strike/<id>/.
func StrikePrefix(id string) []byte { return keys.Prefix(keys.Str(famStrike), keys.Str(id)) }

// SchedKey is sched/<kind>, a kind's schedule clock.
func SchedKey(kind string) []byte { return keys.Join(keys.Str(famSched), keys.Str(kind)) }

// PauseKey is pause, the executor's pause marker.
func PauseKey() []byte { return keys.Join(keys.Str(famPause)) }

// RestoreTallyRunKey is restoretally/<run key>/run/<id>: what the restore sweep did to
// run id, staged in the batch that did it. runKey is the restore run's key
// (kernel.hookRunKey), minted on the live host and never in a store, so an archive
// cannot carry a record under the key of a restore it has not seen; the key is
// opaque here.
func RestoreTallyRunKey(runKey, id string) []byte {
	return keys.Join(keys.Str(famRestoreTally), keys.Str(runKey), keys.Str("run"), keys.Str(id))
}

// RestoreTallyIndexKey is restoretally/<run key>/idx/<n>: the index reconcile's
// n-th commit's counts.
func RestoreTallyIndexKey(runKey string, n uint64) []byte {
	return keys.Join(keys.Str(famRestoreTally), keys.Str(runKey), keys.Str("idx"), keys.U64(n))
}

// RestoreTallyPrefix is restoretally/<run key>/, or restoretally/ for an empty key.
func RestoreTallyPrefix(runKey string) []byte {
	if runKey == "" {
		return keys.Prefix(keys.Str(famRestoreTally))
	}
	return keys.Prefix(keys.Str(famRestoreTally), keys.Str(runKey))
}

// RestoreTallyIndexPrefix is restoretally/<run key>/idx/.
func RestoreTallyIndexPrefix(runKey string) []byte {
	return keys.Prefix(keys.Str(famRestoreTally), keys.Str(runKey), keys.Str("idx"))
}

// StandDownKey is standdown/<key>.
func StandDownKey(key string) []byte { return keys.Join(keys.Str(famStandDown), keys.Str(key)) }

// StandDownPrefix is standdown/.
func StandDownPrefix() []byte { return keys.Prefix(keys.Str(famStandDown)) }

// Subject is the entity a Requires stamp is about (entity.Ref's fields;
// taskstore stays below the entity package's users).
type Subject struct{ Module, Kind, ID string }

// ReqKey is req/<module>/<kind>/<id>/<taskkind>.
func ReqKey(s Subject, taskKind string) []byte {
	return keys.Join(keys.Str(famReq), keys.Str(s.Module), keys.Str(s.Kind), keys.Str(s.ID), keys.Str(taskKind))
}

// ReqRevKey is req-rev/<taskkind>/<module>/<kind>/<id>.
func ReqRevKey(taskKind string, s Subject) []byte {
	return keys.Join(keys.Str(famReqRev), keys.Str(taskKind), keys.Str(s.Module), keys.Str(s.Kind), keys.Str(s.ID))
}

// ReqRevPrefix is req-rev/<taskkind>/.
func ReqRevPrefix(taskKind string) []byte {
	return keys.Prefix(keys.Str(famReqRev), keys.Str(taskKind))
}

// DefKey is def/<kind>, a definition snapshot (5T.3.11). Its writer is the
// kernel's registration step (5T.4 step 1), not this package's. The kind
// lives in the key only: the stored value must not embed it, because
// Importer.RenameKind moves the snapshot to def/<to> as bytes, unread.
func DefKey(kind string) []byte { return keys.Join(keys.Str(famDef), keys.Str(kind)) }

// IdemKey is idem/<kind>/<key>, an HTTP start idempotency record (5T.6).
// Its writer is Client.Start, not this package's.
func IdemKey(kind, key string) []byte {
	return keys.Join(keys.Str(famIdem), keys.Str(kind), keys.Str(key))
}

// IdemPrefix is idem/<kind>/, or idem/ for an empty kind.
func IdemPrefix(kind string) []byte {
	if kind == "" {
		return keys.Prefix(keys.Str(famIdem))
	}
	return keys.Prefix(keys.Str(famIdem), keys.Str(kind))
}

// lastSeg returns the last segment of a key, or nil when the key does not
// split.
func lastSeg(key []byte) keys.Seg {
	segs, err := keys.Split(key)
	if err != nil || len(segs) == 0 {
		return nil
	}
	return segs[len(segs)-1]
}

// ErrMalformedKey: a key under a family does not have that family's shape.
var ErrMalformedKey = errors.New("taskstore: malformed key")

// parse splits key and checks that it is a key of family fam (with sub, the
// second segment, when sub is not empty) of exactly n segments.
func parse(key []byte, n int, fam, sub string) ([]keys.Seg, error) {
	segs, err := keys.Split(key)
	if err != nil || len(segs) != n || string(segs[0]) != fam || (sub != "" && string(segs[1]) != sub) {
		return nil, fmt.Errorf("%w: %q is not a %s/%s key", ErrMalformedKey, key, fam, sub)
	}
	return segs, nil
}

// ParseRunKey is RunKey's inverse: the run ID a run/ key names.
func ParseRunKey(key []byte) (string, error) {
	segs, err := parse(key, 2, famRun, "")
	if err != nil {
		return "", err
	}
	return string(segs[1]), nil
}

// ParseKindIndexKey is KindIndexKey's inverse.
func ParseKindIndexKey(key []byte) (kind, id string, err error) {
	segs, err := parse(key, 4, famIndex, ixKind)
	if err != nil {
		return "", "", err
	}
	return string(segs[2]), string(segs[3]), nil
}

// ParseStateIndexKey is StateIndexKey's inverse.
func ParseStateIndexKey(key []byte) (state, id string, err error) {
	segs, err := parse(key, 4, famIndex, ixState)
	if err != nil {
		return "", "", err
	}
	return string(segs[2]), string(segs[3]), nil
}

// ParseDoneIndexKey is DoneIndexKey's inverse; finished is in UTC.
func ParseDoneIndexKey(key []byte) (finished time.Time, id string, err error) {
	segs, err := parse(key, 4, famIndex, ixDone)
	if err != nil {
		return time.Time{}, "", err
	}
	if len(segs[2]) != 8 {
		return time.Time{}, "", fmt.Errorf("%w: done-index time of %q", ErrMalformedKey, key)
	}
	return time.Unix(0, int64(binary.BigEndian.Uint64(segs[2])^(1<<63))).UTC(), string(segs[3]), nil
}

// parseTimeSeg is keys.Time's inverse, in UTC.
func parseTimeSeg(seg keys.Seg) (time.Time, error) {
	if len(seg) != 8 {
		return time.Time{}, fmt.Errorf("%w: a time segment is 8 bytes, not %d", ErrMalformedKey, len(seg))
	}
	return time.Unix(0, int64(binary.BigEndian.Uint64(seg)^(1<<63))).UTC(), nil
}

// ParsePageKey is PageKey's inverse: cursor is the raw last segment
// (ParseSeqSeg reads a sequence number from it; for item outcomes it is the
// item key).
func ParsePageKey(key []byte) (id string, p Page, cursor keys.Seg, err error) {
	segs, err := parse(key, 4, famPage, "")
	if err != nil {
		return "", "", nil, err
	}
	return string(segs[1]), Page(segs[2]), segs[3], nil
}

// ParseSeqSeg is SeqSeg's inverse.
func ParseSeqSeg(seg keys.Seg) (uint64, error) {
	if len(seg) != 8 {
		return 0, fmt.Errorf("%w: a sequence segment is 8 bytes, not %d", ErrMalformedKey, len(seg))
	}
	return binary.BigEndian.Uint64(seg), nil
}

// ParseReqRevKey is ReqRevKey's inverse.
func ParseReqRevKey(key []byte) (taskKind string, s Subject, err error) {
	segs, err := parse(key, 5, famReqRev, "")
	if err != nil {
		return "", Subject{}, err
	}
	return string(segs[1]), Subject{Module: string(segs[2]), Kind: string(segs[3]), ID: string(segs[4])}, nil
}

// ParseIdemKey is IdemKey's inverse.
func ParseIdemKey(key []byte) (kind, idemKey string, err error) {
	segs, err := parse(key, 3, famIdem, "")
	if err != nil {
		return "", "", err
	}
	return string(segs[1]), string(segs[2]), nil
}

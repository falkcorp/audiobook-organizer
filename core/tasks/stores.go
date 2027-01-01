// file: core/tasks/stores.go
// guid: e87dda23-11e8-4a65-9769-3ac16d0b3c05

package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/storage"
)

// Stores is everything the executor and the scheduler persist. The kernel
// builds it once at P4c (06 §6.5.1) as NativeStores over c/tasks/ (5T.6.1);
// there is no other implementation and no app-supplied store (D10). Core code
// reaches runs, clocks, the pause marker and stand-down markers only through
// these interfaces and never names a stored key; the key layout lives in
// internal/taskstore (native.go). Importer (importer.go) is the one-shot path
// that writes v1 rows into the same keyspace.
type Stores struct {
	Runs      RunStore
	Clocks    ClockStore
	Pause     PauseStore
	StandDown StandDownStore // MOD6-4
}

// RunRecord is the stored form of a run: RunView plus what only the executor
// reads. The native store persists every field.
type RunRecord struct {
	RunView
	Priority   Priority
	Params     json.RawMessage
	Result     json.RawMessage
	Error      string // fixed token plus redacted text
	Attempt    int
	FenceEpoch uint64
	Yields     int
	// ClaimDone is Done as it stood when the current attempt was claimed, and
	// Stalls counts the consecutive restarts that interrupted an attempt which
	// moved Done no further than that: the restart guard's inputs (resume.go).
	// A restart that interrupts a run which made progress is not a crash loop,
	// so it resets Stalls; only Stalls reaching core.tasks.max_attempts fails
	// the run restart_loop. A queued run is never claimed, so restarts while it
	// waits touch neither. Both decode zero on a record written before they
	// existed (codec.JSON, version 1).
	ClaimDone int `json:",omitempty"`
	Stalls    int `json:",omitempty"`
	// FinishOnly marks a run whose next attempt leases no work and runs only
	// its definition's Finish (a Batch) or AfterApply (a Fixer) over the
	// stored ledger and marks: the third decision on an awaiting_decision run,
	// "finish without resuming" (HEAD: RunRecord.FinishOnly,
	// internal/books/store/iface_ops_v3.go). Set by Decide(DecideFinish);
	// cleared by Decide(DecideResume) and when the run ends. Stored with the
	// rest of the record (codec.JSON, version 1): a row written before the
	// field existed decodes with it false.
	FinishOnly bool
	// CancelReach is the verdict of the cancel that ended or is ending this run:
	// which of the runs it enqueued the cancel's caller may take down with it
	// (F5-18 C6). Written by the executor in the same move as the cancel, and
	// copied onto each descendant the cascade ends, so the dispatch guard and the
	// boot pass, which have no caller, judge a late or orphaned child by the
	// original caller's authority. nil: no cancel recorded one (a run that was
	// never canceled, or a row written before the field existed, which decodes nil
	// with no migration; codec.JSON, version 1) and nothing cascades from it
	// without a live caller to ask.
	CancelReach *CancelReach
	Seq         RunSeqs // per-run numbering of events, intents and log lines (DATA-19)
	// Origin records which executor-established origin staged the run, for audit
	// and for a child's start rule: "schedule", "outbox" or "child:<parent run>"
	// (empty: a person's, an API key's or a module client's start, or a run
	// written before the field existed). The executor alone sets it, inside the
	// start's own batch; no StartRequest field reaches it. It is stored with the
	// rest of the record (codec.JSON, version 1) and decodes empty on an older row.
	// The importer refuses a record that names one, but a restored store carries
	// its rows as they were, so the executor never reads it as a grant by itself: a child of the run takes the SystemStart
	// exemption only when the run's Origin is a system origin AND the run's actor
	// is the system actor of the kind's own module AND the kind carries the flag
	// (permitStart). Origin is a record and one input to that rule, not authority.
	Origin string
	// Window is the maintenance window a start asked to wait for
	// (StartRequest.Window), and WindowReleased that a run of the window let it go
	// ahead. Both decode empty on an older row (codec.JSON, version 1).
	Window         string `json:",omitempty"`
	WindowReleased bool   `json:",omitempty"`
	// WindowChecked is, for a window run (WindowKind) that a caller with a checker
	// started, the member kinds permitWindow checked that caller's own grants
	// against at the window's start: the members the person may start. The
	// scheduler's own start of a window records none (its members take the
	// schedule's origin). A member started from the window run takes its kind's
	// Perms.SystemStart only when it is listed here, so a flagged member the person
	// was not checked for (one that joined after the start) is judged on Start like
	// any system start without an origin, and a record written before the field
	// existed decodes it empty: its members FAIL CLOSED. The executor alone sets
	// it, inside the start's own batch; no StartRequest field reaches it. It is
	// stored with the rest of the record (codec.JSON, version 1), and the importer
	// refuses a record that names one. Like Origin it is a record and one input to
	// the start rule, not authority by itself: the run's actor must also be the
	// system actor of the kind's own module and the kind must carry the flag and a
	// Schedule (admitsSystemStart).
	WindowChecked []Kind `json:",omitempty"`
	// ChildrenChecked is, for a run a person (or an API key) started, the kinds in
	// the transitive closure of the run's Enqueues whose Start requirement that
	// starter's own checker held at the start, and the executor trusts it for one
	// thing only: letting permitStart skip the module system actor's start
	// requirement for exactly those kinds when the run or a descendant of it
	// rc.Enqueues them. A run enqueued from such a run inherits its parent's list
	// unchanged; a run no person started, and a record written before the field
	// existed, has none, so nothing is skipped (fail closed). The executor alone
	// writes it, in stageStart (computed at a person's start, inherited at a
	// child's), and no StartRequest field or API reaches it; the importer refuses a
	// record that names one. A restored store carries its rows as they were. The restore
	// sweep that would drop or set aside every non-terminal run before the
	// dispatcher starts does not exist yet (it is built separately, tracked by the
	// todo.d entry "RESTORE-SWEEP-CHECKED-LISTS"), so until it lands a stored list on
	// a restored non-terminal run would act as it was recorded. Only startAttempt
	// reads the stored field (into the run's context); childReach (inheritance) and
	// permitStart (the rule) read that context copy. Every site is pinned by the
	// executor's TestChildrenChecked_ReadersArePinned.
	//
	// A member of a person-started window run is started by the window run as the
	// module's system actor, so it carries no list of its own (childReach is empty
	// for a system actor) and its declared children are judged by the module reach
	// rule alone. No books kind is in that position today.
	ChildrenChecked []Kind `json:",omitempty"`
	// Grants is a digest of the permission set the run was started under: the
	// starter's checker's concrete scopes at the start, sorted and hashed ("" when
	// the start carried no checker, which is a system, outbox or schedule start
	// and a record written before the field existed). A child of a run inherits its
	// parent's. The executor alone writes it, in stageStart, and the only reader is
	// the fold rule (stageFold), which compares it so that DedupePolicy.SameActorOnly
	// means what its doc says: the same actor AND the same permission set (HEAD's
	// sameActorAndPermissions). It is never read as authority, only compared; the
	// importer refuses a record that names one.
	Grants string `json:",omitempty"`
}

// CancelReach is which runs a cancel may take down with the run it canceled: the
// descendants of the kinds in Kinds, or of every kind when All (a kernel-internal
// cancel, which no caller's checker limits), and only those whose Actor is Actor,
// the canceled run's own (a child inherits it, so a descendant with another one
// was not enqueued by the run). Kinds is the set of registered kinds the caller
// could cancel when it canceled, sorted. A kind not in it, including one
// registered later, is out of reach.
type CancelReach struct {
	All   bool
	Kinds []Kind
	Actor Actor
}

// RunSeqs is a run's per-page sequence counters.
type RunSeqs struct{ Event, Intent, Log uint64 }

// Expect is the compare-and-set precondition of a transition (5T.7).
type Expect struct {
	State      RunState
	Attempt    int
	FenceEpoch uint64
}

// RunStore persists runs. Every write method that takes b STAGES into the
// caller's *storage.Batch: the implementation binds its own handle to b
// (participant binding, 05-storage §5S.3.2), so one commit carries a run row
// together with a clock advance, an outbox cursor (05-events 5E.4), an
// idempotency record or a notification (OnTerminal, 5T.4). The exceptions
// are Prune and ReplaceRows: maintenance-class methods that commit their own
// chunked batches and never join a multi-owner commit (COR5-12, DATA9-7).
// Every caller that builds such a batch builds it inside Executor.WriteRuns or
// Stager.WriteRuns, which commits it (5T.7, R9-1).
// That batch is indexed (Keyspace.NewIndexedBatch, or a participant's
// indexed batch), so a later read of a build sees an earlier write of the
// same build: a method that reads before it writes refuses a plain batch
// with ErrBatchNotIndexed, because GetForUpdate through a plain batch reads
// only the committed state and the commit would lose the earlier write.
//
// No write may land on a run that changed since it was read: a progress tick
// cannot revert a cancel, and a chunk-ledger commit cannot land on a run that
// went terminal (HEAD's closed-ledger rule). The store guarantees it at commit
// (R6-1, DATA6-1, R7-3): Insert stages Expect(absent) on the run's guard key
// c/tasks/run/<id>; every other method that stages a write derived from a run
// it read — Transition, Progress, SaveCheckpoint, SaveChunk, MarkRow, Strike,
// AppendEvent, AppendIntent, PutItem, AppendLog, Delete — stages GetForUpdate
// on it, and Debounce on its bucket; the run's other keys carry no Expect of
// their own and are written only in a batch that carries the guard Expect
// (5T.6.1). Insert and Transition return ErrRunConflict at staging when their
// read no longer matches want; they never commit, so they never retry:
// WriteRuns re-runs build-and-commit under RetryOnConflict, which re-stages
// every participant (COR8-7), and every other write follows 5T.7's drop rule.
type RunStore interface { //nolint:interfacebloat // spec-mandated SDK interface (05-tasks 5T.3.13), frozen by the API-stability gate
	// Runs, queue, census, history.
	NewID(ctx context.Context) (RunID, error)
	Insert(ctx context.Context, b *storage.Batch, r RunRecord) error // record + queue entry + indexes
	Get(ctx context.Context, id RunID) (RunRecord, error)            // ErrRunNotFound, ErrRunMalformed
	// Transition: ErrRunConflict at staging when its read no longer matches
	// want. A commit conflict while want still matches is retried by
	// WriteRuns, which re-stages the whole batch (5T.7, R7-3, COR8-7).
	Transition(ctx context.Context, b *storage.Batch, id RunID, want Expect, next RunRecord) error
	Progress(ctx context.Context, b *storage.Batch, id RunID, done, total int, current string) error
	Queued(ctx context.Context) iter.Seq2[RunRecord, error]           // dispatch order: priority, then enqueue time
	Unfinished(ctx context.Context) iter.Seq2[RunRecord, error]       // the resume sweep's input
	List(ctx context.Context, q RunQuery) iter.Seq2[RunRecord, error] // includes terminal history, in RunFilter order
	Counts(ctx context.Context) (map[RunState]int64, error)           // derived from the state index (5T.6.1)

	// Per-run pages: transition trail, Preview intents, item outcomes, log.
	AppendEvent(ctx context.Context, b *storage.Batch, id RunID, seq uint64, e RunEvent) error
	AppendIntent(ctx context.Context, b *storage.Batch, id RunID, seq uint64, w Write, c []Change) error
	PutItem(ctx context.Context, b *storage.Batch, id RunID, key string, o ItemOutcome) error
	AppendLog(ctx context.Context, b *storage.Batch, id RunID, seq uint64, l LogLine) error
	Pages(ctx context.Context, id RunID, q PageQuery) iter.Seq2[PageEntry, error]

	// Resume state: checkpoints, the Batch/Fixer chunk ledger and item-key
	// snapshot, Fixer rows and their applied marks.
	SaveCheckpoint(ctx context.Context, b *storage.Batch, id RunID, name string, v []byte) error
	Checkpoint(ctx context.Context, id RunID, name string) ([]byte, bool, error)
	SaveChunk(ctx context.Context, b *storage.Batch, id RunID, c Chunk) error
	Chunks(ctx context.Context, id RunID) iter.Seq2[Chunk, error]
	// ReplaceRows makes the run's rows whose IDs begin with prefix exactly the
	// n rows at(0)..at(n-1) (a Fixer plan's rows, a result's class lists):
	// it clears that prefix, then writes the rows in bounded batches that it
	// commits itself (maintenance class, like Prune; HEAD's
	// ReplaceOpRowsPrefix contract, DATA9-7). An empty prefix is refused; n == 0
	// only clears. It is not atomic across batches: a caller that fails clears
	// its prefix again, and a reader checks the row count its summary
	// recorded. Each batch carries the run's guard GetForUpdate and HEAD's
	// closed-ledger rule (refused once the run is terminal). Never called
	// inside WriteRuns.
	ReplaceRows(ctx context.Context, id RunID, prefix string, n int, at func(i int) (Row, error)) error
	Rows(ctx context.Context, id RunID) iter.Seq2[Row, error]
	MarkRow(ctx context.Context, b *storage.Batch, id RunID, rowID string) error
	// Marks yields the row IDs of a run's applied-row marks in row-ID order:
	// the resume evidence of an apply run, which re-applies only unmarked rows.
	Marks(ctx context.Context, id RunID) iter.Seq2[string, error]

	// Debounce buckets and watchdog strikes.
	// A d with a zero First deletes the bucket (a flush), unless it names
	// FlushIfRev, which makes the delete conditional (ErrDebounceChanged).
	Debounce(ctx context.Context, b *storage.Batch, d DebounceBucket) error
	DebounceBuckets(ctx context.Context) iter.Seq2[DebounceBucket, error]
	Strike(ctx context.Context, b *storage.Batch, id RunID, s Strike) error
	Strikes(ctx context.Context, id RunID) iter.Seq2[Strike, error] // in the order staged; the watchdog's input

	// Delete stages the removal of one run and every record it owns (row,
	// queue entry, indexes, pages, checkpoints, chunks, rows, errors); only
	// Client.Discard calls it, inside WriteRuns, after the executor has
	// refused an active run (FIN12-3). ErrRunNotFound; ErrRunActive when the
	// run is not terminal.
	Delete(ctx context.Context, b *storage.Batch, id RunID) error

	// Requires stamps: when a kind last completed for a subject.
	Stamp(ctx context.Context, b *storage.Batch, subject entity.Ref, k Kind, at time.Time) error
	Stamped(ctx context.Context, subject entity.Ref, k Kind) (time.Time, bool, error)

	// Maintenance: commits its own batches (above); a row is deleted only as
	// read, terminal (an Expect on the row). Called by core.tasks.prune (5T.10).
	Prune(ctx context.Context, before time.Time, limit int) (deleted int, err error) // terminal runs only, chunked
}

// RowPutter is an optional RunStore capability implemented by NativeStores.
// PutRow stages one insert or replacement by row ID in the caller's indexed
// batch. It refuses an empty ID, Data larger than MaxRowDataBytes, and a
// terminal run (ErrRunConflict). Other rows and marks are unchanged.
type RowPutter interface {
	PutRow(ctx context.Context, b *storage.Batch, id RunID, r Row) error
}

// RunRow is one stored row with the run it belongs to, as RowsBySubject
// yields it. Created is the run's creation time, the index's order.
type RunRow struct {
	Run     RunID
	Kind    Kind
	Created time.Time
	Row     Row
}

// SubjectRowQuery selects rows by one of their Subjects.
type SubjectRowQuery struct {
	// Subject's Module and Kind are required. An empty ID selects every
	// subject of that entity kind.
	Subject entity.Ref
	// Kinds keeps rows of runs of these kinds; empty keeps every kind.
	Kinds []Kind
	// Latest keeps only the first row RowsBySubject would yield for each
	// subject: a row of its newest run that passes Kinds and the view.
	Latest bool
}

// ErrSubjectIndexIncomplete: the store's rows-by-subject index does not yet
// hold every stored row (RebuildSubjectIndex has not run on it), so the
// caller must read the rows another way.
var ErrSubjectIndexIncomplete = errors.New("tasks: the rows-by-subject index is not complete")

// SubjectIndex is an optional RunStore capability implemented by
// NativeStores (G3 of docs/plans/2026-12-side-records-to-core.md). Every row
// write (PutRow, ReplaceRows, Importer.RunData) files the row under each of
// its Subjects in the same batch, and Delete and Prune remove the entries
// with the run.
//
// RowsBySubject yields the rows filed under q.Subject: subject by subject in
// descending ID order when q.Subject.ID is empty, and within a subject the
// newest run first (by RunRecord.Created), then row ID descending. A row of
// a run that no longer reads, of another kind or that accept refuses is
// skipped, and so is an entry whose row no longer lists the subject. accept
// may be nil. Until RebuildSubjectIndex has completed on the store, it yields
// only ErrSubjectIndexIncomplete: rows written before the index existed are
// not in it.
//
// RebuildSubjectIndex clears the index and files every stored row again,
// then marks the index complete. It is for a time no other writer touches
// the store (a boot step), and only a step that also raises the store level
// may run it: an older build writes rows without index entries, so a
// complete mark must never be readable by one.
type SubjectIndex interface {
	RowsBySubject(ctx context.Context, q SubjectRowQuery, accept func(RunRecord) (bool, error)) iter.Seq2[RunRow, error]
	RebuildSubjectIndex(ctx context.Context) error
}

// KindCounter is an optional capability of a RunStore: Counts split by kind,
// the runs of each kind in each state, derived from the kind and state
// indexes. It is its own interface, found by type assertion, so a RunStore
// outside this module keeps compiling; NativeStores implements it. A reader
// that must count only the runs a caller may view (the executor's census,
// F5-18 reach R2) decides visibility once per kind from it, and refuses when
// the store has none, never falling back to the raw Counts. A run created
// while it scans may be left out.
type KindCounter interface {
	CountsByKind(ctx context.Context) (map[Kind]map[RunState]int64, error)
}

// TimelineLister is an optional capability of a RunStore: the runs of a
// Client.Timeline query, read through the state and done indexes, so a window
// costs the runs in it and not the whole history. It is its own interface, found
// by type assertion, so a RunStore outside this module keeps compiling;
// NativeStores implements it.
//
// TimelineRuns yields the runs that match q and whose kind accept takes, in
// List's order, at most q.Limit of them (clamped as RunFilter.Limit). accept is
// applied before the limit, so runs it refuses never crowd out the others. A row
// that does not decode yields ErrRunMalformed and the walk goes on if the
// consumer does. ASSUMPTION: a run is created no later than it finishes; one
// stored the other way round (a clock set back while it ran) may be left out of
// a full page.
type TimelineLister interface {
	TimelineRuns(ctx context.Context, q TimelineQuery, accept func(Kind) bool) iter.Seq2[RunRecord, error]
}

// Clock is one scheduled kind's durable clock (5T.3.8).
type Clock struct {
	LastDue, LastFire, LastRun time.Time
	Missed                     int
	GateClosedAt               time.Time
	ScheduleHash               string
}

// ClockStore persists schedule clocks.
type ClockStore interface {
	Get(ctx context.Context, k Kind) (Clock, bool, error)
	// Advance stages next if the stored clock still equals prev (absent when
	// had is false), checked at commit; otherwise ErrClockConflict.
	Advance(ctx context.Context, b *storage.Batch, k Kind, prev Clock, had bool, next Clock) error
}

// Pause is the executor's operator pause marker (Executor.PauseAs/UnpauseAs, Client.Pause/Unpause).
type Pause struct {
	Reason string
	By     Actor
	At     time.Time
}

// PauseStore persists the pause marker.
type PauseStore interface {
	Get(ctx context.Context) (Pause, bool, error)
	Set(ctx context.Context, b *storage.Batch, p *Pause) error // nil clears
}

// StandDown is the persisted marker of one live stand-down hold (5T.3.7). It
// exists only so that the next boot can tell that a holder died mid-work:
// the resume sweep then leaves the runs it quiesced interrupted_quiesced for
// that boot (HEAD's boot consult, the v2 registry's resume.go:45-60).
type StandDown struct {
	Key      Key
	Holder   RunID
	Quiesced []RunID
	Expires  time.Time // lease expiry when last staged
}

// StandDownStore persists stand-down markers (MOD6-4).
type StandDownStore interface {
	List(ctx context.Context) iter.Seq2[StandDown, error]
	Set(ctx context.Context, b *storage.Batch, key Key, s *StandDown) error // nil clears
}

// RunEvent is one transition of a run's state trail (v3 Transition minus its
// seq, which the page key carries). Fields coined by F2-01.
type RunEvent struct {
	From, To   RunState
	Event      string // claim | complete | fail | cancel | quiesce | interrupt | resume | decide | ...
	Reason     string // stop / wait / interrupted reason token
	Attempt    int
	FenceEpoch uint64
	Actor      *Actor // set for an actor-driven transition (cancel, decide, approve)
	At         time.Time
}

// ItemOutcome is a failed or skipped item of a run (v3 ItemOutcome).
type ItemOutcome struct {
	Key     string // item key or label
	Outcome string // failed | skipped:<reason>
	Error   string
	Chunk   int
}

// LogLine is one line of a run's log (v3 LogLine).
type LogLine struct {
	At      time.Time
	Level   string // info | warn | error
	Message string
	Fields  map[string]string
}

// PageKind names one of a run's pages. Coined by F2-01.
type PageKind uint8

const (
	PageEvents  PageKind = iota + 1 // c/tasks/page/<run_id>/evt/
	PageIntents                     // c/tasks/page/<run_id>/intent/
	PageItems                       // c/tasks/page/<run_id>/item/
	PageLog                         // c/tasks/page/<run_id>/log/
)

// PageQuery selects entries of one page of a run. Fields coined by F2-01.
type PageQuery struct {
	Page    PageKind
	After   string // keyset cursor: PageEntry.Key of the last entry read; "" = from the start
	Limit   int    // 0 = 100; above 1000 clamped to 1000
	Outcome string // PageItems only: an Outcome prefix ("skipped" matches every skipped:<reason>); "" = all
}

// PageEntry is one entry of a run's page; the field matching Page is set.
// Fields coined by F2-01.
type PageEntry struct {
	Page    PageKind
	Key     string // the entry's cursor (its seq, or an item's key)
	Seq     uint64 // events, intents and log lines
	Event   RunEvent
	Write   Write    // PageIntents
	Changes []Change // PageIntents
	Item    ItemOutcome
	Log     LogLine
}

// Chunk is one chunk of a Batch/Fixer run's ledger and item-key snapshot.
// Fields coined by F2-01.
type Chunk struct {
	N        int      // chunk number
	Keys     []string // Snapshot: the chunk's frozen item keys, in order
	First    string   // AppendOnly: the completed key range
	Last     string
	Complete bool
	Done     int64
	Failed   int64
	Skipped  int64
	Counters map[string]int64
	At       time.Time
}

// DebounceBucket is one kind's pending debounced starts (v2 Batchable).
// Fields coined by F2-01.
type DebounceBucket struct {
	Kind     Kind
	Bucket   string // the bucket within the kind ("" = the kind's one bucket)
	Subjects []entity.Ref
	Params   json.RawMessage
	First    time.Time // first arrival: MaxWait counts from here
	Last     time.Time // latest arrival: Window counts from here

	// Rev is the bucket's revision: 1 when it is first stored, and one more on
	// every merge into it, whatever the merge carries (an arrival with the same
	// Last as the stored one still changes it). The store owns it: a bucket
	// staged by a caller has its Rev set by the store, and a bucket stored
	// without one (before revisions existed) reads as 1. Reads return it so a
	// flush can name what it read.
	Rev uint64

	// FlushIfRev, on a flush (a zero First), makes the delete conditional: the
	// bucket is deleted only if its stored Rev is still this, else nothing is
	// deleted and the call returns ErrDebounceChanged. The comparison is read
	// through the batch under the guard that fails the commit if the bucket
	// changes afterwards, so a bucket merged into after the caller read it is
	// never deleted by what the caller decided from that read. Zero (and a
	// non-flush) means unconditional. Not stored.
	FlushIfRev uint64
}

// Strike is one watchdog strike (v2 op_strikes). Fields coined by F2-01.
type Strike struct {
	Kind   string // stuck | never_reported | uncheckpointed | infinite_restart
	Detail string
	At     time.Time
}

var (
	ErrRunNotFound = errors.New("tasks: run not found")
	// ErrRunMalformed: a stored run row, or a record about to be stored, is
	// not a usable run: the row does not decode, the record under a run's key
	// names another run's ID, a page entry does not decode, or a record fails
	// the store's validation (no kind, an unknown state, a terminal run
	// without a finish time). It is a fact about the data, not a storage
	// failure: a caller that walks many runs counts such a row and goes on.
	ErrRunMalformed  = errors.New("tasks: run row is malformed")
	ErrRunConflict   = errors.New("tasks: run changed since read")
	ErrClockConflict = errors.New("tasks: schedule clock changed since read")
	// ErrRunActive: Discard of a run that is not terminal or that a live
	// worker holds (409; FIN12-3).
	ErrRunActive = errors.New("tasks: run is active")
	// ErrBatchNotIndexed: a method that reads before it writes was handed a
	// batch that is not indexed (see RunStore).
	ErrBatchNotIndexed = errors.New("tasks: batch is not indexed")
)

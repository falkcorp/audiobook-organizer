// file: internal/operations/registry/types.go
// version: 2.20.2
// guid: d4e5f6a7-b8c9-0d1e-2f3a-4b5c6d7e8f9a
// last-edited: 2026-12-12

// Package registry provides the UOS-02 in-memory OperationDef registry,
// dispatcher, and in-process worker pool. See
// docs/development/writing-a-plugin.md for how ops are defined; the planned
// redesign is in docs/proposals/2026-10-holistic/05-operations-v3.md.
package registry

import (
	"context"
	"encoding/json"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
)

// OperationDef is the static registration of a unit of async work.
// All fields match the spec §1 contract exactly.
type OperationDef struct {
	// Identity. Required.
	ID          string // globally unique, e.g. "acoustid.fingerprint-extract"
	Plugin      string // owning plugin, e.g. "acoustid"
	DisplayName string // human-readable, shown in UI
	Description string // 1-2 sentences for the plugin detail panel

	// FormerIDs lists every ID this def was registered under before a rename.
	// Optional; a def that was never renamed leaves it nil.
	//
	// An op ID is not only a code identifier: it is persisted in operations_v2
	// rows (which resume and retry look up on restart), in op_definitions_v2,
	// in activity-log attrs, and it is typed by hand into POST
	// /operations/v2 {def_id}, scripts and bookmarks. Renaming ID alone would
	// orphan every one of those. RegisterOp records each former ID as an alias,
	// and every place an ID enters the registry resolves aliases to this def
	// (see aliases.go), so the old spelling keeps working everywhere while new
	// rows are written under ID.
	//
	// Keep the rename and its FormerIDs entry in the same change: the guard
	// test in internal/server (TestOpIDs_NoRenameWithoutAlias) fails when an ID
	// that used to be registered stops resolving. Never remove an entry that
	// may still appear in a stored row.
	FormerIDs []string

	// Execution. Required.
	Run             func(ctx context.Context, params json.RawMessage, reporter Reporter) error
	DefaultPriority Priority // PriorityLow | PriorityNormal | PriorityHigh

	// Cancellation. Required.
	Cancellable bool // false = registry's Cancel API rejects; true = ctx.Done() honored

	// Isolation. Required.
	Isolate bool          // true = subprocess; false = in-process goroutine
	Timeout time.Duration // 0 = use defaults (120m in-process, 6h subprocess); cap 24h

	// Resumability. Required (no default — must be explicit).
	ResumePolicy ResumePolicy // ResumeRestart | ResumeRequeue | ResumeDrop | ResumeAsk

	// Watchdog. Optional.
	// MinCheckpointInterval is the maximum gap between Checkpoint calls before a
	// strike is written. Only meaningful when ResumePolicy == ResumeRestart.
	// Zero means "use default 60s".
	MinCheckpointInterval time.Duration
	// ProgressTimeout is the maximum gap between UpdateProgress calls before the
	// op is considered stuck and its context is canceled.
	// Zero means "use default 5m", except when Liveness is LivenessNone, where
	// RegisterOp requires an explicit non-zero value.
	ProgressTimeout time.Duration

	// Liveness declares how this op keeps the watchdog informed. There is no
	// valid zero value: RegisterOp rejects LivenessUnspecified, so an op cannot
	// be registered without its author answering the question. See LivenessMode.
	Liveness LivenessMode
	// ProgressFlushInterval controls how often the lazy background goroutine
	// persists the in-memory progress clock to the DB for crash-recovery
	// observability. Zero or negative → default 30s. Greater than 5m → capped
	// at 5m. Synchronous overrides this (no background flush needed).
	ProgressFlushInterval time.Duration
	// Synchronous, if true, writes last_progress_at to the database on every
	// UpdateProgress call (legacy behaviour). Zero-value = false = in-memory
	// atomic clock with lazy periodic DB flush.
	Synchronous bool

	// NoWarmupWait exempts this def from the startup warmup hold. By default the
	// dispatcher keeps a queued run of this def back (up to
	// WarmupWaitTimeout) until the store has finished warming its
	// in-memory read layer after a restart, so it does not run against the slow
	// fallback read path. Set this only on a USER-TRIGGERED def that finishes in
	// seconds: a person is watching it, and waiting a couple of minutes for a
	// seconds-long action is worse than running it on the slow path.
	NoWarmupWait bool

	// Concurrency. Required.
	// ConcurrencyKey: ops with same non-empty key serialize; empty = no serialization.
	ConcurrencyKey string

	// DedupeQueuedRuns makes an enqueue reuse an already queued/running op for
	// this def REGARDLESS of params. Default false: an enqueue only dedupes when
	// its marshalled params are byte-identical to the active op's, so a request
	// carrying a different selection queues a second run instead of being
	// silently dropped (prod, 2026-08-21: approving more books while
	// metadata.batch-apply-cached ran discarded the new book_ids and reported
	// success). Cron-scheduled defs (Schedule != nil) already dedupe on def id
	// alone without setting this — see EnqueueOp. Set this only for a def whose
	// params legitimately vary between runs that must NOT both happen.
	DedupeQueuedRuns bool

	// DedupeSameActorOnly makes the ConcurrencyKey dedupe reuse an active op only
	// when it was started by the same account with the same permission set as
	// the new request (ActorUserID and ActorPermissions); a request from anyone
	// else queues its own run, which Gate 3 serializes behind the first. Set it
	// for a def whose run is capped to the identity that started it (the
	// diagnostics export, narrowed to what its requester may read), where
	// handing one requester another's run gives the wider caller a narrowed
	// result or the narrower one a refusal. Default false: every other def keeps
	// the dedupe described above. It does not widen what is folded: the params
	// rule (or DedupeQueuedRuns, or Schedule) still has to match as well.
	DedupeSameActorOnly bool

	// StartPrecondition, when set, is asked by EnqueueOp before anything is
	// queued whether this request may start the definition at all (see
	// StartPrecondition). It is the one place for a refusal that every route to
	// EnqueueOp must make, such as "this operation cannot be started while the
	// server is in a mode that leaves it no account to run for". A refusal
	// (a *StartRefusedError) enqueues nothing. Nil asks nothing.
	StartPrecondition StartPrecondition

	// MergeQueuedParams may merge a new request into an existing QUEUED run of
	// this definition. It is never called for a running or dispatcher-claimed
	// run. Returning false preserves the normal separate-queue behavior.
	MergeQueuedParams func(existing, incoming json.RawMessage) (json.RawMessage, bool, error)

	// SummarizeQueued reports how much work a run is holding while it is still
	// QUEUED, so the UI can say how big a pending operation is before it starts.
	// Optional; a nil hook leaves the progress columns zero, which is what every
	// def did before this existed.
	//
	// The registry calls it at every moment a queued row's work can change, and
	// nowhere else: the three paths that CREATE a queued row (EnqueueOp, the
	// ResumeRequeue that replaces an interrupted run with a fresh one, and the
	// batch flush that turns a bucket of subjects into one op), a successful
	// MergeQueuedParams that unions new work into an existing row, and the
	// ResumeRestart that puts an interrupted run back on the queue with its
	// params rewritten to the unfinished tail. That is why this is a hook and
	// not a periodic refresh: the count is exact at every point it can differ,
	// and a timer would only ever be a late approximation of the same events.
	//
	// It runs while the registry holds r.mu on the merge path, so it must be
	// pure: decode params, count, return. No store calls, no locks, no I/O.
	// Returning (0, 0, "") writes nothing.
	SummarizeQueued func(params json.RawMessage) (done, total int, message string)

	// MaxConcurrent is set on the Plugin, not the OperationDef (spec §1).
	// Per-plugin caps are tracked in Registry.pluginMax via SetPluginMaxConcurrent.

	// Inputs. Optional.
	// ParamsSchema, if set, is the JSON Schema of the params. Only the v3
	// start route (POST /api/v3/ops/.../runs, opsv3.StartRun) validates
	// params against it before enqueue; EnqueueOp and the v1 trigger route
	// do not check it.
	ParamsSchema *json.RawMessage

	// Preview declares the params key that makes a run write nothing
	// (dry_run, apply or live) and the params type the Run decodes it into. The
	// zero value means no preview: /api/v3/ops then starts the op only with
	// an explicit mode "live" and never writes a mode key into its params.
	// Declare it only when the Run really gates every write on that key; see
	// PreviewSpec.
	Preview PreviewSpec

	// Permissions. Optional.
	Permissions  []auth.Permission // user perms required to trigger via API
	Capabilities []Capability      // system capabilities the op needs
	RunsAs       ActorMode         // ActorContext (default) | ActorSystem

	// Scheduling. Optional.
	Schedule *string // cron expression; if set, registry runs on this schedule

	// Triggers. Optional.
	Triggers []EventSubscription // event names this op fires on

	// Dependencies. Optional.
	DependsOn []string // op def IDs that must NOT be running for this op to start

	// Write/read sets. Optional (2026-08-07 owner design: "we declare what it
	// does and then the system automatically won't schedule two things" that
	// mutate the same data).
	//
	// Writes declares which logical tables this op mutates. The dispatcher's
	// write-set conflict gate (Gate 3b, dispatcher.go) refuses to START an op
	// whose Writes overlap the Writes of any currently RUNNING op — the op
	// stays queued and dispatches when the conflicting op finishes, exactly
	// like the ConcurrencyKey gate. Granularity is deliberately table-level,
	// not field-level: prod writes are whole-row read-modify-write
	// (GetBookByID → mutate → UpdateBook carries every field), so two ops
	// touching DISJOINT fields of the same table still silently lose fields
	// when interleaved. Motivating incident: acoustid.backfill running
	// concurrently with maintenance.repair-transcribe-status on the same Book
	// rows (2026-08-07), hand-serialized by watching journalctl.
	//
	// Empty Writes = declares nothing = the gate skips this op entirely
	// (today's behaviour), so rollout is incremental and undeclared ops are
	// unaffected in both directions.
	Writes []Resource

	// Reads declares which logical tables this op reads at whole-table scale.
	// Declared for forward compatibility (a v2 gate may defer writers while a
	// full-table reader runs); v1 enforces Writes∩Writes only and does not
	// consult Reads.
	Reads []Resource

	// Requires are standing prerequisites evaluated before every enqueue of this op.
	// Unlike DependsOn (which means "must NOT run concurrently"), Requires means
	// "these must be SATISFIED first". Op-completed requirements only in M1;
	// field-set (M2) extends the same machinery. An op without Requires behaves
	// exactly as today — no new branches are entered.
	Requires []Requirement

	// Batching. Optional (M3).
	//
	// When Batchable is true, EnqueueOp does NOT immediately create an OperationV2Row.
	// Instead the call's subject is added to a per-op-type in-memory + journaled bucket
	// and a debounce timer is (re-)armed. When the timer fires, one OperationV2Row is
	// created whose params carry all collected subjects as {"subjects":[...]}.
	//
	// Return contract: EnqueueOp for a batchable op returns ("", nil) — there is no
	// op ID yet; the ID is assigned at flush time. Callers that need the resulting op
	// ID should subscribe to the op.created event (once that bus is wired) or use a
	// polling scan. All existing callers either ignore or log the returned ID, so this
	// is safe.
	//
	// Requirement gating: per-enqueue WithRequires cannot be journaled in the bucket
	// (the store method receives only the subject). Requirement evaluation at dispatch
	// uses OperationDef.Requires only. M4 consumers (e.g. dedup.check-book) must
	// therefore declare their requirements on the OperationDef, not per-enqueue.
	Batchable bool

	// BatchWindow is the debounce window: the timer is reset to BatchWindow from the
	// last arrival, but capped so the first flush never waits past BatchMaxWait.
	// Zero with Batchable=true uses defaultBatchWindow (5s).
	BatchWindow time.Duration

	// BatchMaxWait is the hard cap on how long subjects can accumulate before a
	// flush is forced even under a steady trickle of new arrivals.
	// Zero with Batchable=true uses defaultBatchMaxWait (60s).
	BatchMaxWait time.Duration

	// Phases. Optional, for fine-grained resume.
	Phases []Phase // if set, registry tracks phase progress for resume

	// NotifyLevel controls where this op appears. Default (0) = NotifyAlert:
	// shows in the bell badge and the activity timeline. NotifyActivity: shows
	// in the activity timeline only — use for background/single-book ops that
	// don't need to interrupt the user.
	NotifyLevel NotifyLevel
}

// ResumePolicy controls what happens when the server restarts with an
// in-flight run. ResumeUnspecified is forbidden; RegisterOp rejects it.
type ResumePolicy int

const (
	ResumeUnspecified ResumePolicy = iota // forbidden — registry refuses registration
	ResumeRestart                         // reload last checkpoint, call Run again
	ResumeRequeue                         // re-run from zero (idempotent ops only)
	ResumeDrop                            // abandon on restart, mark interrupted_dropped
	ResumeAsk                             // surface in UI, wait for user choice
)

// LivenessMode declares how an operation keeps the watchdog informed that it
// is still making progress. LivenessUnspecified is forbidden; RegisterOp
// rejects it, exactly as it rejects ResumeUnspecified.
//
// This field exists because "call reporter.UpdateProgress" was, until
// 2026-08-16, a convention rather than a contract. Nothing in the type system
// distinguished an op that reported from one that never touched its reporter,
// so the watchdog could not tell a wedged op from an unwired one, and both got
// the same "stuck" strike after five minutes. In 30 days of production that
// produced 44 cancellations of ops that were, in several cases, working fine.
//
// Requiring a declaration does not by itself make an op report. What it does is
// remove the option of not answering the question: a new OperationDef cannot
// reach the registry without its author stating which of these three it is, and
// the two truthful answers both leave a trail.
type LivenessMode int

const (
	// LivenessUnspecified is the zero value and is forbidden. An op that has
	// not said how it reports progress is not registerable.
	LivenessUnspecified LivenessMode = iota

	// LivenessRunItems means the op drives its work through registry.RunItems,
	// which stamps the liveness clock per item. Nothing further is required of
	// the op; this is the mode to prefer.
	LivenessRunItems

	// LivenessManual means the op calls reporter.UpdateProgress itself.
	//
	// Note that reporter.Log does NOT stamp liveness, deliberately: a spin loop
	// that logs is still a spin loop, and treating chatter as progress would
	// blind the watchdog to exactly the case it exists for. An op in this mode
	// that only logs will still be struck -- as never_reported, which names the
	// cause.
	LivenessManual

	// LivenessNone means the op does not report progress at all.
	//
	// This is the escape hatch for work that genuinely cannot be decomposed,
	// and it is deliberately the expensive answer: RegisterOp requires an
	// explicit ProgressTimeout alongside it, so the author has to choose a
	// number and defend it rather than inheriting the 5m default by silence,
	// and every op in this mode is logged at WARN on each boot so the opted-out
	// set stays visible instead of accumulating unseen.
	LivenessNone
)

// String implements fmt.Stringer for log and error output.
func (l LivenessMode) String() string {
	switch l {
	case LivenessRunItems:
		return "run_items"
	case LivenessManual:
		return "manual"
	case LivenessNone:
		return "none"
	default:
		return "unspecified"
	}
}

// Priority controls dispatch order within the global worker pool.
type Priority int

const (
	PriorityLow    Priority = 0
	PriorityNormal Priority = 1
	PriorityHigh   Priority = 2
)

// NotifyLevel controls where an operation appears in the UI.
type NotifyLevel int

const (
	// NotifyAlert is the default: shows in the bell badge and activity timeline.
	NotifyAlert NotifyLevel = 0
	// NotifyActivity shows in the activity timeline only; no bell badge.
	// Use for background or single-book ops that don't warrant interrupting the user.
	NotifyActivity NotifyLevel = 1
)

// ActorMode controls the identity under which a triggered run executes.
type ActorMode int

const (
	ActorContext ActorMode = iota // run as the user/system that triggered (default)
	ActorSystem                   // run as system regardless of caller
)

// Capability is a coarse permission an OperationDef declares it needs.
// Declared statically; lint-enforced in v1; runtime-enforced in vNext.
type Capability string

const (
	CapLibraryRead  Capability = "library.read"
	CapLibraryWrite Capability = "library.write"
	CapFilesRead    Capability = "files.read"
	CapFilesWrite   Capability = "files.write"
	CapFilesExecute Capability = "files.execute"

	CapNetworkOpenAI      Capability = "network.openai"
	CapNetworkAudible     Capability = "network.audible"
	CapNetworkOpenLibrary Capability = "network.openlibrary"
	CapNetworkGoogleBooks Capability = "network.googlebooks"
	CapNetworkITunes      Capability = "network.itunes"
	CapNetworkGeneric     Capability = "network.generic"

	CapScheduleCron  Capability = "schedule.cron"
	CapScheduleEvent Capability = "schedule.event"

	CapSubprocessSpawn Capability = "subprocess.spawn"
	CapDBMigrate       Capability = "db.migrate"
)

// Resource names a logical table an operation reads or writes, for the
// dispatcher's write-set conflict gate. Table-level granularity is deliberate:
// prod writes are whole-row (UpdateBook/UpdateBookFile carry every field), so
// field-level tracking would still miss the lost-update collisions this gate
// exists to prevent. The list mirrors the store interfaces in
// internal/books/store (BookStore, AuthorStore, ...).
type Resource string

const (
	ResBooks       Resource = "books"
	ResBookFiles   Resource = "book_files"
	ResAuthors     Resource = "authors"
	ResSeries      Resource = "series"
	ResReviewItems Resource = "review_items"
	ResEmbeddings  Resource = "embeddings"
	ResOperations  Resource = "operations"
	// ResCatalog is the author catalog (cat:* keys, database.CatalogStore).
	ResCatalog Resource = "catalog"
	// ResFingerprintIndex is the window-print band index (fpwinidx: and
	// fpwinidx_meta: keys, database pebble_store_fpwinidx.go).
	ResFingerprintIndex Resource = "fingerprint_index"
)

// EventSubscription wires an event name to a handler on the OperationDef.
// The Handler field is used by the registry's in-process event bus;
// spec §6.4's Filter field is reconciled when the event bus lands (UOS-05).
type EventSubscription struct {
	EventName string
	Handler   func(ctx context.Context, payload any) error
}

// Phase names a logical stage of an operation for fine-grained resume.
// Phase semantics (skip completed phases on restart) land in UOS-03.
type Phase struct {
	Name string
}

// Subject identifies the entity a requirement/completion is about.
// v1 subjects are book-scoped; "file" is reserved for a later milestone.
type Subject struct {
	Type string // "book" (v1); "file" reserved
	ID   string
}

// RequirementKind is the discriminator for a Requirement.
type RequirementKind string

const (
	// ReqOpCompleted requires that op-type X has completed for the subject
	// at the current dep_rev (i.e. since the subject last changed).
	ReqOpCompleted RequirementKind = "op_completed"
	// ReqFieldSet requires that a named field on the subject is non-empty.
	// Defined now for type stability; evaluated starting in M2.
	ReqFieldSet RequirementKind = "field_set"
)

// Requirement is a single prerequisite/condition for an op to become runnable.
// The Kind field selects which remaining fields are meaningful.
type Requirement struct {
	Kind        RequirementKind `json:"kind"`
	OpType      string          `json:"op_type,omitempty"`      // ReqOpCompleted: required op def ID
	Field       string          `json:"field,omitempty"`        // ReqFieldSet: subject field (M2)
	SubjectType string          `json:"subject_type,omitempty"` // override; defaults to the dependent's own subject type
	AllFiles    bool            `json:"all_files,omitempty"`    // ReqOpCompleted + book subject: require completion for ALL files of the book
}

// EnqueueOption is the function-option pattern for EnqueueOp.
type EnqueueOption func(*EnqueueOptions)

// EnqueueOptions carries optional metadata for a new operation run.
type EnqueueOptions struct {
	ParentID    string
	ActorUserID string
	// ActorAuthMethod records how ActorUserID was authenticated
	// (WithActorAuthMethod).
	ActorAuthMethod string
	// ActorPermissions is the permission set the request held, stored on the op
	// row as ActorPermissions (WithActorPermissions).
	ActorPermissions []string
	// OwnerApply marks the run as enqueued by the Repairs owner-apply handler
	// (WithOwnerApply).
	OwnerApply   bool
	TraceID      string
	SpanID       string
	ParentSpanID string
	Priority     *Priority
}

// WithParent sets the parent run ID for trigger lineage.
func WithParent(id string) EnqueueOption {
	return func(o *EnqueueOptions) { o.ParentID = id }
}

// WithActor sets the user ID of the actor triggering the run.
func WithActor(userID string) EnqueueOption {
	return func(o *EnqueueOptions) { o.ActorUserID = userID }
}

// WithActorAuthMethod records how the actor triggering the run was
// authenticated (an auth.Method string), stored on the op row as
// ActorAuthMethod.
func WithActorAuthMethod(method string) EnqueueOption {
	return func(o *EnqueueOptions) { o.ActorAuthMethod = method }
}

// WithActorPermissions records the permission set the triggering request held
// (an API key's scopes already intersected with its account's roles), stored on
// the op row as ActorPermissions. It is set only from the verified request,
// never from params. An empty set is recorded as an empty set (a non-nil empty
// slice), not as no record: a request that held nothing caps its job at
// nothing.
func WithActorPermissions(perms []string) EnqueueOption {
	return func(o *EnqueueOptions) { o.ActorPermissions = append([]string{}, perms...) }
}

// WithOwnerApply marks the run as the one the Repairs owner-apply handler
// enqueued after the owner's own same-origin click through Cloudflare Access,
// stored on the op row as OwnerApply. It is the only mark an owner grant is
// honoured under (plugins/maintenance ownerRedeemer), and it is set by that one
// handler in code: no route that takes params, and no retry, sets it, so a
// generic start that carries an owner grant in its params cannot redeem it.
func WithOwnerApply() EnqueueOption {
	return func(o *EnqueueOptions) { o.OwnerApply = true }
}

// WithPriority overrides the OperationDef's DefaultPriority for this run.
func WithPriority(p Priority) EnqueueOption {
	return func(o *EnqueueOptions) { o.Priority = &p }
}

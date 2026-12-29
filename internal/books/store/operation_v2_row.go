// file: internal/books/store/operation_v2_row.go
// guid: a1b2c3d4-e5f6-7890-abcd-ef1234567890

package store

import "time"

// OperationV2Row is one run in the shape the app's own routes and services
// read: core runs are turned into it (server's run mappers). It is never stored;
// it was the stored row of the old job system, hence the name.
type OperationV2Row struct {
	ID          string
	DefID       string
	Plugin      string
	ParentID    *string
	ActorUserID *string
	// ActorAuthMethod is how the actor was authenticated when the op was
	// enqueued (auth.Method: "cf_access", "session", "api_key", ...), set by
	// EnqueueOptions.ActorAuthMethod; "" for ops enqueued without one and for
	// every row written before 2026-10-07. Repairs owner grants are honoured
	// only in an op enqueued by a verified Cloudflare Access request.
	ActorAuthMethod string `json:",omitempty"`
	// ActorPermissions is the permission set the request that enqueued the op
	// held (an API key's scopes already intersected with its account's roles),
	// stamped by registry.WithActorPermissions and never read from params. A job
	// that runs after its request is gone (the diagnostics export) caps what it
	// reads at this set, so a narrowly scoped key does not get the whole account's
	// reach. nil means no set was recorded (an op enqueued without one, and every
	// row written before 2026-10-26); a non-nil empty slice is a recorded set
	// that held nothing, which caps the job at nothing, so the field is stored
	// without omitempty and the two read back differently (null and []).
	ActorPermissions []string
	// OwnerApply is true only for an op the Repairs owner-apply handler enqueued
	// before applies were runs of the fixer's own kind; nothing sets it now.
	OwnerApply        bool `json:",omitempty"`
	TraceID           string
	SpanID            string
	ParentSpanID      *string
	Status            string
	Priority          int
	ProgressCurrent   int
	ProgressTotal     int
	ProgressMessage   string
	CurrentPhase      *string
	Params            string
	ErrorMessage      *string
	ResultData        *string
	QueuedAt          time.Time
	StartedAt         *time.Time
	CompletedAt       *time.Time
	LastProgressAt    *time.Time
	LastCheckpointAt  *time.Time
	HighWaterProgress int
	ResumeCount       int
	// ManualRetryCount counts operator-initiated same-row retries of this run
	// (Retry on an interrupted row). A manual retry never increments
	// ResumeCount; it records ResumeCountAtManualRetry = ResumeCount instead,
	// and the boot-loop guard (registry checkInfiniteRestart) counts only the
	// AUTOMATIC restarts since then. Zero values on old rows keep the old
	// predicate exactly.
	ManualRetryCount         int
	ResumeCountAtManualRetry int
	// UOS dependency-scheduling fields (Task 2). Zero values on old rows are safe.
	SubjectType    string // e.g. "book" — the entity this op acts on
	SubjectID      string // opaque ID of the subject
	Requirements   string // JSON array of Requirement objects ([]registry.Requirement)
	ReqSnapshotRev uint64 // dep_rev at the time the requirements were evaluated
}

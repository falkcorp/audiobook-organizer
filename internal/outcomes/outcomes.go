// file: internal/outcomes/outcomes.go
// version: 1.0.0
// guid: 4b0c7d9e-2a51-4f3e-9c6a-8d1e5f7a2b34
// last-edited: 2026-11-29

// Package outcomes is the per-book outcome ledger: one bounded record of what
// happened, and why, each time a pipeline stage ran for a book (a metadata
// search, a candidate apply, a tag write, a cover embed, a verify-after-write,
// a rename).
//
// It exists because failures in those stages were logged and then lost: a tag
// write that failed left the book looking applied, and nothing could answer
// "which books failed, at which stage, for which reason". Every emit point that
// already knew the outcome now hands it to a Recorder instead of logging alone.
//
// Storage is its own Pebble keyspace ("outcome:"), deliberately NOT the
// operation change journal ("opchange:"), which is never pruned. Nothing is
// ever dropped either: recent failures stay as individual rows (a window, see
// Retention) and older ones are folded into ONE compressed archive record per
// book and stage ("outcomearchive:"), which keeps every entry and carries
// summary fields up front so the stats never decode the list.
//
// The package owns its storage dependency: Backend is the handful of Pebble
// operations it needs, and a concrete implementation (NewPebbleBackend) is
// injected once at wiring. Nothing here depends on database.Store.
package outcomes

import (
	"context"
	"regexp"
	"strings"
	"time"
)

// Stage is a pipeline stage that records outcomes.
type Stage string

const (
	// StageMetadataSearch is a provider lookup for candidates (per provider and
	// rung; the provider and rung go in Entry.Detail, never in the reason).
	StageMetadataSearch Stage = "metadata_search"
	// StageCandidateApply is applying a cached candidate, including a refusal
	// by the apply gate (the gate's code is the reason).
	StageCandidateApply Stage = "candidate_apply"
	// StageTagWrite is writing tags into the audio files.
	StageTagWrite Stage = "tag_write"
	// StageCoverEmbed is embedding cover art into the audio files.
	StageCoverEmbed Stage = "cover_embed"
	// StageVerifyAfterWrite is the read-back that checks a tag write landed.
	StageVerifyAfterWrite Stage = "verify_after_write"
	// StageRename is the apply-time rename/organize of the book's files.
	StageRename Stage = "rename"
)

// Stages is every stage, in the order the UI lists them.
var Stages = []Stage{
	StageMetadataSearch, StageCandidateApply, StageTagWrite,
	StageCoverEmbed, StageVerifyAfterWrite, StageRename,
}

// Valid reports whether s is a known stage.
func (s Stage) Valid() bool {
	for _, k := range Stages {
		if k == s {
			return true
		}
	}
	return false
}

// Group is a UI grouping of stages: one "failed" chip per group in the panel.
type Group string

const (
	GroupSearch Group = "search"
	GroupApply  Group = "apply"
	GroupFiles  Group = "files"
)

// Groups is every group, in display order.
var Groups = []Group{GroupSearch, GroupApply, GroupFiles}

// StageGroup is the group a stage belongs to. Search is the lookup; apply is
// the decision to write the candidate; files is everything that touches the
// audio files after that (tags, cover, verify, rename).
func StageGroup(s Stage) Group {
	switch s {
	case StageMetadataSearch:
		return GroupSearch
	case StageCandidateApply:
		return GroupApply
	default:
		return GroupFiles
	}
}

// StagesOf lists the stages in a group.
func StagesOf(g Group) []Stage {
	var out []Stage
	for _, s := range Stages {
		if StageGroup(s) == g {
			out = append(out, s)
		}
	}
	return out
}

// Result is the outcome of one stage run.
type Result string

const (
	ResultOK     Result = "ok"
	ResultFailed Result = "failed"
)

// Reason is a short code saying why a stage failed (or "ok"). The set is
// small and closed on purpose: it becomes a metric label, so a reason is never
// free text, a path, a provider's message or an id. Put those in Entry.Detail.
type Reason string

const (
	ReasonOK    Reason = "ok"
	ReasonOther Reason = "other"

	// Tag write and verify.
	ReasonWriteError     Reason = "write_error"
	ReasonPartialFailure Reason = "partial_failure"
	ReasonLockFailed     Reason = "lock_failed"
	ReasonNoLibraryCopy  Reason = "no_library_copy"
	ReasonBookRetired    Reason = "book_retired"
	ReasonVerifyMismatch Reason = "verify_mismatch"

	// Cover embed and rename.
	ReasonEmbedError   Reason = "embed_error"
	ReasonRenameError  Reason = "rename_error"
	ReasonRenameBlocks Reason = "rename_blocked"

	// Candidate apply (a gate refusal uses the gate's own code instead; see
	// NormalizeReason).
	ReasonApplyError      Reason = "apply_error"
	ReasonGateRefused     Reason = "gate_refused"
	ReasonCandidateStale  Reason = "candidate_stale"
	ReasonOwnerRejected   Reason = "owner_rejected"
	ReasonBookLockedField Reason = "locked_fields"

	// Metadata search.
	ReasonNoResults      Reason = "no_results"
	ReasonProviderError  Reason = "provider_error"
	ReasonRateLimited    Reason = "rate_limited"
	ReasonQuotaExhausted Reason = "quota_exhausted"
	ReasonEmptyQuery     Reason = "empty_query"
)

var reasonRE = regexp.MustCompile(`^[a-z0-9_]{1,40}$`)

// NormalizeReason returns r when it is a well-formed code, else ReasonOther.
// A gate code (applygate's) is passed as the reason of a candidate_apply
// refusal and so must survive; anything with spaces, capitals or punctuation
// is not a code and would break the label contract.
func NormalizeReason(r Reason) Reason {
	if reasonRE.MatchString(string(r)) {
		return r
	}
	return ReasonOther
}

// Retention says which failures stay as individual rows. A row is kept when it
// is younger than Window OR among the newest MinRecent of its book and stage,
// whichever keeps more; every other row is folded into the archive record.
type Retention struct {
	Window    time.Duration
	MinRecent int
}

// DefaultRetention is 30 days, and at least the last 20 per book and stage.
func DefaultRetention() Retention {
	return Retention{Window: 30 * 24 * time.Hour, MinRecent: DefaultMinRecent}
}

// DefaultMinRecent is the default Retention.MinRecent.
const DefaultMinRecent = 20

// MaxDetailLen bounds Entry.Detail.
const MaxDetailLen = 200

// Entry is one recorded outcome.
type Entry struct {
	BookID string    `json:"book_id"`
	Stage  Stage     `json:"stage"`
	Result Result    `json:"result"`
	Reason Reason    `json:"reason"`
	At     time.Time `json:"at"`
	// OpID is the operation that ran the stage ("" for an interactive call
	// outside an op).
	OpID string `json:"op_id,omitempty"`
	// Detail is human-readable context (provider and rung, the first error).
	// At most MaxDetailLen bytes; never used as a metric label.
	Detail string `json:"detail,omitempty"`
	// FileID is the book_file the outcome is about, when it is about one.
	FileID string `json:"file_id,omitempty"`
}

// Failed reports whether the entry is a failure.
func (e Entry) Failed() bool { return e.Result == ResultFailed }

// Recorder is what an emit point depends on.
type Recorder interface {
	// Record stores e. A recording failure must never fail the stage it
	// describes: callers log it and carry on.
	Record(ctx context.Context, e Entry) error
}

// Reader is what the read paths (the book page, the panel, the stats) use.
type Reader interface {
	// Failures lists the book's RECENT failures for a stage (the individual
	// rows, not the archive), newest first. An empty stage lists every
	// stage's, merged newest first. limit <= 0 means no limit.
	Failures(bookID string, stage Stage, limit int) ([]Entry, error)
	// ArchiveSummaries is the summary of the book's archive record per stage
	// (stages without one are absent). It does not decode the entries.
	ArchiveSummaries(bookID string) (map[Stage]ArchiveSummary, error)
	// Archived decodes every entry folded into the book's archive at stage,
	// newest first.
	Archived(bookID string, stage Stage) ([]Entry, error)
	// Last is the latest entry (ok or failed) per stage for the book.
	Last(bookID string) (map[Stage]Entry, error)
	// FailedBooks maps book id to the reason of the book's current failure at
	// stage: books whose LATEST outcome at that stage is a failure.
	FailedBooks(stage Stage) (map[string]Reason, error)
}

// Noop discards every outcome. It is what a Service without a ledger holds, so
// emit points never nil-check.
type Noop struct{}

// Record implements Recorder.
func (Noop) Record(context.Context, Entry) error { return nil }

// clip bounds a detail string, on a rune boundary.
func clip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= MaxDetailLen {
		return s
	}
	cut := MaxDetailLen
	for cut > 0 && !isRuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

type opIDKey struct{}

// WithOpID returns ctx carrying the id of the operation running the stage, so
// emit points deep in a pipeline can stamp Entry.OpID without threading it
// through every signature.
func WithOpID(ctx context.Context, opID string) context.Context {
	if opID == "" {
		return ctx
	}
	return context.WithValue(ctx, opIDKey{}, opID)
}

// OpIDFrom is the id WithOpID stored, or "".
func OpIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(opIDKey{}).(string)
	return id
}

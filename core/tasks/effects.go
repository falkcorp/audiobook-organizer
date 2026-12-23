// file: core/tasks/effects.go
// guid: 850e3379-fae5-47cf-87e7-5de835a26db5

package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/falkcorp/mediacore/entity"
)

// Resources are entity.Ref values (03 §3.3, L0; COR-17). A Ref with ID == ""
// means the whole kind. tasks adds helpers and a readability alias only; it
// defines no reference type of its own.
type Resource = entity.Ref // alias, not a new type (SIMP-16 option)

// Res is the whole-kind reference {module, kind, ""}.
func Res(module, kind string) entity.Ref { return entity.Ref{Module: module, Kind: kind} }

// ResID is the reference to one entity {module, kind, id}.
func ResID(module, kind, id string) entity.Ref {
	return entity.Ref{Module: module, Kind: kind, ID: id}
}

// Overlaps is the dispatch overlap rule: same module and kind, and either ID
// empty (the whole kind) or both IDs equal.
func Overlaps(a, b entity.Ref) bool {
	return a.Module == b.Module && a.Kind == b.Kind && (a.ID == "" || b.ID == "" || a.ID == b.ID)
}

// FormatRef renders "books/book_files" or "books/book_files#<id>"; ref locks
// are taken in this order.
func FormatRef(r entity.Ref) string {
	if r.ID == "" {
		return r.Module + "/" + r.Kind
	}
	return r.Module + "/" + r.Kind + "#" + r.ID
}

// LockRefs is rc.LockRefs for code that holds only a ctx (COR2-16): when ctx
// descends from an RC it takes that executor's ref-lock table (same sorted
// all-or-wait rule); otherwise it returns ErrNoRunContext. Inside an item that
// holds refs it may name only those, and locks them in the item's own table
// (see ForEach).
func LockRefs(ctx context.Context, refs ...entity.Ref) (release func(), err error) {
	h := hostFrom(ctx)
	if h == nil {
		return nil, ErrNoRunContext
	}
	return lockFor(ctx, h, refs)
}

// Effects is what a definition reads and writes. Build it with ReadOnly or
// Writes; the zero value is undeclared and refused at construction.
type Effects struct {
	declared bool
	readOnly bool
	reads    []entity.Ref
	writes   []entity.Ref
	deletes  []entity.Ref
	perItem  []entity.Ref
	// wholeKind is why a definition writes its declared refs for the whole
	// run, not per item (WholeKind). Empty when it gave none.
	wholeKind string
	// wholeKindOf is the reason given for one declared kind-wide ref
	// (WholeKindOf), by ref.
	wholeKindOf map[entity.Ref]string
	// previewReads is the PreviewReads promise: a Preview run of the kind
	// writes nothing, so it dispatches claiming reads only.
	previewReads bool
}

// ReadOnly declares a definition that writes nothing; reads are declarative
// (shown in the UI, used by preview and audit), not gated.
func ReadOnly(reads ...entity.Ref) Effects {
	return Effects{declared: true, readOnly: true, reads: appendRefs(nil, reads)}
}

// Writes declares the resources a definition may write; at least one is
// required. A Writer refuses a write outside them (ErrOutsideEffects).
func Writes(ws ...entity.Ref) Effects {
	return Effects{declared: true, writes: appendRefs(nil, ws)}
}

// AlsoReads adds declared reads.
func (e Effects) AlsoReads(rs ...entity.Ref) Effects {
	out := e.clone()
	out.reads = appendRefs(out.reads, rs)
	return out
}

// AlsoDeletes adds resources the definition deletes from (flagged for owner
// review by archtest). A delete is a write for the write-set gate, so each is
// also added to the write set; on a ReadOnly value it is a construction
// problem.
func (e Effects) AlsoDeletes(rs ...entity.Ref) Effects {
	out := e.clone()
	out.deletes = appendRefs(out.deletes, rs)
	out.writes = appendRefs(out.writes, rs)
	return out
}

// PerItem marks kind-wide writes the definition only ever makes per item.
// Each ref must be a kind-wide ref (empty ID) already in the write set;
// anything else is a construction problem.
//
// The promise: every write to an entity of that kind happens inside an item
// (ExclusiveRefs) or a LockRefs call that holds the entity's ID ref, and an
// item takes all its refs in one call and never nests. In return the
// dispatcher stops treating the kind-wide ref as a conflict with a running
// run's ID refs of that kind (every ID subject is held as a ref lock for the
// whole run, so the item locks and the subject locks exclude each other row
// by row), or with another run's per-item ref of the same kind. A plain
// kind-wide ref of another run still conflicts, and the write fence
// (Effects.Writes) is unchanged: this narrows dispatch only.
func (e Effects) PerItem(refs ...entity.Ref) Effects {
	out := e.clone()
	out.perItem = appendRefs(out.perItem, refs)
	return out
}

// WholeKind records why the definition holds its declared writes for its
// whole run instead of per item: a pass with no per-item unit (a whole-index
// rebuild), a set it cannot know before it runs (a journal revert). An app
// that makes per-item locking its default (PerItem) asks every definition
// writing such a resource for either PerItem or a WholeKind reason, so a
// whole-run lock is a reviewed choice written where the kind is defined.
// The reason changes no scheduling; WholeKindReason reads it back.
func (e Effects) WholeKind(reason string) Effects {
	out := e.clone()
	out.wholeKind = reason
	return out
}

// WholeKindReason is the reason given to WholeKind, "" when none.
func (e Effects) WholeKindReason() string { return e.wholeKind }

// WholeKindOf is WholeKind for some of the declared writes only: the
// definition makes its other writes per item (PerItem) or gives them their
// own reason. An app that makes per-item locking the default for more than one
// resource asks, resource by resource, for PerItem or a reason; a kind that
// locks its books per item but writes a shared resource for the whole run
// names that resource here. Each ref must be a kind-wide ref in the write set
// and not one of the PerItem refs, and reason must not be empty; anything
// else is a construction problem. Like WholeKind it changes no scheduling.
func (e Effects) WholeKindOf(reason string, refs ...entity.Ref) Effects {
	out := e.clone()
	if out.wholeKindOf == nil {
		out.wholeKindOf = map[entity.Ref]string{}
	}
	for _, r := range refs {
		out.wholeKindOf[r] = reason
	}
	return out
}

// WholeKindReasonOf is why the definition writes r for its whole run: the
// reason given to WholeKindOf for r, else the one given to WholeKind (which
// covers every declared write), "" when neither. It says nothing about
// whether r is written.
func (e Effects) WholeKindReasonOf(r entity.Ref) string {
	if reason, ok := e.wholeKindOf[r]; ok {
		return reason
	}
	return e.wholeKind
}

// PreviewReads declares that a Preview run (a dry run, ModePreview) of the
// definition writes nothing, so the dispatcher claims only its reads for one:
// no write set, no Subjects call, no ID subject held for the run, and the
// definition's preview key (Common.PreviewKey) in place of its
// ConcurrencyKey. A Preview run of such a kind therefore never queues behind a
// writer of the same resources or the same ConcurrencyKey, and no writer
// queues behind it. A Live run of the kind is unchanged: it claims the
// declared writes (or its Subjects) and the ConcurrencyKey as before.
//
// The promise is held at run time where core can see the write:
//
//   - every Writer.Do of the run is refused with ErrPreview, fn uncalled, as
//     in every Preview run (the intent is recorded in the run's own ledger);
//   - rc.StandDown is refused (ErrPreviewWrites): a stand-down is an exclusive
//     claim on a key, which a run that claims nothing may not take;
//   - rc.Enqueue of a Live child is refused (ErrPreviewWrites), of any kind,
//     a ReadOnly one included (a ReadOnly run may itself enqueue Live
//     writers): a dry run may not start writes by proxy. A Preview child is
//     let through, and a child whose start states no mode runs in Preview.
//
// What a Preview run still writes is core's own ledger of the run, keyed by
// its run ID: the run record and its events, progress, logs, checkpoints, the
// write intents Writer.Do recorded, a Fixer plan's rows, and the result. None
// of it is a resource any definition declares.
//
// What core cannot see is a write that does not go through the run's
// Writer: a store call the body makes directly. A kind opts in only once
// every such path of its Preview run is shown to write nothing (the app's
// own tests: run the dry run against a recording store). A Preview item that
// takes ExclusiveRefs or LockRefs still waits on the refs a Live run holds;
// those are per-item waits, not dispatch claims.
//
// NotWhile is unchanged in both directions: a Preview run of the kind still
// waits for the kinds its NotWhile names, and a kind whose NotWhile names this
// one still waits for its Preview runs.
//
// On a ReadOnly declaration it is a construction problem (a ReadOnly run
// claims no writes already).
func (e Effects) PreviewReads() Effects {
	out := e.clone()
	out.previewReads = true
	return out
}

// IsPreviewReads reports the PreviewReads promise.
func (e Effects) IsPreviewReads() bool { return e.previewReads }

// PerItemSet returns a copy of the refs declared with PerItem.
func (e Effects) PerItemSet() []entity.Ref { return slices.Clone(e.perItem) }

// Declared reports a value built by ReadOnly or Writes. Accessor coined by F2-01.
func (e Effects) Declared() bool { return e.declared }

// IsReadOnly reports a ReadOnly declaration with no deletes. Accessor coined by F2-01.
func (e Effects) IsReadOnly() bool { return e.declared && e.readOnly && len(e.writes) == 0 }

// ReadSet returns a copy of the declared reads. Accessor coined by F2-01.
func (e Effects) ReadSet() []entity.Ref { return slices.Clone(e.reads) }

// WriteSet returns a copy of the declared writes (deletes included). Accessor coined by F2-01.
func (e Effects) WriteSet() []entity.Ref { return slices.Clone(e.writes) }

// DeleteSet returns a copy of the declared deletes. Accessor coined by F2-01.
func (e Effects) DeleteSet() []entity.Ref { return slices.Clone(e.deletes) }

func (e Effects) clone() Effects {
	e.reads = slices.Clone(e.reads)
	e.writes = slices.Clone(e.writes)
	e.deletes = slices.Clone(e.deletes)
	e.perItem = slices.Clone(e.perItem)
	e.wholeKindOf = maps.Clone(e.wholeKindOf)
	return e
}

func appendRefs(dst, src []entity.Ref) []entity.Ref {
	for _, r := range src {
		if !slices.Contains(dst, r) {
			dst = append(dst, r)
		}
	}
	return dst
}

// problems reports what a definition's constructor records about e.
func (e Effects) problems() []string {
	var out []string
	switch {
	case !e.declared:
		out = append(out, "Effects not declared (use ReadOnly or Writes)")
	case e.readOnly && len(e.writes) > 0:
		out = append(out, "Effects: AlsoDeletes on a ReadOnly declaration")
	case !e.readOnly && len(e.writes) == 0:
		out = append(out, "Effects: Writes names no resource")
	}
	if e.declared && e.readOnly && e.previewReads {
		out = append(out, "Effects: PreviewReads on a ReadOnly declaration (a ReadOnly run claims no writes already)")
	}
	for _, r := range e.perItem {
		switch {
		case r.ID != "":
			out = append(out, fmt.Sprintf("Effects: PerItem %s must be a whole kind (no ID)", FormatRef(r)))
		case !slices.Contains(e.writes, r):
			out = append(out, fmt.Sprintf("Effects: PerItem %s is not in the write set", FormatRef(r)))
		}
	}
	for _, r := range slices.SortedFunc(maps.Keys(e.wholeKindOf), compareRefs) {
		switch {
		case e.wholeKindOf[r] == "":
			out = append(out, fmt.Sprintf("Effects: WholeKindOf %s needs a reason", FormatRef(r)))
		case r.ID != "":
			out = append(out, fmt.Sprintf("Effects: WholeKindOf %s must be a whole kind (no ID)", FormatRef(r)))
		case !slices.Contains(e.writes, r):
			out = append(out, fmt.Sprintf("Effects: WholeKindOf %s is not in the write set", FormatRef(r)))
		case slices.Contains(e.perItem, r):
			out = append(out, fmt.Sprintf("Effects: %s is both PerItem and WholeKindOf: pick one", FormatRef(r)))
		}
	}
	for _, set := range [][]entity.Ref{e.reads, e.writes} {
		for _, r := range set {
			if r.Module == "" || r.Kind == "" {
				out = append(out, fmt.Sprintf("Effects: resource %s needs a module and a kind", FormatRef(r)))
			}
		}
	}
	return out
}

// compareRefs orders refs by FormatRef, the ref-lock order.
func compareRefs(a, b entity.Ref) int { return strings.Compare(FormatRef(a), FormatRef(b)) }

// WriteSetsConflict is the dispatcher's write-set rule between two runs: aw
// and bw are their dispatch write sets (the declared writes, or the refs
// their Subjects returned), ap and bp their kinds' PerItem refs. Two refs that
// do not Overlap never conflict. Of two that do, the pair does not conflict
// when one is a PerItem ref of its run and the other is an ID ref (held by its
// run as a subject lock, which the PerItem run's item locks wait on) or a
// PerItem ref too (both lock per item). Every other overlapping pair is a
// conflict, and the later run is deferred with reason "writeset".
//
// It is exported so an app can check, against its real registered Effects,
// that two kinds which touch different entities are not serialized by a
// kind-wide ref; the executor calls this same function.
func WriteSetsConflict(aw, ap, bw, bp []entity.Ref) bool {
	for _, x := range aw {
		xp := x.ID == "" && slices.Contains(ap, x)
		for _, y := range bw {
			if !Overlaps(x, y) {
				continue
			}
			yp := y.ID == "" && slices.Contains(bp, y)
			if xp && (y.ID != "" || yp) || yp && x.ID != "" {
				continue
			}
			return true
		}
	}
	return false
}

// SubjectsFunc narrows a run's write set to concrete IDs at enqueue time
// (e.g. one book merge writes books/books#a and #b; a season-pack import writes
// every episode it covers). Returned refs must be within Effects.Writes kinds.
//
// An ID ref is a promise: the run writes only those IDs of that kind, or takes
// LockRefs on any other ID before writing it. The executor holds every ID
// subject as a ref lock for the whole run (taken at claim; the run's own
// LockRefs calls do not wait on them), and a PerItem run of the same kind is
// let run beside it on that promise.
type SubjectsFunc func(params json.RawMessage) ([]entity.Ref, error)

// Key is a namespaced mutual-exclusion key "<module>.<name>". A module may use
// keys in its own namespace and keys in "core." (e.g. "core.storage.exclusive",
// held by compaction and backup).
type Key string

// Module is the text before the first '.'. Accessor coined by F2-01.
func (k Key) Module() string {
	m, _, _ := strings.Cut(string(k), ".")
	return m
}

// valid reports the key form: two or more dot-separated segments of the Kind
// grammar. Which namespaces a module may use is checked at registration.
func (k Key) valid() bool {
	_, err := ParseKind(string(k))
	return err == nil
}

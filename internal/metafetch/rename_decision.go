// file: internal/metafetch/rename_decision.go
// version: 1.0.0
// guid: 6d1f8a42-3c97-4e05-b2a8-91f40c7de563
// last-edited: 2026-12-04

package metafetch

import (
	"context"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// An apply's file work renames the book's files when the auto_rename_on_apply
// setting says so. That is the library's policy, but renaming files is also a
// permission (library.organize) the person who asked for the apply may not hold,
// and the file work runs later, in a pool or a background op, with no person
// attached. So whether this apply MAY rename is decided once, at the entry that
// still knows who asked (an HTTP route, or the params the route stamped on a
// durable op), and travels with the work: on the context for a job running now,
// and in the persisted job record, the queued apply or the op's params for one
// that runs after a restart or a library scan.
//
// The policy itself is read where the file work runs (RenameFor), so a setting
// changed while a job waited applies to it. runApplyPipeline never reads either:
// it is handed the answer as a flag.

type renameAllowedKey struct{}

// WithRename returns ctx carrying the entry's decision for the file work that
// runs under it: allowed true means the caller may rename files (it still takes
// auto_rename_on_apply to rename), false means this apply must not rename
// whatever the policy says. A context with no decision is a system run (a
// scheduled or maintenance job, a replayed record written before this existed)
// and may rename as the policy says.
func WithRename(ctx context.Context, allowed bool) context.Context {
	return context.WithValue(ctx, renameAllowedKey{}, allowed)
}

// RenameDecision reports the decision WithRename put on ctx, and whether there
// is one.
func RenameDecision(ctx context.Context) (allowed, decided bool) {
	if ctx == nil {
		return false, false
	}
	allowed, decided = ctx.Value(renameAllowedKey{}).(bool)
	return allowed, decided
}

// AutoRenamePolicy is the auto_rename_on_apply setting: whether the library
// wants an apply's files renamed. It is the one place the apply path reads the
// setting. An entry that answers a caller about it (rename_skipped) asks here
// too.
func AutoRenamePolicy() bool {
	return config.AppConfig.AutoRenameOnApply
}

// RenameFor is whether the file work under ctx renames the files: the library
// wants it (AutoRenamePolicy) and the entry did not withhold it. A system run
// made no decision and follows the setting alone.
func RenameFor(ctx context.Context) bool {
	if allowed, decided := RenameDecision(ctx); decided && !allowed {
		return false
	}
	return AutoRenamePolicy()
}

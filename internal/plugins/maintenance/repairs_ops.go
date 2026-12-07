// file: internal/plugins/maintenance/repairs_ops.go
// version: 2.0.0
// guid: 6f1a8d37-2e59-4b0c-8a74-3d9e5b1c7f82
// last-edited: 2026-12-07

package maintenance

// The repairs.plan and repairs.apply HEAD operations moved to
// repairs_ops_head_test.go at the tasks flip (F5-18 step 4b); what stays is
// the guard's tag reader, which the native kinds read too.

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// The fixers that read a stored plan (fragment consolidation, retired
// versions) do so through a type assertion on the queue store. Production
// hands them a database.Store, so pin that database.Store has the method: an
// assertion whose method is missing there would fail only in prod.
var _ repairs.OpReader = database.Store(nil)

// guardTagSource is the one accessor repairsGuardTags reads. An operation
// passes its deps; a fixer passes the stores the shell bound (FixerStores), so
// the body never decides where its tags come from.
type guardTagSource interface {
	BookTagReader() BookTagReader
}

// repairsGuardTags is the tag reader the framework guard reads franchise
// tags through. A book tagged franchise:* is held even after its title or
// path stops naming the library, so production must always pass one.
func repairsGuardTags(src guardTagSource) repairs.GuardTagReader {
	if tr := src.BookTagReader(); tr != nil {
		return tr
	}
	return nil
}

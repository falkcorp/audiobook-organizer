// file: internal/server/books_t7_start.go
// version: 1.0.0
// guid: 7e3a91c5-4b28-4d6f-a0e7-5c19d8b2f346
// last-edited: 2026-11-28

package server

import (
	"slices"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// booksT7ScanScope is books:scan, the scope of HEAD's scan.trigger atom
// (internal/books/atoms.go: atomRow("scan.trigger", "books:scan")).
const booksT7ScanScope = rbac.Permission("books:scan")

// t7StartWithScan adds the scan co-requirement to c's Start, for a kind whose
// HEAD def gate stood beside POST /operations/v2's scan.trigger gate
// (wire_operations_routes.go:40, with the v3 start routes): HEAD's fresh start
// of such a def needed both atoms, and the native Start was built from the def's
// own atom alone, so a holder of only that atom was admitted natively and
// refused at HEAD.
//
// Only a fresh start narrows: the definition's Cancel and Approve default to
// Start, so they are pinned to the requirement they had, and a cancel, resume or
// finish is gated exactly as before.
func t7StartWithScan(c *tasks.Common) {
	old := c.Perms.Start
	if c.Perms.Cancel.IsZero() {
		c.Perms.Cancel = old
	}
	if c.Perms.Approve.IsZero() {
		c.Perms.Approve = old
	}
	scopes := old.Permissions()
	if !slices.Contains(scopes, booksT7ScanScope) {
		scopes = append(scopes, booksT7ScanScope)
	}
	c.Perms.Start = rbac.AllOf(scopes...)
}

// file: internal/repairs/owner_ctx.go
// guid: abcb13e8-3c0e-45e1-87bc-da22e119a876

package repairs

import "context"

// OWNER APPLY (owner decision 2026-10-06). Some rows a fixer lists as
// manual-only are ones the owner may apply himself, by clicking Apply on the
// row after reading its preview (Row.OwnerApplyReason). The fixer marks such a
// row at plan time (Row.OwnerApplicable); the row stays skipped, so no bulk
// selection, scheduled run or plain apply ever writes it. A folder-books row on
// which every hold is one the owner may resolve is the live case (owner
// decisions 2026-11-03 and 2026-11-04).
//
// The only way in is the owner's own click (handlers/repairs OwnerApply): a
// verified Cloudflare Access sign-in as owner_email mints a grant in this
// process's memory for one row of one plan, bound to the apply run it started
// and used once (OwnerGrants). It is never carried by params a caller can write,
// a retry or a resume (owner decision 2026-10-07 and its review).
//
// The marker on ctx is the fixer's half: a fixer that writes such a row writes
// it only when OwnerApplyFor names that row AND its own re-plan still marks the
// row owner-applicable. A plain apply never carries the marker, so a fixer that
// checks it fails closed.

type ownerApplyKey struct{}

// WithOwnerApply marks ctx as the owner's apply of the row rowID.
func WithOwnerApply(ctx context.Context, rowID string) context.Context {
	return context.WithValue(ctx, ownerApplyKey{}, rowID)
}

// OwnerApplyFor reports whether ctx carries the owner's approval of exactly
// the row rowID. An empty rowID, a nil ctx and a marker for another row are
// all false.
func OwnerApplyFor(ctx context.Context, rowID string) bool {
	if ctx == nil || rowID == "" {
		return false
	}
	id, _ := ctx.Value(ownerApplyKey{}).(string)
	return id == rowID
}

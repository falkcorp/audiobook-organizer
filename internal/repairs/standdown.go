// file: internal/repairs/standdown.go
// guid: 0f6d3b82-9e14-4c7a-b25d-7a1e8c4f9d03

package repairs

// NoScanStandDown is implemented by a fixer whose Apply writes nothing through
// the Writer and no row the library scan writes: no book, book_file, author
// credit, field state, tag or user state (maintenance.refetch-lost-candidates,
// which only refetches a book's candidate cache). A Live run then takes no scan
// stand-down for it, so a run of many slow rows -- each a provider round trip
// -- does not hold a library scan parked for its whole length, and the Writer
// it hands the fixer refuses every write (ErrNoWritesWriter), so the promise
// is enforced rather than trusted. Every other fixer keeps the stand-down.
type NoScanStandDown interface {
	NoScanStandDown() bool
}

// SkipsScanStandDown reports whether f opted out of the apply's scan
// stand-down (NoScanStandDown).
func SkipsScanStandDown(f Fixer) bool {
	x, ok := f.(NoScanStandDown)
	return ok && x.NoScanStandDown()
}

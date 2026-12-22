// file: internal/metafetch/rename_own_files.go
// guid: 066a757e-e888-408a-bddc-404d48447809

package metafetch

import (
	"errors"
	"fmt"
)

// ErrRenameOtherBook means a rename was asked for one book and the files it
// would have moved belong to another: the book lives under a protected
// (iTunes/import) path, and what file work writes for it is its library copy, a
// separate book row. Nothing was moved. It is not a failure of the tag write
// that follows, which the caller still runs.
//
// The copy is picked by version group alone, and nothing on its rows proves whose
// audio its files hold: hashes and sizes are inherited when a copy is made. Until
// 2026-12-22 an apply renamed the copy's files to the requested book's name; on
// prod some copies held other books' audio. This is the apply's half of the rule
// organizer.CheckLibraryCopyInPlace sets for a single-book organize. The copy is
// renamed by organizing it, or applying to it, by name. A copy this same job made
// was placed at its target when it was made and needs no rename.
var ErrRenameOtherBook = errors.New("the files belong to the book's library copy, which is another book")

// renameOtherBookReason says what to do about an ErrRenameOtherBook.
func renameOtherBookReason(copyID string) string {
	return fmt.Sprintf("its library copy, book %s, is not renamed from here; organize that book to rename its files", copyID)
}

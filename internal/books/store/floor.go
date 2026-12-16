// file: internal/books/store/floor.go
// guid: 0db0b2de-932f-4b2a-a676-ae438148d486

package store

import (
	"github.com/falkcorp/audiobook-organizer/internal/books/flipshape"
	"github.com/falkcorp/mediacore/storage"
)

// BooksUpgradeFloor is books' one upgrade floor, R3's (09 §9.2.2; 05-storage
// §5S.3.5). R3 deleted the code only a pre-R2 store needs: books' legacy steps
// 1..LegacyCap, the R2 cutover's data steps M2..M6 and the HEAD-format readers
// they used. A non-empty store whose books version is below LegacyCap, or on
// which any of those steps is not done, is refused before anything is written,
// naming v0.233.0, the R2 release, as the one to install first: it runs the
// cutover and is the oldest release that can. An empty store is a fresh
// install, whose one batch records the floor's steps as done. BooksSpec
// declares it, so every opener of a books store, served or standalone, applies
// it, and books registers no step at or below LegacyCap.
//
// The steps' code is gone; only their IDs remain (flipshape.CutoverStepIDs).
// InstallFirst is a literal on purpose: R3's release note names the same tag.
func BooksUpgradeFloor() *storage.UpgradeFloor {
	req := make([]storage.StepRef, 0, len(flipshape.CutoverStepIDs))
	for _, id := range flipshape.CutoverStepIDs {
		req = append(req, storage.StepRef{Owner: flipshape.BooksOwner, DataMigration: id})
	}
	return &storage.UpgradeFloor{
		Owner:        flipshape.BooksOwner,
		Version:      LegacyCap,
		Requires:     req,
		InstallFirst: "v0.233.0",
	}
}

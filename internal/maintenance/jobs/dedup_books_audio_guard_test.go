// file: internal/maintenance/jobs/dedup_books_audio_guard_test.go
// guid: 39e1d9d5-af91-4122-a263-d37599cf6fee

package jobs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/audioguard"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// ddGuardPair seeds a keeper and a dup of one title and author in one folder,
// each with one file of its own.
func ddGuardPair(t *testing.T, s *database.PebbleStore, dir string, dupSec int, dupHash string) (keeper, dup *database.Book) {
	t.Helper()
	kp, dp := filepath.Join(dir, "k.m4b"), filepath.Join(dir, "d.m4b")
	keeper = ddMustBook(t, s, &database.Book{Title: "Same", FilePath: kp})
	dup = ddMustBook(t, s, &database.Book{Title: "Same", FilePath: dp})
	ddMustFile(t, s, &database.BookFile{BookID: keeper.ID, FilePath: kp, FileHash: "hash-k", Duration: database.Secs(36000), FileSize: 500 << 20})
	ddMustFile(t, s, &database.BookFile{BookID: dup.ID, FilePath: dp, FileHash: dupHash, Duration: database.Secs(dupSec), FileSize: int64(dupSec) * 16000})
	return ddMustGet(t, s, keeper.ID), ddMustGet(t, s, dup.ID)
}

// Same title, author and folder does not make two whole recordings one book:
// folding the second into the first trashes a book and doubles the other.
func TestDDMergeDuplicateBook_WholeBookTheKeeperLacksIsRefused(t *testing.T) {
	for _, dry := range []bool{true, false} {
		s := ddRealStore(t)
		keeper, dup := ddGuardPair(t, s, "/lib/A", 32400, "hash-d")
		if err := ddMergeDuplicateBookSim(s, newDDSim(), ddTestOpID, keeper, dup, dry); !errors.Is(err, errDDRefused) {
			t.Fatalf("dry=%v: err = %v, want a refusal", dry, err)
		}
		if ddMustGet(t, s, dup.ID).IsSoftDeleted() {
			t.Fatalf("dry=%v: a 9 h book was folded away", dry)
		}
	}
}

// Controls: a byte copy of the keeper's file, and a short piece, still merge.
func TestDDMergeDuplicateBook_CopyAndPieceStillMerge(t *testing.T) {
	for name, c := range map[string]struct {
		sec  int
		hash string
	}{"copy": {36000, "hash-k"}, "piece": {600, "hash-d"}} {
		s := ddRealStore(t)
		keeper, dup := ddGuardPair(t, s, "/lib/A", c.sec, c.hash)
		if err := ddMergeDuplicateBookSim(s, newDDSim(), ddTestOpID, keeper, dup, false); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// The dup's file record names an old path while its audio sits at its own path:
// retiring it clears the only pointer.
func TestDDMergeDuplicateBook_UnrecordedAudioIsRefused(t *testing.T) {
	for _, dry := range []bool{true, false} {
		s := ddRealStore(t)
		dir := t.TempDir()
		keeper, dup := ddGuardPair(t, s, dir, 600, "hash-d")
		real := filepath.Join(dir, "real.m4b")
		if err := os.WriteFile(real, []byte("audio"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ModifyBook(dup.ID, func(b *database.Book) error { b.FilePath = real; return nil }); err != nil {
			t.Fatal(err)
		}
		dup = ddMustGet(t, s, dup.ID)
		err := ddMergeDuplicateBookSim(s, newDDSim(), ddTestOpID, keeper, dup, dry)
		var ua *audioguard.UnrecordedAudioError
		if !errors.Is(err, errDDRefused) || !errors.As(err, &ua) {
			t.Fatalf("dry=%v: err = %v, want an unrecorded-audio refusal", dry, err)
		}
	}
}

// Two rows at one file on disk share it: retiring one loses nothing.
func TestDDMergeDuplicateBook_SamePathWithoutARecordStillMerges(t *testing.T) {
	s := ddRealStore(t)
	p := filepath.Join(t.TempDir(), "b.m4b")
	if err := os.WriteFile(p, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	keeper := ddMustBook(t, s, &database.Book{Title: "Same", FilePath: p})
	dup := ddMustBook(t, s, &database.Book{Title: "Same", FilePath: p})
	if err := ddMergeDuplicateBookSim(s, newDDSim(), ddTestOpID, ddMustGet(t, s, keeper.ID), ddMustGet(t, s, dup.ID), false); err != nil {
		t.Fatal(err)
	}
}

// Phase 1 clears a junk row's path when it retires it, so a junk row whose own
// path is the only pointer to audio on disk stays.
func TestDedupBooksJob_JunkRowWithUnrecordedAudioIsKept(t *testing.T) {
	s := ddRealStore(t)
	p := filepath.Join(t.TempDir(), "real.m4b")
	if err := os.WriteFile(p, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	junk := ddMustBook(t, s, &database.Book{Title: "read by narrator", FilePath: p})
	if !ddIsJunkReadByNarrator(ddMustGet(t, s, junk.ID)) {
		t.Fatal("fixture is not a junk row")
	}
	if err := (&dedupBooksJob{}).Run(ddTestCtx(), s, ddJobReporter{}, false); err != nil {
		t.Fatal(err)
	}
	if ddMustGet(t, s, junk.ID).IsSoftDeleted() {
		t.Fatal("a row that alone points at audio on disk was trashed")
	}
}

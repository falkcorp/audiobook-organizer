// file: internal/metafetch/virtual_bookfile_test.go
// guid: 3f1e9c72-8b4d-4a6e-9d05-7c2b1a8e4f60

package metafetch

import (
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
)

// A row-less single-file book's virtual entry must carry the book row's size:
// the organizer refuses to resume a stranded rename temp it cannot size-check,
// so a size-less virtual entry parked every such rename forever (#3051 review).
func TestVirtualBookFiles_CarriesBookFileSize(t *testing.T) {
	size := int64(4096)
	got := virtualBookFiles("b1", &database.Book{FilePath: "/lib/A/T/T.m4b", FileSize: &size})
	if len(got) != 1 {
		t.Fatalf("expected 1 virtual entry, got %d", len(got))
	}
	if got[0].ID != "virtual-b1" || got[0].BookID != "b1" || got[0].Format != "m4b" {
		t.Errorf("virtual entry shape wrong: %+v", got[0])
	}
	if got[0].FileSize != size {
		t.Errorf("FileSize = %d, want %d (book row size dropped)", got[0].FileSize, size)
	}
}

func TestVirtualBookFiles_NoSizeStillBuildsEntry(t *testing.T) {
	got := virtualBookFiles("b1", &database.Book{FilePath: "/lib/A/T/T.mp3"})
	if len(got) != 1 || got[0].FileSize != 0 {
		t.Fatalf("expected one size-less entry, got %+v", got)
	}
}

func TestVirtualBookFiles_DirectoryOrEmptyPathIsNil(t *testing.T) {
	if got := virtualBookFiles("b1", &database.Book{FilePath: "/lib/A/T"}); got != nil {
		t.Errorf("directory FilePath produced %+v", got)
	}
	if got := virtualBookFiles("b1", &database.Book{}); got != nil {
		t.Errorf("empty FilePath produced %+v", got)
	}
	if got := virtualBookFiles("b1", nil); got != nil {
		t.Errorf("nil book produced %+v", got)
	}
}

// End to end through RenameFiles: the stranded temp of a row-less book is
// resumed when it hashes to the book row's file_hash, and refused (left in
// place, reported) when the row records no hash or another file's.
func TestVirtualBookFiles_StrandedTempResumesOnlyByHash(t *testing.T) {
	for _, tc := range []struct {
		name       string
		recorded   string // bytes books.file_hash was taken over; "" for none
		wantResume bool
	}{
		{"matching hash", "stranded", true},
		{"no hash", "", false},
		{"same size, other bytes", "other8by", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			src := filepath.Join(tmp, "old", "book.m4b") // gone
			dst := filepath.Join(tmp, "new", "book.m4b")
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatal(err)
			}
			temp := dst + tmpRenameSuffix
			if err := os.WriteFile(temp, []byte("stranded"), 0o644); err != nil {
				t.Fatal(err)
			}
			size := int64(len("stranded"))
			book := &database.Book{FilePath: src, FileSize: &size}
			if tc.recorded != "" {
				ref := filepath.Join(tmp, "ref")
				if err := os.WriteFile(ref, []byte(tc.recorded), 0o644); err != nil {
					t.Fatal(err)
				}
				hash, err := filehash.BookFileHash(ref)
				if err != nil {
					t.Fatal(err)
				}
				book.FileHash = &hash
			}
			files := virtualBookFiles("b1", book)
			// ComputeTargetPaths copies BookFile.FileHash into SourceHash
			// and FileSize into ExpectedSize; mirror that here without a store.
			result, err := RenameFiles([]FileRenameEntry{{
				SegmentID: files[0].ID, SourcePath: files[0].FilePath, TargetPath: dst,
				ExpectedSize: files[0].FileSize, SourceHash: files[0].FileHash,
			}}, nil)
			if tc.wantResume {
				if err != nil || len(result.Succeeded) != 1 {
					t.Fatalf("expected resume: err=%v succeeded=%d", err, len(result.Succeeded))
				}
				if _, serr := os.Stat(dst); serr != nil {
					t.Errorf("resumed file missing: %v", serr)
				}
				return
			}
			if err == nil {
				t.Fatal("expected refusal of an unproven temp")
			}
			if _, serr := os.Stat(temp); serr != nil {
				t.Errorf("refused temp must stay parked: %v", serr)
			}
		})
	}
}

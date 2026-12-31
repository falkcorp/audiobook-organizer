// file: internal/maintenance/jobs/duplicate_scan_results_test.go
// guid: 1ac901a2-69a6-4296-973a-4dc4636099df

package jobs

import (
	"encoding/json"
	"fmt"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// The two duplicate scans logged their groups and stored nothing, so the
// Maintenance page had no way to show what they found.

func dupScanResult[T any](t *testing.T, jobID string, store *database.MockStore) T {
	t.Helper()
	raw, err := chRunRaw(t, realJob(t, jobID), store, `{}`, false)
	if err != nil {
		t.Fatalf("%s: %v", jobID, err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return out
}

func dupFile(id, book, path, hash string, size int64) database.BookFileCore {
	return database.BookFileCore{ID: id, BookID: book, FilePath: path, FileHash: hash, FileSize: size}
}

func TestScanDuplicateFiles_StoresGroupsMostWastedFirst(t *testing.T) {
	retired := dupFile("f6", "b1", "/lib/old.mp3", "solo", 10)
	retired.Retired = true
	store := &database.MockStore{
		GetAllBookFilesCoreFunc: func() ([]database.BookFileCore, error) {
			return []database.BookFileCore{
				dupFile("f1", "b1", "/lib/a.mp3", "small", 10), dupFile("f2", "b2", "/lib/b.mp3", "small", 10),
				dupFile("f3", "b1", "/lib/c.mp3", "big", 500), dupFile("f4", "b2", "/lib/d.mp3", "big", 500), dupFile("f5", "b2", "/lib/e.mp3", "big", 500),
				// A retired row's file is gone; two rows on one path are one file; no hash says nothing.
				retired, dupFile("f7", "b1", "/lib/new.mp3", "solo", 10),
				dupFile("f8", "b1", "/lib/same.mp3", "same", 10), dupFile("f9", "b2", "/lib/same.mp3", "same", 10),
				dupFile("f10", "b1", "/lib/x.mp3", "", 10), dupFile("f11", "b1", "/lib/y.mp3", "", 10),
			}, nil
		},
		GetBookByIDFunc: func(id string) (*database.Book, error) {
			return &database.Book{ID: id, Title: "Title " + id, FilePath: "/lib/" + id}, nil
		},
	}
	res := dupScanResult[duplicateFilesResult](t, "scan-duplicate-files", store)

	if res.TotalGroups != 2 || res.TotalWastedBytes != 1010 {
		t.Fatalf("groups=%d wasted=%d, want 2 and 1010", res.TotalGroups, res.TotalWastedBytes)
	}
	big := res.Groups[0]
	if big.Hash != "big" || big.FileCount != 3 || big.BookCount != 2 || big.TotalSizeBytes != 1500 {
		t.Fatalf("first group = %+v, want big with 3 files of 2 books", big)
	}
	if f := big.Files[0]; f.FilePath != "/lib/c.mp3" || f.BookTitle != "Title b1" || f.BookPath != "/lib/b1" || f.FileSizeBytes != 500 {
		t.Fatalf("first file = %+v", f)
	}
}

func TestScanDuplicateFiles_CapsTheStoredList(t *testing.T) {
	var rows []database.BookFileCore
	for g := range dupScanMaxGroups + 5 {
		for f := range 2 {
			rows = append(rows, dupFile(fmt.Sprintf("f%d-%d", g, f), "b", fmt.Sprintf("/lib/%d/%d", g, f), fmt.Sprintf("h%04d", g), 1))
		}
	}
	for f := range dupScanMaxListed + 5 {
		rows = append(rows, dupFile(fmt.Sprintf("many%d", f), "b", fmt.Sprintf("/many/%d", f), "many", 100))
	}
	store := &database.MockStore{GetAllBookFilesCoreFunc: func() ([]database.BookFileCore, error) { return rows, nil }}
	res := dupScanResult[duplicateFilesResult](t, "scan-duplicate-files", store)

	if len(res.Groups) != dupScanMaxGroups || res.TotalGroups != dupScanMaxGroups+6 {
		t.Fatalf("listed %d of %d groups", len(res.Groups), res.TotalGroups)
	}
	if g := res.Groups[0]; len(g.Files) != dupScanMaxListed || g.FileCount != dupScanMaxListed+5 {
		t.Fatalf("listed %d of %d files", len(g.Files), g.FileCount)
	}
}

func TestScanMetadataHashDups_StoresGroups(t *testing.T) {
	book := func(id, hash string) database.BookCore {
		return database.BookCore{ID: id, Title: "Title " + id, MetadataSourceHash: new(hash)}
	}
	trashed := book("b6", "h2")
	trashed.MarkedForDeletion = new(true)
	store := &database.MockStore{GetAllBooksCoreFunc: func(int, int) ([]database.BookCore, error) {
		return []database.BookCore{
			book("b1", "h1"), book("b2", "h1"), book("b3", "h3"), book("b4", "h3"), book("b5", "h3"),
			trashed, book("b7", "h2"), book("b8", ""), book("b9", ""),
		}, nil
	}, GetBookFilesFunc: func(id string) ([]database.BookFile, error) {
		return []database.BookFile{{ID: id + "-1"}, {ID: id + "-2"}, {ID: id + "-old", Retired: true}}, nil
	}}
	res := dupScanResult[metadataHashDupsResult](t, "scan-metadata-hash-dups", store)

	if res.TotalGroups != 2 || res.TotalDuplicateBooks != 5 {
		t.Fatalf("groups=%d books=%d, want 2 and 5", res.TotalGroups, res.TotalDuplicateBooks)
	}
	if g := res.Groups[0]; g.Hash != "h3" || g.BookCount != 3 {
		t.Fatalf("first group = %+v, want h3 with 3 books", g)
	}
	if b := res.Groups[1].Books[1]; b.ID != "b2" || b.Title != "Title b2" || b.FileCount != 2 {
		t.Fatalf("book = %+v", b)
	}
}

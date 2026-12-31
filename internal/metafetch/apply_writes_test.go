// file: internal/metafetch/apply_writes_test.go
// guid: 5d095e77-781b-4acb-8d3f-c564f5f88f77
//
// Pins that a metadata apply writes every selected field, never a deselected
// one, records provenance for every field it writes, downloads the new cover,
// and writes the audio tags exactly once -- on the manual, batch and auto-fetch
// paths alike.

package metafetch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// fullMeta sets every BookMetadata member an apply can write.
func fullMeta() metadata.BookMetadata {
	abridged, explicit := true, true
	return metadata.BookMetadata{
		Title: "New Title", Author: "New Author", Authors: []string{"New Author"}, AuthorASINs: map[string]string{"New Author": "B0000NEWAU"}, Narrator: "New Narrator",
		Description: "A description", Publisher: "New Pub", PublishYear: 2020,
		ISBN: "9780000000002", ISBN10: "0000000002", ISBN13: "9780000000002",
		ASIN: "B00TEST123", CoverURL: "https://covers.example.test/c.jpg",
		Language: "en", Genre: "Fantasy", Series: "The Series", SeriesPosition: "3",
		DurationSec: 36000, Abridged: &abridged, Explicit: &explicit, Subtitle: "A Subtitle", PageCount: 320,
		SeriesSecondary: "Other Series", SeriesSecondaryPosition: "2",
		PublishYearIsAudiobookRelease: true,
	}
}

// notApplyFields are BookMetadata members that are deliberately NOT
// user-selectable apply fields, each with the reason. A new BookMetadata member
// fails TestFilterApplyFields_EveryMemberIsControlled until it is classified
// here or given an ApplyFields entry -- which is the drift this list exists to
// stop.
var notApplyFields = map[string]string{
	"PublishYearIsAudiobookRelease": "routing flag for the year, not a value",
	"AudibleRatingOverall":          "rating: never written to the book by an apply",
	"AudibleRatingPerformance":      "rating: never written to the book by an apply",
	"AudibleRatingStory":            "rating: never written to the book by an apply",
	"AudibleRatingCount":            "rating: never written to the book by an apply",
	"AudibleNumReviews":             "rating: never written to the book by an apply",
	"GoogleRatingAverage":           "rating: never written to the book by an apply",
	"GoogleRatingCount":             "rating: never written to the book by an apply",
	"CategoryTags":                  "additive book_tags, applied whatever the selection",
}

func TestFilterApplyFields_EveryMemberIsControlled(t *testing.T) {
	full := fullMeta()
	cleared := FilterApplyFields(full, []string{"__select_nothing__"})
	fv, cv := reflect.ValueOf(full), reflect.ValueOf(cleared)
	for i := 0; i < fv.NumField(); i++ {
		name := fv.Type().Field(i).Name
		if _, exempt := notApplyFields[name]; exempt {
			continue
		}
		if fv.Field(i).IsZero() {
			t.Errorf("fullMeta leaves %s zero, so this test cannot see it", name)
		}
		if !cv.Field(i).IsZero() {
			t.Errorf("BookMetadata.%s survives deselecting every apply field: give it an ApplyFields entry (or add it to notApplyFields with the reason)", name)
		}
	}
}

func TestFilterApplyFields_EmptyListAppliesEverything(t *testing.T) {
	assert.Equal(t, fullMeta(), FilterApplyFields(fullMeta(), nil))
}

// Deselecting one field clears exactly that field's values and nothing else.
func TestFilterApplyFields_OnlyTheDeselectedFieldIsCleared(t *testing.T) {
	all := FetchedProvenance(fullMeta())
	for _, f := range ApplyFields {
		t.Run(f.Key, func(t *testing.T) {
			var keep []string
			for _, k := range ApplyFieldKeys() {
				if k != f.Key {
					keep = append(keep, k)
				}
			}
			own := map[string]any{}
			f.provenance(fullMeta(), own)
			got := FetchedProvenance(FilterApplyFields(fullMeta(), keep))
			for k, v := range all {
				if _, mine := own[k]; mine {
					assert.NotContains(t, got, k, "deselected %q still carries %s", f.Key, k)
				} else {
					assert.Equal(t, v, got[k], "deselecting %q disturbed %s", f.Key, k)
				}
			}
		})
	}
}

// Every apply field records a fetched_value.
func TestFetchedProvenance_EveryApplyFieldRecords(t *testing.T) {
	prov := FetchedProvenance(fullMeta())
	for _, f := range ApplyFields {
		t.Run(f.Key, func(t *testing.T) {
			own := map[string]any{}
			f.provenance(fullMeta(), own)
			require.NotEmpty(t, own, "apply field %q records no fetched_value", f.Key)
			for k, v := range own {
				assert.Equal(t, v, prov[k], "%s", k)
			}
		})
	}
}

// applyHarness runs ApplyMetadataCandidate against a MockStore and captures
// the updated book and the fetched_value rows.
type applyHarness struct {
	mu            sync.Mutex
	book          *database.Book
	updated       *database.Book
	fetched       map[string]string
	seriesCreated int
}

func (h *applyHarness) run(t *testing.T, cand MetadataCandidate, fields []string) *FetchMetadataResponse {
	t.Helper()
	h.fetched = map[string]string{}
	mock := &database.MockStore{
		GetBookByIDFunc: func(id string) (*database.Book, error) {
			b := *h.book
			return &b, nil
		},
		UpdateBookFunc: func(id string, b *database.Book) (*database.Book, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			c := *b
			h.updated = &c
			return b, nil
		},
		CreateAuthorFunc: func(name string) (*database.Author, error) {
			return &database.Author{ID: 5, Name: name}, nil
		},
		CreateSeriesFunc: func(name string, _ *int) (*database.Series, error) {
			h.seriesCreated++
			return &database.Series{ID: 9, Name: name}, nil
		},
		UpsertMetadataFieldStateFunc: func(s *database.MetadataFieldState) error {
			if s.FetchedValue != nil {
				h.fetched[s.Field] = *s.FetchedValue
			}
			return nil
		},
	}
	resp, err := NewService(mock).ApplyMetadataCandidate(h.book.ID, cand, fields)
	require.NoError(t, err)
	require.NotNil(t, h.updated, "UpdateBook was not called")
	return resp
}

func candidateFrom(m metadata.BookMetadata) MetadataCandidate {
	return MetadataCandidate{
		Title: m.Title, Author: m.Author, Narrator: m.Narrator, Series: m.Series,
		SeriesPosition: m.SeriesPosition, Year: m.PublishYear, Publisher: m.Publisher,
		ISBN: m.ISBN, ISBN10: m.ISBN10, ISBN13: m.ISBN13, ASIN: m.ASIN, Genre: m.Genre,
		CoverURL: m.CoverURL, Description: m.Description, Language: m.Language,
		Abridged: m.Abridged, Explicit: m.Explicit, Subtitle: m.Subtitle, PageCount: m.PageCount,
		SeriesSecondary: m.SeriesSecondary, SeriesSecondaryPosition: m.SeriesSecondaryPosition,
		DurationSec: m.DurationSec, Source: "Audible",
	}
}

// The candidate carried ASIN but the apply never mapped it, and it carried no
// Genre at all; a selected field lands, a deselected one is untouched.
func TestApplyMetadataCandidate_WritesASINAndGenre_DeselectedUntouched(t *testing.T) {
	oldPub := "Old Pub"
	h := &applyHarness{book: &database.Book{ID: "b1", Title: "Old", Publisher: &oldPub}}
	cand := MetadataCandidate{Title: "New Title", ASIN: "B00TEST123", Genre: "Fantasy", Publisher: "New Pub", Source: "Audible"}

	h.run(t, cand, []string{"title", "asin", "genre"})

	require.NotNil(t, h.updated.ASIN)
	assert.Equal(t, "B00TEST123", *h.updated.ASIN)
	require.NotNil(t, h.updated.Genre)
	assert.Equal(t, "Fantasy", *h.updated.Genre)
	require.NotNil(t, h.updated.Publisher)
	assert.Equal(t, "Old Pub", *h.updated.Publisher, "deselected publisher was written")

	// A batch apply (nil fields) writes them too.
	h.updated = nil
	h.run(t, cand, nil)
	assert.Equal(t, "B00TEST123", *h.updated.ASIN)
	assert.Equal(t, "Fantasy", *h.updated.Genre)
}

// Deselected ISBN writes neither ISBN column; deselected subtitle/abridged/
// page count/runtime/secondary series are untouched.
func TestApplyMetadataCandidate_DeselectedSignalFieldsUntouched(t *testing.T) {
	h := &applyHarness{book: &database.Book{ID: "b1", Title: "Old"}}
	h.run(t, candidateFrom(fullMeta()), []string{"title"})
	u := h.updated
	assert.Nil(t, u.ISBN10, "isbn deselected but ISBN10 written")
	assert.Nil(t, u.ISBN13, "isbn deselected but ISBN13 written")
	assert.Nil(t, u.Subtitle)
	assert.Nil(t, u.Abridged)
	assert.Nil(t, u.PageCount)
	assert.Nil(t, u.AudibleRuntimeMin)
	assert.Nil(t, u.SeriesSecondary)
	assert.Nil(t, u.ASIN)
	assert.Nil(t, u.Genre)
	assert.Equal(t, "New Title", u.Title)
}

func TestApplyMetadataCandidate_SeriesPositionHonored(t *testing.T) {
	seriesID := 7
	cand := MetadataCandidate{Title: "Old", Series: "The Series", SeriesPosition: "4", Source: "Audible"}

	t.Run("series_position alone updates the existing series' position", func(t *testing.T) {
		h := &applyHarness{book: &database.Book{ID: "b1", Title: "Old", SeriesID: &seriesID}}
		h.run(t, cand, []string{"series_position"})
		require.NotNil(t, h.updated.SeriesSequence, "series_position selected but not written")
		assert.Equal(t, 4, *h.updated.SeriesSequence)
		require.NotNil(t, h.updated.SeriesID)
		assert.Equal(t, 7, *h.updated.SeriesID, "series was deselected but repointed")
		assert.Zero(t, h.seriesCreated)
		assert.Contains(t, h.fetched, "series_position")
	})

	t.Run("series without series_position leaves the position alone", func(t *testing.T) {
		h := &applyHarness{book: &database.Book{ID: "b1", Title: "Old"}}
		h.run(t, cand, []string{"series"})
		require.NotNil(t, h.updated.SeriesID)
		assert.Nil(t, h.updated.SeriesSequence, "series_position deselected but written")
	})

	t.Run("both", func(t *testing.T) {
		h := &applyHarness{book: &database.Book{ID: "b1", Title: "Old"}}
		h.run(t, cand, []string{"series", "series_position"})
		require.NotNil(t, h.updated.SeriesSequence)
		assert.Equal(t, 4, *h.updated.SeriesSequence)
	})
}

// columnProvenance maps each Book column an apply writes to the fetched_value
// row that must accompany it.
var columnProvenance = map[string]string{
	"Title": "title", "AuthorID": "author_name", "Narrator": "narrator",
	"Publisher": "publisher", "Language": "language",
	"AudiobookReleaseYear": "audiobook_release_year", "PrintYear": "print_year",
	"ISBN10": "isbn10", "ISBN13": "isbn13", "ASIN": "asin",
	"Description": "description", "Genre": "genre", "Abridged": "abridged", "Explicit": "explicit",
	"Subtitle": "subtitle", "PageCount": "page_count",
	"SeriesSecondary": "series_secondary", "SeriesSecondaryPosition": "series_secondary_position",
	"AudibleRuntimeMin": "audible_runtime_min", "SeriesID": "series_name",
	"SeriesSequence": "series_position", "SeriesPositionRaw": "series_position",
	"CoverURL": "cover_url",
}

// bookkeepingColumns change on every apply but are not provider values.
var bookkeepingColumns = map[string]bool{
	"MetadataReviewStatus": true, "MetadataSource": true, "MetadataSourceHash": true,
	"VersionNotes": true, "MetadataUpdatedAt": true,
}

// End to end: every Book column the apply changed has a fetched_value row. The
// old hand list recorded 8 fields; this walks the real Book struct, so a
// column that starts being written without provenance fails here.
func TestApplyMetadataCandidate_ProvenanceForEveryWrittenField(t *testing.T) {
	before := database.Book{ID: "b1", Title: "Old"}
	h := &applyHarness{book: &before}
	h.run(t, candidateFrom(fullMeta()), nil)

	require.NotNil(t, h.updated.MetadataUpdatedAt)
	require.Nil(t, h.updated.LastWrittenAt)
	bv, av := reflect.ValueOf(before), reflect.ValueOf(*h.updated)
	changed := 0
	for i := 0; i < bv.NumField(); i++ {
		name := bv.Type().Field(i).Name
		if reflect.DeepEqual(bv.Field(i).Interface(), av.Field(i).Interface()) || bookkeepingColumns[name] {
			continue
		}
		changed++
		key, ok := columnProvenance[name]
		if !ok {
			t.Errorf("apply wrote Book.%s but no provenance key is mapped for it", name)
			continue
		}
		assert.Contains(t, h.fetched, key, "apply wrote Book.%s with no fetched_value row %q", name, key)
	}
	assert.Greater(t, changed, 15, "the full candidate should change most columns")

	// And every ApplyField's rows reached the store, JSON-encoded.
	for k, v := range FetchedProvenance(fullMeta()) {
		want, err := json.Marshal(v)
		require.NoError(t, err)
		assert.Equal(t, string(want), h.fetched[k], "fetched_value row %s", k)
	}
}

// fileWorkHarness is a store with one book and one file for the file-side core.
func fileWorkHarness(t *testing.T, rootDir string, autoRename, autoTags bool, filesErr error) (*Service, *[]string, *database.Book) {
	t.Helper()
	orig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(orig) })
	config.SetForTest(func(c *config.Config) {
		libroot.SetForTest(t, rootDir)
		c.AutoRenameOnApply = autoRename
		c.AutoWriteTagsOnApply = autoTags
	})

	book := &database.Book{ID: "b1", Title: "A Book", FilePath: "/lib/a/a.m4b", MetadataReviewStatus: new("matched")}
	var mu sync.Mutex
	mock := &database.MockStore{
		GetBookByIDFunc: func(id string) (*database.Book, error) {
			mu.Lock()
			defer mu.Unlock()
			b := *book
			return &b, nil
		},
		UpdateBookFunc: func(id string, b *database.Book) (*database.Book, error) {
			mu.Lock()
			defer mu.Unlock()
			*book = *b
			return b, nil
		},
		GetBookFilesFunc: func(bookID string) ([]database.BookFile, error) {
			if filesErr != nil {
				return nil, filesErr
			}
			return []database.BookFile{{ID: "f1", BookID: bookID, FilePath: "/lib/a/a.m4b"}}, nil
		},
	}
	svc := NewService(mock)
	var calls []string
	svc.tagWriter = func(_ context.Context, id string) (int, error) {
		calls = append(calls, "tags:"+id)
		return 1, nil
	}
	svc.coverDownload = func(coverURL, destDir, bookID string) (string, error) {
		calls = append(calls, "cover:"+coverURL)
		return filepath.Join(destDir, "covers", bookID+".jpg"), nil
	}
	return svc, &calls, book
}

func countPrefix(calls []string, prefix string) int {
	n := 0
	for _, c := range calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// The write-once guard. Every apply caller used to follow ApplyMetadataFileIO
// (which tags under auto_write_tags_on_apply) with its own write-back.
func TestFinishApplyFileWork_WritesTagsOnce(t *testing.T) {
	tests := []struct {
		autoTags, fileIO, writeTags bool
		want                        int
	}{
		{autoTags: true, fileIO: true, writeTags: true, want: 1},
		// write_back=false: the pipeline must not tag even under auto_write_tags_on_apply.
		{autoTags: true, fileIO: true, writeTags: false, want: 0},
		{autoTags: false, fileIO: true, writeTags: true, want: 1},
		{autoTags: false, fileIO: true, writeTags: false, want: 0},
		{autoTags: true, fileIO: false, writeTags: true, want: 1},
		{autoTags: true, fileIO: false, writeTags: false, want: 0},
	}
	for _, tt := range tests {
		svc, calls, _ := fileWorkHarness(t, "", false, tt.autoTags, nil)
		require.NoError(t, svc.FinishApplyFileWork(context.Background(), "b1", "", tt.fileIO, tt.writeTags, Unattended, nil))
		assert.Equal(t, tt.want, countPrefix(*calls, "tags:"),
			"auto_write_tags=%v fileIO=%v writeTags=%v: tag writes", tt.autoTags, tt.fileIO, tt.writeTags)
	}
}

// Tags are still written after a rename failure, and the rename error is the
// one reported (moved here from the batch path's tests with the logic).
func TestFinishApplyFileWork_RenameFailureStillWritesTags(t *testing.T) {
	svc, calls, _ := fileWorkHarness(t, "", true, false, errors.New("list exploded"))
	svc.tagWriter = func(_ context.Context, id string) (int, error) {
		*calls = append(*calls, "tags:"+id)
		return 0, errors.New("downstream symptom")
	}
	err := svc.FinishApplyFileWork(context.Background(), "b1", "", true, true, Unattended, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "list exploded", "the rename-side fault must win")
	assert.Equal(t, 1, countPrefix(*calls, "tags:"))
}

// The cover is downloaded, before the file work, and the book is repointed.
func TestFinishApplyFileWork_DownloadsCoverFirst(t *testing.T) {
	const cover = "https://covers.example.test/new.jpg"
	svc, calls, book := fileWorkHarness(t, t.TempDir(), false, false, nil)
	require.NoError(t, svc.FinishApplyFileWork(context.Background(), "b1", cover, true, true, Unattended, nil))
	assert.Equal(t, []string{"cover:" + cover, "tags:b1"}, *calls)
	require.NotNil(t, book.CoverURL)
	assert.Equal(t, "/api/v1/covers/local/b1.jpg", *book.CoverURL)
}

// The caller's scan stand-down checkpoint is re-run before each file-writing
// step. Losing the hold stops the sequel at that step: nothing after it runs,
// and the error names the step. The file I/O is observed through the tag write
// the pipeline performs under auto_write_tags_on_apply.
func TestFinishApplyFileWork_StopsWhereStandDownIsLost(t *testing.T) {
	const cover = "https://covers.example.test/new.jpg"
	lost := errors.New("scan stand-down lost")
	tests := []struct {
		name              string
		fileIO, writeTags bool
		failOnCall        int
		wantCalls         []string
		wantStep          string
	}{
		{"cover download", true, true, 1, nil, "the cover download"},
		{"file I/O", true, false, 2, []string{"cover:" + cover}, "the file I/O"},
		{"tag write", false, true, 2, []string{"cover:" + cover}, "the tag write"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, calls, _ := fileWorkHarness(t, t.TempDir(), false, true, nil)
			n := 0
			checkpoint := func() error {
				n++
				if n >= tt.failOnCall {
					return lost
				}
				return nil
			}
			err := svc.FinishApplyFileWork(context.Background(), "b1", cover, tt.fileIO, tt.writeTags, Unattended, checkpoint)
			require.ErrorIs(t, err, lost)
			assert.Contains(t, err.Error(), "stopped before "+tt.wantStep)
			assert.Equal(t, tt.wantCalls, *calls, "a step ran after the stand-down was lost")
		})
	}
}

// Auto-fetch writes tags only under write_back_metadata (off by default), and
// auto_write_tags_on_apply -- a setting for explicit applies, on by default --
// has no say. Routing auto-fetch through the apply pipeline once made the
// Fetch button retag (and rename) a library book under default config.
func TestFetchMetadataForBook_WritesTagsThroughSharedPath(t *testing.T) {
	tests := []struct {
		writeBackMetadata, autoTags bool
		want                        int
	}{
		{writeBackMetadata: false, autoTags: true, want: 0},
		{writeBackMetadata: true, autoTags: true, want: 1},
		{writeBackMetadata: true, autoTags: false, want: 1},
		{writeBackMetadata: false, autoTags: false, want: 0},
	}
	for _, tt := range tests {
		// Under root_dir: auto-fetch touches files only for a book that already
		// has a library copy there.
		svc, calls, _ := fileWorkHarness(t, "/lib", false, tt.autoTags, nil)
		config.SetForTest(func(c *config.Config) { c.WriteBackMetadata = tt.writeBackMetadata })
		var scheduled []string
		svc.fileWorkScheduler = func(bookID string, _ FetchIntent, work func()) {
			scheduled = append(scheduled, bookID)
			work()
		}
		svc.overrideSources = []metadata.MetadataSource{fakeSource{
			name:    "Audible",
			results: []metadata.BookMetadata{{Title: "A Book", Author: "Some Author", Genre: "Fantasy"}},
		}}
		_, err := svc.FetchMetadataForBook(context.Background(), "b1", Unattended)
		require.NoError(t, err)
		assert.Equal(t, []string{"b1"}, scheduled, "the file work goes through the scheduler (the pool)")
		assert.Equal(t, tt.want, countPrefix(*calls, "tags:"),
			"write_back_metadata=%v auto_write_tags=%v: tag writes", tt.writeBackMetadata, tt.autoTags)
	}
}

// The web apply dialogs render the fields from ONE shared list; it must name
// exactly ApplyFields, in the same order.
func TestApplyFieldsMatchWebList(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "web", "src", "config", "metadataApplyFields.ts"))
	require.NoError(t, err)
	block := regexp.MustCompile(`METADATA_APPLY_FIELDS = \[([\s\S]*?)\] as const`).FindSubmatch(src)
	require.NotNil(t, block, "METADATA_APPLY_FIELDS not found in the web list")
	var web []string
	for _, m := range regexp.MustCompile(`'([a-z0-9_]+)'`).FindAllSubmatch(block[1], -1) {
		web = append(web, string(m[1]))
	}
	assert.Equal(t, ApplyFieldKeys(), web)
}

func TestPathUnderRoot(t *testing.T) {
	tests := []struct {
		p, root string
		want    bool
	}{
		{"/library/a/b.m4b", "/library", true},
		{"/library", "/library", true},
		{"/library/a", "/library/", true},
		{"/library-old/a.m4b", "/library", false},
		{"/librarything", "/library", false},
		{"", "/library", false},
		{"/library/a", "", false},
		{"/x/y", "/", true},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, pathUnderRoot(tt.p, tt.root), "pathUnderRoot(%q, %q)", tt.p, tt.root)
	}
}

// protectedSetup makes a library root and an iTunes tree that isProtectedPath
// flags, both real directories under one temp dir.
func protectedSetup(t *testing.T) (root, itunes string) {
	t.Helper()
	orig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(orig) })
	base := t.TempDir()
	root, itunes = filepath.Join(base, "library"), filepath.Join(base, "itunes")
	require.NoError(t, os.MkdirAll(root, 0o755))
	require.NoError(t, os.MkdirAll(itunes, 0o755))
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(root) })
	cowV1 := filepath.Join(itunes, "iTunes Library.xml")
	config.SetForTest(func(c *config.Config) { c.ITunes.LibraryReadPath = cowV1 })
	config.SetForTest(func(c *config.Config) { c.ITunes.LibraryITLPath = "" })
	return root, itunes
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
}

// A version sibling under root_dir is not "the library copy" while one of its
// file rows still points into the iTunes tree.
func TestExistingLibraryCopy_RejectsSiblingWithProtectedFileRow(t *testing.T) {
	root, itunes := protectedSetup(t)
	vg := "vg1"
	book := &database.Book{ID: "orig", FilePath: filepath.Join(itunes, "a.m4b"), VersionGroupID: &vg}
	sib := database.Book{ID: "lib1", FilePath: filepath.Join(root, "A", "a"), VersionGroupID: &vg}
	rows := map[string][]database.BookFile{
		"lib1": {{ID: "f1", BookID: "lib1", FilePath: filepath.Join(root, "A", "a", "01.m4b")}},
	}
	svc := NewService(&database.MockStore{
		GetBooksByVersionGroupFunc: func(string) ([]database.Book, error) { return []database.Book{*book, sib}, nil },
		GetBookFilesFunc:           func(id string) ([]database.BookFile, error) { return rows[id], nil },
	})

	got, ok := svc.existingLibraryCopy(book)
	require.True(t, ok)
	require.NotNil(t, got)
	assert.Equal(t, "lib1", got.ID, "a clean sibling is the library copy")

	rows["lib1"] = append(rows["lib1"], database.BookFile{ID: "f2", BookID: "lib1", FilePath: filepath.Join(itunes, "Music", "02.m4b")})
	got, ok = svc.existingLibraryCopy(book)
	assert.False(t, ok)
	assert.Nil(t, got, "a sibling with an iTunes file row is not a library copy")
	target, err := svc.fileWorkTarget(book, "", Unattended)
	require.NoError(t, err)
	assert.Nil(t, target, "a job that locked no copy writes nothing")
	assert.False(t, svc.autoFetchHasLibraryCopy(book))
}

// The rename leg drops every entry whose source is protected. The library
// file is renamed (so the pipeline did run); the iTunes file is never moved.
func TestRunApplyPipeline_NeverMovesAProtectedFileRow(t *testing.T) {
	root, itunes := protectedSetup(t)
	config.SetForTest(func(c *config.Config) {
		c.AutoRenameOnApply = true
		c.AutoWriteTagsOnApply = false
	})
	bookDir := filepath.Join(root, "Old Place")
	libFile := filepath.Join(bookDir, "01.m4b")
	itFile := filepath.Join(itunes, "Music", "02.m4b")
	writeFile(t, libFile, "library audio")
	writeFile(t, itFile, "itunes audio")

	book := &database.Book{ID: "lib1", Title: "A Book", FilePath: bookDir}
	var mu sync.Mutex
	files := []database.BookFile{
		{ID: "f1", BookID: "lib1", FilePath: libFile},
		{ID: "f2", BookID: "lib1", FilePath: itFile},
	}
	svc := NewService(&database.MockStore{
		GetBookByIDFunc: func(string) (*database.Book, error) { b := *book; return &b, nil },
		GetBookFilesFunc: func(string) ([]database.BookFile, error) {
			mu.Lock()
			defer mu.Unlock()
			return append([]database.BookFile(nil), files...), nil
		},
	})
	_, err := svc.runApplyPipeline(context.Background(), "lib1", book, "lib1", Unattended, true, true, nil)

	_, itErr := os.Stat(itFile)
	require.NoError(t, itErr, "the iTunes file must stay where it is (pipeline err: %v)", err)
	got, _ := os.ReadFile(itFile)
	assert.Equal(t, "itunes audio", string(got))
	_, libErr := os.Stat(libFile)
	assert.True(t, os.IsNotExist(libErr), "the library file should have been renamed, proving the rename ran (pipeline err: %v)", err)
}

// Auto-fetch never creates a library copy. A protected book with none gets no
// file work; the same book with a clean library sibling gets it, once.
func TestFinishAutoFetchFileWork_NeverCreatesALibraryCopy(t *testing.T) {
	root, itunes := protectedSetup(t)
	config.SetForTest(func(c *config.Config) {
		c.AutoRenameOnApply = false
		c.AutoWriteTagsOnApply = true
	})
	vg := "vg1"
	book := &database.Book{ID: "b1", Title: "A Book", FilePath: filepath.Join(itunes, "a.m4b"), VersionGroupID: &vg}
	var siblings []database.Book
	svc := NewService(&database.MockStore{
		// A read by id returns that row: the file steps re-read the locked
		// library copy by id and check it is still one.
		GetBookByIDFunc: func(id string) (*database.Book, error) {
			for _, sib := range siblings {
				if sib.ID == id {
					return &sib, nil
				}
			}
			b := *book
			return &b, nil
		},
		GetBooksByVersionGroupFunc: func(string) ([]database.Book, error) { return siblings, nil },
		GetBookFilesFunc: func(id string) ([]database.BookFile, error) {
			return []database.BookFile{{ID: "f-" + id, BookID: id, FilePath: filepath.Join(root, "A Book", "a.m4b")}}, nil
		},
		CreateBookFunc: func(*database.Book) (*database.Book, error) {
			t.Error("auto-fetch created a book row (a library copy)")
			return nil, errors.New("refused")
		},
	})
	var tags []string
	svc.tagWriter = func(_ context.Context, id string) (int, error) { tags = append(tags, id); return 1, nil }

	require.NoError(t, svc.FinishAutoFetchFileWork(context.Background(), "b1", "", true, Unattended))
	assert.Empty(t, tags, "no library copy: auto-fetch must not touch the files")

	siblings = []database.Book{*book, {ID: "lib1", Title: "A Book", FilePath: filepath.Join(root, "A Book"), VersionGroupID: &vg}}
	locks := &testPathLocks{}
	svc.SetPathLocker(locks.lock)
	require.NoError(t, svc.FinishAutoFetchFileWork(context.Background(), "b1", "", true, Unattended))
	// The tag write is asked for b1; writeBackForBook resolves the copy. The
	// locks show which files were written: lib1's, under lib1's book lock.
	assert.Equal(t, []string{"b1"}, tags, "an existing library copy gets the file work, tagged once")
	assert.Contains(t, locks.taken(), filepath.Join(root, "A Book"), "the file work must write the library copy's files")
	assert.Contains(t, locks.taken(), bookLockKey("lib1"), "the library copy must be book-locked")
	assert.NotContains(t, locks.taken(), book.FilePath, "the protected original is never written")
}

// With no pool wired (organize's per-call service) auto-fetch touches no file.
func TestFetchMetadataForBook_NoPoolTouchesNoFiles(t *testing.T) {
	svc, calls, _ := fileWorkHarness(t, "/lib", true, true, nil)
	config.SetForTest(func(c *config.Config) { c.WriteBackMetadata = true })
	svc.overrideSources = []metadata.MetadataSource{fakeSource{
		name:    "Audible",
		results: []metadata.BookMetadata{{Title: "A Book", Author: "Some Author"}},
	}}
	_, err := svc.FetchMetadataForBook(context.Background(), "b1", Unattended)
	require.NoError(t, err)
	assert.Zero(t, countPrefix(*calls, "tags:"))
}

// Auto-fetch writes a series position only together with a series name.
func TestFetchMetadataForBook_PositionNeedsASeriesName(t *testing.T) {
	for _, tt := range []struct {
		series  string
		wantPos bool
	}{{"", false}, {"The Saga", true}} {
		svc, _, book := fileWorkHarness(t, "", false, false, nil)
		existing := 7
		book.SeriesID = &existing
		ms := svc.db.(*database.MockStore)
		ms.GetSeriesByNameFunc = func(string, *int) (*database.Series, error) { return &database.Series{ID: 9, Name: tt.series}, nil }
		svc.overrideSources = []metadata.MetadataSource{fakeSource{
			name:    "Audible",
			results: []metadata.BookMetadata{{Title: "A Book", Author: "Some Author", Series: tt.series, SeriesPosition: "3"}},
		}}
		_, err := svc.FetchMetadataForBook(context.Background(), "b1", Unattended)
		require.NoError(t, err)
		if tt.wantPos {
			require.NotNil(t, book.SeriesSequence, "series %q", tt.series)
			assert.Equal(t, 3, *book.SeriesSequence)
		} else {
			assert.Nil(t, book.SeriesSequence, "a position with no series name was pinned onto series %d", existing)
		}
	}
}

// A failed cover download leaves the previous (renderable) cover, never the
// provider's remote url, which the UI cannot display.
func TestFetchMetadataForBook_FailedCoverDownloadKeepsPreviousCover(t *testing.T) {
	svc, _, book := fileWorkHarness(t, t.TempDir(), false, false, nil)
	prev := "/api/v1/covers/local/b1.jpg"
	book.CoverURL = &prev
	svc.coverDownload = func(string, string, string) (string, error) { return "", errors.New("provider 503") }
	svc.overrideSources = []metadata.MetadataSource{fakeSource{
		name:    "Audible",
		results: []metadata.BookMetadata{{Title: "A Book", Author: "Some Author", CoverURL: "https://covers.example.test/new.jpg"}},
	}}
	_, err := svc.FetchMetadataForBook(context.Background(), "b1", Unattended)
	require.NoError(t, err)
	require.NotNil(t, book.CoverURL)
	assert.Equal(t, prev, *book.CoverURL)
}

// testPathLocks is a keyed mutex standing in for the server's pathLocks, which
// metafetch cannot import. It records every key taken.
type testPathLocks struct {
	mu   sync.Mutex
	m    map[string]*sync.Mutex
	keys []string
}

func (l *testPathLocks) lock(p string) func() {
	l.mu.Lock()
	if l.m == nil {
		l.m = map[string]*sync.Mutex{}
	}
	m, ok := l.m[p]
	if !ok {
		m = &sync.Mutex{}
		l.m[p] = m
	}
	l.keys = append(l.keys, p)
	l.mu.Unlock()
	m.Lock()
	var once sync.Once
	return func() { once.Do(m.Unlock) }
}

func (l *testPathLocks) taken() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.keys...)
}

// An auto-fetch of book A, whose files live in its library copy B, and a
// manual apply of B write the same files, so they must serialize on B's path.
// Auto-fetch used to lock A's protected path (which nothing writes) around the
// whole job while the pipeline wrote B's files, so the two ran at once. Both
// tag-write sites are covered: the pipeline's (auto_write_tags_on_apply) and
// the sequel's own.
func TestFileWork_AutoFetchAndManualApplySerializeOnLibraryCopyPath(t *testing.T) {
	for _, autoTags := range []bool{false, true} {
		t.Run(fmt.Sprintf("auto_write_tags=%v", autoTags), func(t *testing.T) {
			root, itunes := protectedSetup(t)
			config.SetForTest(func(c *config.Config) {
				c.AutoRenameOnApply = false
				c.AutoWriteTagsOnApply = autoTags
			})
			vg := "vg1"
			a := database.Book{ID: "a", Title: "A Book", FilePath: filepath.Join(itunes, "a.m4b"), VersionGroupID: &vg}
			b := database.Book{ID: "b", Title: "A Book", FilePath: filepath.Join(root, "A Book"), VersionGroupID: &vg}
			books := map[string]database.Book{"a": a, "b": b}
			svc := NewService(&database.MockStore{
				GetBookByIDFunc: func(id string) (*database.Book, error) {
					bk, ok := books[id]
					if !ok {
						return nil, nil
					}
					return &bk, nil
				},
				GetBooksByVersionGroupFunc: func(string) ([]database.Book, error) { return []database.Book{a, b}, nil },
				GetBookFilesFunc: func(id string) ([]database.BookFile, error) {
					return []database.BookFile{{ID: "f-" + id, BookID: id, FilePath: filepath.Join(books[id].FilePath, "01.m4b")}}, nil
				},
			})

			// A's tag write parks inside the writer, holding whatever lock it
			// took. B's job is started only then, and must not reach its own tag
			// write until A is released: both write B's files. Deterministic in
			// the failing direction -- no race between two sleeps decides it.
			entered := make(chan string, 2)
			proceed := make(chan struct{})
			svc.tagWriter = func(_ context.Context, id string) (int, error) {
				entered <- id
				<-proceed
				return 1, nil
			}
			locks := &testPathLocks{}
			svc.SetPathLocker(locks.lock)

			var wg sync.WaitGroup
			wg.Go(func() {
				assert.NoError(t, svc.FinishAutoFetchFileWork(context.Background(), "a", "", true, Unattended))
			})
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				close(proceed)
				t.Fatal("auto-fetch of A never reached its tag write")
			}
			wg.Go(func() {
				assert.NoError(t, svc.FinishApplyFileWork(context.Background(), "b", "", true, true, Unattended, nil))
			})
			select {
			case id := <-entered:
				t.Errorf("the manual apply of B reached its tag write (id %q) while auto-fetch of A was writing B's files", id)
			case <-time.After(200 * time.Millisecond):
			}
			close(proceed)
			wg.Wait()

			keys := locks.taken()
			assert.Contains(t, keys, b.FilePath, "the file work must lock the library copy's path")
			assert.NotContains(t, keys, a.FilePath, "A's protected path is never written; a lock on it guards nothing")

			// A manual apply of A itself writes B's files too (through the rename
			// pipeline when auto_write_tags_on_apply is on), so its path locks
			// must name B's path and never A's.
			svc.tagWriter = func(context.Context, string) (int, error) { return 1, nil }
			manual := &testPathLocks{}
			svc.SetPathLocker(manual.lock)
			require.NoError(t, svc.FinishApplyFileWork(context.Background(), "a", "", true, true, Unattended, nil))
			assert.Contains(t, manual.taken(), b.FilePath, "a manual apply of A must lock its library copy's path")
			assert.NotContains(t, manual.taken(), a.FilePath, "a manual apply of A must never key a lock on A's protected path")
		})
	}
}

// copyHarness is two protected versions of one book, A and C, with no library
// copy yet. libraryCopyMaker stands in for the organizer: it records each call
// and adds copy S under root_dir to the version group.
type copyHarness struct {
	mu    sync.Mutex
	books map[string]database.Book
	made  int
	// failFirst makes the first copy attempt fail, as OrganizeOneBook or
	// CreateOrganizedVersion can.
	failFirst bool
	// protectedRow gives copy S a present file row left in the iTunes tree.
	protectedRow bool
	// coverAtCopy is the cover_url of the book handed to the copy maker.
	coverAtCopy string
	// unlinked puts copy S in another version group, as when
	// CreateOrganizedVersion fails to write the group link onto the original.
	unlinked bool
	// failReads makes the next N GetBookByID calls fail.
	failReads int
}

func newCopyHarness(t *testing.T) (*Service, *copyHarness) {
	t.Helper()
	root, itunes := protectedSetup(t)
	config.SetForTest(func(c *config.Config) {
		c.AutoRenameOnApply = false
		c.AutoWriteTagsOnApply = false
	})
	vg := "vg1"
	h := &copyHarness{books: map[string]database.Book{
		"a": {ID: "a", Title: "A Book", FilePath: filepath.Join(itunes, "a.m4b"), VersionGroupID: &vg, MetadataReviewStatus: new("matched")},
		"c": {ID: "c", Title: "A Book", FilePath: filepath.Join(itunes, "c.m4b"), VersionGroupID: &vg, MetadataReviewStatus: new("matched")},
	}}
	get := func(id string) (database.Book, bool) {
		h.mu.Lock()
		defer h.mu.Unlock()
		b, ok := h.books[id]
		return b, ok
	}
	svc := NewService(&database.MockStore{
		GetBookByIDFunc: func(id string) (*database.Book, error) {
			h.mu.Lock()
			if h.failReads > 0 {
				h.failReads--
				h.mu.Unlock()
				return nil, errors.New("transient read error")
			}
			h.mu.Unlock()
			b, ok := get(id)
			if !ok {
				return nil, nil
			}
			return &b, nil
		},
		GetBooksByVersionGroupFunc: func(group string) ([]database.Book, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var out []database.Book
			for _, id := range []string{"a", "c", "s"} {
				if b, ok := h.books[id]; ok && b.VersionGroupID != nil && *b.VersionGroupID == group {
					out = append(out, b)
				}
			}
			return out, nil
		},
		GetBookFilesFunc: func(id string) ([]database.BookFile, error) {
			b, _ := get(id)
			files := []database.BookFile{{ID: "f-" + id, BookID: id, FilePath: filepath.Join(b.FilePath, "01.m4b")}}
			h.mu.Lock()
			defer h.mu.Unlock()
			if id == "s" && h.protectedRow {
				files = append(files, database.BookFile{ID: "f-s-left", BookID: "s", FilePath: filepath.Join(itunes, "left.m4b")})
			}
			return files, nil
		},
		UpdateBookFunc: func(id string, b *database.Book) (*database.Book, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.books[id] = *b
			return b, nil
		},
	})
	svc.libraryCopyMaker = func(b *database.Book) *database.Book {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.made++
		if b.CoverURL != nil {
			h.coverAtCopy = *b.CoverURL
		}
		if h.failFirst && h.made == 1 {
			return nil
		}
		s := database.Book{ID: "s", Title: b.Title, FilePath: filepath.Join(root, "A Book"), VersionGroupID: &vg}
		if h.unlinked {
			other := "vg-other"
			s.VersionGroupID = &other
		}
		h.books["s"] = s
		return &s
	}
	return svc, h
}

// A library copy the job itself creates is locked for the whole job. An apply
// of A makes copy S. The copy used to be looked up only when the job started,
// so A's job never held S's book lock, and an apply of C that started once S
// existed locked S and wrote S's files alongside A's job.
//
// C starts only once A's job is writing, so A's job is the one that makes S.
// Two jobs that reach the create step at the same moment are
// TestFinishApplyFileWork_TwoVersionsMakeOneLibraryCopy.
func TestFinishApplyFileWork_LocksALibraryCopyItCreates(t *testing.T) {
	svc, h := newCopyHarness(t)
	entered := make(chan string, 4)
	proceed := make(chan struct{})
	svc.tagWriter = func(_ context.Context, id string) (int, error) {
		entered <- "tags:" + id
		<-proceed
		return 1, nil
	}
	svc.coverDownload = func(coverURL, destDir, bookID string) (string, error) {
		entered <- "cover:" + bookID
		return filepath.Join(destDir, "covers", bookID+".jpg"), nil
	}
	locks := &testPathLocks{}
	svc.SetPathLocker(locks.lock)

	var wg sync.WaitGroup
	wg.Go(func() {
		assert.NoError(t, svc.FinishApplyFileWork(context.Background(), "a", "", true, true, Unattended, nil))
	})
	select {
	case got := <-entered:
		require.Equal(t, "tags:a", got)
	case <-time.After(5 * time.Second):
		close(proceed)
		t.Fatal("the apply of A never reached its tag write")
	}
	wg.Go(func() {
		assert.NoError(t, svc.FinishApplyFileWork(context.Background(), "c", "https://covers.example.test/c.jpg", true, true, Unattended, nil))
	})
	// C's cover download writes only C's own covers file, so it may run now.
	// Nothing of C's may touch the copy's files while A's job holds them.
	deadline := time.After(200 * time.Millisecond)
wait:
	for {
		select {
		case got := <-entered:
			if got != "cover:c" {
				t.Errorf("the apply of C reached %s while the apply of A was writing the library copy it made", got)
			}
		case <-deadline:
			break wait
		}
	}
	close(proceed)
	wg.Wait()

	assert.Contains(t, locks.taken(), bookLockKey("s"), "the copy A's job made must be book-locked")
	h.mu.Lock()
	defer h.mu.Unlock()
	assert.Contains(t, locks.taken(), h.books["s"].FilePath, "the file steps must find the copy and write its files, not skip them")
	assert.Equal(t, 1, h.made, "one library copy, made by A's job; C's job, started after it, uses it")
}

// Making a library copy writes rows and files, so a lost scan stand-down stops
// the job before the copy is made.
func TestFinishApplyFileWork_NoLibraryCopyAfterStandDownLost(t *testing.T) {
	svc, h := newCopyHarness(t)
	svc.SetPathLocker((&testPathLocks{}).lock)
	lost := errors.New("scan stand-down lost")
	// The cover download's check passes; the next one, before the copy, fails.
	var checks int
	err := svc.FinishApplyFileWork(context.Background(), "a", "", true, true, Unattended, func() error {
		checks++
		if checks == 1 {
			return nil
		}
		return lost
	})
	require.ErrorIs(t, err, lost)
	assert.Contains(t, err.Error(), "creating the library copy")
	h.mu.Lock()
	defer h.mu.Unlock()
	assert.Zero(t, h.made, "no library copy may be made once the stand-down is lost")
}

// A library copy that cannot be made stops the job. It used to carry on under
// the book's own lock alone, and a later step's retry made the copy with no
// lock on it, so another version's apply could write it alongside this job.
func TestFinishApplyFileWork_FailedLibraryCopyStopsTheJob(t *testing.T) {
	svc, h := newCopyHarness(t)
	h.failFirst = true
	svc.SetPathLocker((&testPathLocks{}).lock)
	var tags []string
	svc.tagWriter = func(_ context.Context, id string) (int, error) { tags = append(tags, id); return 1, nil }

	err := svc.FinishApplyFileWork(context.Background(), "a", "", true, true, Unattended, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not create its library copy")
	assert.Empty(t, tags, "no tags may be written when the library copy could not be made")
	h.mu.Lock()
	defer h.mu.Unlock()
	assert.Equal(t, 1, h.made, "one attempt, in the lock step; no later step may retry it unlocked")
}

// A copy the file steps would not find -- a file row left in the iTunes tree --
// is an error, not a job whose every step skips without a word.
func TestFinishApplyFileWork_UnusableNewCopyIsAnError(t *testing.T) {
	svc, h := newCopyHarness(t)
	h.protectedRow = true
	svc.SetPathLocker((&testPathLocks{}).lock)
	var tags []string
	svc.tagWriter = func(_ context.Context, id string) (int, error) { tags = append(tags, id); return 1, nil }

	err := svc.FinishApplyFileWork(context.Background(), "a", "", true, true, Unattended, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not usable")
	assert.Contains(t, err.Error(), "protected tree")
	assert.Empty(t, tags, "no tags may be written for a copy the steps cannot find")
}

// A copy the original is not linked to is not usable either, and the error
// says so rather than blaming a protected file row.
func TestFinishApplyFileWork_UnlinkedNewCopyNamesTheCause(t *testing.T) {
	svc, h := newCopyHarness(t)
	h.unlinked = true
	svc.SetPathLocker((&testPathLocks{}).lock)
	svc.tagWriter = func(context.Context, string) (int, error) { return 1, nil }

	err := svc.FinishApplyFileWork(context.Background(), "a", "", true, true, Unattended, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not linked to the copy's version group")
	assert.NotContains(t, err.Error(), "protected tree")
}

// A failed read when the job resolves its library copy stops the job. It used
// to carry on, and the file steps -- whose own read could succeed -- resolved
// and wrote the copy without its lock.
func TestFinishApplyFileWork_ReadErrorAtTheCopyLockStopsTheJob(t *testing.T) {
	svc, h := newCopyHarness(t)
	h.failReads = 1
	svc.SetPathLocker((&testPathLocks{}).lock)
	var tags []string
	svc.tagWriter = func(_ context.Context, id string) (int, error) { tags = append(tags, id); return 1, nil }

	err := svc.FinishApplyFileWork(context.Background(), "a", "", true, true, Unattended, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "transient read error")
	assert.Empty(t, tags, "no file step may run after the copy could not be resolved")
}

// The file steps never make a library copy; lockLibraryCopy is the only place
// one is made. A step that could would make it outside that lock. No tagWriter
// stub here: writeTags returns through the stub before it reads the copy
// policy, so a stub would hide a tag step that creates a copy.
func TestFinishFileWork_NeverCreatesALibraryCopy(t *testing.T) {
	svc, h := newCopyHarness(t)
	config.SetForTest(func(c *config.Config) {
		c.AutoRenameOnApply = true
		c.AutoWriteTagsOnApply = true
	})

	_ = svc.finishFileWork(context.Background(), "a", "", true, true, Unattended, nil, nil)
	h.mu.Lock()
	defer h.mu.Unlock()
	assert.Zero(t, h.made, "a file step made a library copy")
}

// A library copy the job makes carries the cover the job just downloaded. The
// copy used to be made before the download, so it kept the provider's cover
// URL, and on a rename-only apply nothing re-synced it.
func TestFinishApplyFileWork_NewLibraryCopyGetsTheDownloadedCover(t *testing.T) {
	svc, h := newCopyHarness(t)
	svc.SetPathLocker((&testPathLocks{}).lock)
	svc.tagWriter = func(context.Context, string) (int, error) { return 1, nil }
	svc.coverDownload = func(coverURL, destDir, bookID string) (string, error) {
		return filepath.Join(destDir, "covers", bookID+".jpg"), nil
	}

	require.NoError(t, svc.FinishApplyFileWork(context.Background(), "a", "https://covers.example.test/a.jpg", true, false, Unattended, nil))
	h.mu.Lock()
	defer h.mu.Unlock()
	require.Equal(t, 1, h.made)
	assert.Equal(t, "/api/v1/covers/local/a.jpg", h.coverAtCopy, "the new copy must inherit the downloaded cover")
}

// Auto-fetch never renames, and writes tags only under write_back_metadata --
// with the explicit-apply switches at their shipped defaults (both on). It used
// to run the apply rename pipeline, so the Fetch button moved a library book's
// files to the naming-pattern path and retagged them under default config.
func TestFinishAutoFetchFileWork_NeverRenamesAndTagsOnlyUnderWriteBack(t *testing.T) {
	for _, writeBack := range []bool{false, true} {
		t.Run(fmt.Sprintf("write_back_metadata=%v", writeBack), func(t *testing.T) {
			root, _ := protectedSetup(t)
			config.SetForTest(func(c *config.Config) {
				c.AutoRenameOnApply = true
				c.AutoWriteTagsOnApply = true
			})
			bookDir := filepath.Join(root, "Old Place")
			libFile := filepath.Join(bookDir, "01.m4b")
			writeFile(t, libFile, "library audio")
			book := &database.Book{ID: "lib1", Title: "A Book", FilePath: bookDir}
			svc := NewService(&database.MockStore{
				GetBookByIDFunc: func(string) (*database.Book, error) { b := *book; return &b, nil },
				GetBookFilesFunc: func(string) ([]database.BookFile, error) {
					return []database.BookFile{{ID: "f1", BookID: "lib1", FilePath: libFile}}, nil
				},
			})
			var tags []string
			svc.tagWriter = func(_ context.Context, id string) (int, error) { tags = append(tags, id); return 1, nil }

			require.NoError(t, svc.FinishAutoFetchFileWork(context.Background(), "lib1", "", writeBack, Unattended))

			got, err := os.ReadFile(libFile)
			require.NoError(t, err, "auto-fetch moved the book's file")
			assert.Equal(t, "library audio", string(got))
			if writeBack {
				assert.Equal(t, []string{"lib1"}, tags, "write_back_metadata on: the tags are written once")
			} else {
				assert.Empty(t, tags, "write_back_metadata off: auto-fetch must not write tags")
			}
		})
	}
}

// Two file-work jobs for the same book run one after the other. The second
// used to start while the first was still writing, keyed on a path it had read
// before the first job's rename moved the files.
func TestFinishApplyFileWork_SameBookJobsSerialize(t *testing.T) {
	svc, _, _ := fileWorkHarness(t, t.TempDir(), false, false, nil)
	entered := make(chan string, 4)
	proceed := make(chan struct{})
	svc.tagWriter = func(_ context.Context, id string) (int, error) {
		entered <- "tags"
		<-proceed
		return 1, nil
	}
	svc.coverDownload = func(coverURL, destDir, bookID string) (string, error) {
		entered <- "cover:" + coverURL
		return filepath.Join(destDir, "covers", bookID+".jpg"), nil
	}
	locks := &testPathLocks{}
	svc.SetPathLocker(locks.lock)
	next := func() string {
		select {
		case got := <-entered:
			return got
		case <-time.After(5 * time.Second):
			close(proceed)
			t.Fatal("the first job stalled")
			return ""
		}
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		assert.NoError(t, svc.FinishApplyFileWork(context.Background(), "b1", "https://covers.example.test/x.jpg", false, true, Unattended, nil))
	})
	require.Equal(t, "cover:https://covers.example.test/x.jpg", next())
	require.Equal(t, "tags", next())
	wg.Go(func() {
		assert.NoError(t, svc.FinishApplyFileWork(context.Background(), "b1", "https://covers.example.test/y.jpg", false, true, Unattended, nil))
	})
	select {
	case got := <-entered:
		t.Errorf("a second job on the same book started (%s) while the first was writing its tags", got)
	case <-time.After(200 * time.Millisecond):
	}
	close(proceed)
	wg.Wait()
	assert.Contains(t, locks.taken(), bookLockKey("b1"))
}

// Auto-fetch keeps a cover the book already has; only an explicit apply
// replaces it. Before the apply-writes change auto-fetch used DownloadCoverArt
// (since deleted), which skipped an existing file, and that change had routed it through the
// replace path.
func TestAutoFetchKeepsExistingCover_ApplyReplacesIt(t *testing.T) {
	const cover = "https://covers.example.test/new.jpg"
	root := t.TempDir()
	svc, calls, book := fileWorkHarness(t, root, false, false, nil)
	writeFile(t, filepath.Join(root, "covers", "b1.jpg"), "hand-picked")

	require.NoError(t, svc.FinishAutoFetchFileWork(context.Background(), "b1", cover, false, Unattended))
	assert.Zero(t, countPrefix(*calls, "cover:"), "auto-fetch replaced an existing cover")
	require.NotNil(t, book.CoverURL)
	assert.Equal(t, "/api/v1/covers/local/b1.jpg", *book.CoverURL, "the kept cover is the one served")

	// The no-pool auto-fetch path (organize's per-call service) keeps it too.
	svc.overrideSources = []metadata.MetadataSource{fakeSource{
		name:    "Audible",
		results: []metadata.BookMetadata{{Title: "A Book", Author: "Some Author", CoverURL: cover}},
	}}
	_, err := svc.FetchMetadataForBook(context.Background(), "b1", Unattended)
	require.NoError(t, err)
	assert.Zero(t, countPrefix(*calls, "cover:"), "the no-pool auto-fetch path replaced an existing cover")

	// An explicit apply replaces it.
	require.NoError(t, svc.FinishApplyFileWork(context.Background(), "b1", cover, false, false, Unattended, nil))
	assert.Equal(t, 1, countPrefix(*calls, "cover:"), "an explicit apply must replace the cover")
}

// Two applies on two versions of one book with no library copy make ONE copy
// between them, and both write it. Each holds only its own book's lock, so
// both used to find no copy and both make one: two library copies in one
// version group. A's copy maker parks; C must not reach the maker meanwhile.
func TestFinishApplyFileWork_TwoVersionsMakeOneLibraryCopy(t *testing.T) {
	svc, h := newCopyHarness(t)
	locks := &testPathLocks{}
	svc.SetPathLocker(locks.lock)
	svc.tagWriter = func(context.Context, string) (int, error) { return 1, nil }
	entered := make(chan string, 2)
	proceed := make(chan struct{})
	inner := svc.libraryCopyMaker
	// Parks OUTSIDE h.mu. Parking inside it would serialize the second job on
	// the harness mutex and hide a missing version-group lock.
	svc.libraryCopyMaker = func(b *database.Book) *database.Book {
		entered <- b.ID
		<-proceed
		return inner(b)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		assert.NoError(t, svc.FinishApplyFileWork(context.Background(), "a", "", true, true, Unattended, nil))
	})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(proceed)
		t.Fatal("the apply of A never reached the copy maker")
	}
	wg.Go(func() {
		assert.NoError(t, svc.FinishApplyFileWork(context.Background(), "c", "", true, true, Unattended, nil))
	})
	select {
	case id := <-entered:
		t.Errorf("the apply of %s reached the copy maker while the apply of A was making the copy", id)
	case <-time.After(200 * time.Millisecond):
	}
	close(proceed)
	wg.Wait()

	h.mu.Lock()
	made, sPath := h.made, h.books["s"].FilePath
	h.mu.Unlock()
	assert.Equal(t, 1, made, "one library copy for the version group")
	keys := locks.taken()
	assert.Contains(t, keys, "vg:vg1", "the copy is made under the version-group lock")
	assert.Equal(t, 2, countPrefix(keys, bookLockKey("s")), "both jobs lock the one copy")
	assert.GreaterOrEqual(t, countPrefix(keys, sPath), 4, "both jobs write the one copy's files (embed and tags each)")
}

// The file steps write the library copy the job locked even when a lookup
// would now pick another. librarySibling takes the first usable sibling after
// sortVersions (primary flag, then title), and a job on another copy can
// change either while holding only its own lock, so in a group with two
// copies the pick can flip mid-job. The steps used to compare a fresh lookup
// with the locked copy, and fail the job on the flip; before that they wrote
// whichever copy the fresh lookup found, one the job held no lock on.
func TestFinishApplyFileWork_WritesTheLockedCopyWhenTheLookupFlips(t *testing.T) {
	svc, h := newCopyHarness(t)
	root := libroot.Dir()
	vg := "vg1"
	sPath := filepath.Join(root, "A Book")
	h.mu.Lock()
	h.books["s"] = database.Book{ID: "s", Title: "A Book", FilePath: sPath, VersionGroupID: &vg}
	h.mu.Unlock()
	s2 := database.Book{ID: "s2", Title: "A Book", FilePath: filepath.Join(root, "A Book 2"), VersionGroupID: &vg}
	ms := svc.db.(*database.MockStore)
	groupOf := ms.GetBooksByVersionGroupFunc
	lookups := 0
	// The lock step's lookup finds S; every lookup after it finds S2 first.
	ms.GetBooksByVersionGroupFunc = func(g string) ([]database.Book, error) {
		out, err := groupOf(g)
		lookups++
		if lookups > 1 {
			out = append([]database.Book{s2}, out...)
		}
		return out, err
	}
	locks := &testPathLocks{}
	svc.SetPathLocker(locks.lock)
	var tags []string
	svc.tagWriter = func(_ context.Context, id string) (int, error) { tags = append(tags, id); return 1, nil }

	require.NoError(t, svc.FinishApplyFileWork(context.Background(), "a", "", true, true, Unattended, nil))
	assert.Equal(t, []string{"a"}, tags, "the job's tags are written once")
	keys := locks.taken()
	assert.Contains(t, keys, bookLockKey("s"), "the job locked S")
	assert.Contains(t, keys, sPath, "the job writes S, the copy it locked")
	assert.NotContains(t, keys, bookLockKey("s2"))
	assert.NotContains(t, keys, s2.FilePath, "S2's files must not be written by a job that did not lock S2")
}

// A locked library copy that stops being one before the file steps -- here it
// leaves the version group -- is not written: the job stops with
// errFileTargetChanged. The steps re-read the locked copy by id and check it.
func TestFinishApplyFileWork_LockedCopyThatIsNoLongerACopyIsAnError(t *testing.T) {
	svc, h := newCopyHarness(t)
	root := libroot.Dir()
	vg := "vg1"
	h.mu.Lock()
	h.books["s"] = database.Book{ID: "s", Title: "A Book", FilePath: filepath.Join(root, "A Book"), VersionGroupID: &vg}
	h.mu.Unlock()
	ms := svc.db.(*database.MockStore)
	byID := ms.GetBookByIDFunc
	// The lock step finds S through the group. Read by id, S has left it.
	ms.GetBookByIDFunc = func(id string) (*database.Book, error) {
		b, err := byID(id)
		if id == "s" && b != nil {
			other := "vg-other"
			b.VersionGroupID = &other
		}
		return b, err
	}
	var tags []string
	svc.tagWriter = func(_ context.Context, id string) (int, error) { tags = append(tags, id); return 1, nil }

	err := svc.FinishApplyFileWork(context.Background(), "a", "", true, true, Unattended, nil)
	require.ErrorIs(t, err, errFileTargetChanged)
	assert.Contains(t, err.Error(), "no longer in the book's version group")
	assert.Empty(t, tags, "no tags may be written into a book that is no longer the copy")
}

// No job writes a library copy while it is still being made. The maker below
// parks after copy S's book row exists -- every lookup finds S -- and before
// its file rows and metadata sync, which is where CreateOrganizedVersion is
// between CreateBook and BatchCreateBookFiles. The lookup used to run with no
// version-group key, so an apply of C found S there, locked S (its creator
// never holds S's lock) and wrote S's files; a job on S itself did the same.
func TestFinishApplyFileWork_NeverWritesAHalfMadeLibraryCopy(t *testing.T) {
	svc, h := newCopyHarness(t)
	svc.SetPathLocker((&testPathLocks{}).lock)
	wrote := make(chan string, 8)
	svc.tagWriter = func(_ context.Context, id string) (int, error) { wrote <- id; return 1, nil }
	created := make(chan struct{})
	proceed := make(chan struct{})
	inner := svc.libraryCopyMaker
	svc.libraryCopyMaker = func(b *database.Book) *database.Book {
		s := inner(b)
		close(created)
		<-proceed
		return s
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		assert.NoError(t, svc.FinishApplyFileWork(context.Background(), "a", "", true, true, Unattended, nil))
	})
	select {
	case <-created:
	case <-time.After(5 * time.Second):
		close(proceed)
		t.Fatal("the apply of A never made copy S")
	}
	// One job at a time. S's own job holds S's book lock while it waits, so
	// started together it would block C at S's lock and hide a C that found
	// S with no version-group key.
	for _, id := range []string{"c", "s"} {
		wg.Go(func() {
			assert.NoError(t, svc.FinishApplyFileWork(context.Background(), id, "", true, true, Unattended, nil))
		})
		select {
		case who := <-wrote:
			t.Errorf("the apply of %s wrote files while copy S was still being made", who)
		case <-time.After(300 * time.Millisecond):
		}
	}
	close(proceed)
	wg.Wait()
	close(wrote)
	var ids []string
	for id := range wrote {
		ids = append(ids, id)
	}
	assert.ElementsMatch(t, []string{"a", "c", "s"}, ids, "every job writes once S is finished")
	h.mu.Lock()
	defer h.mu.Unlock()
	assert.Equal(t, 1, h.made, "one library copy for the version group")
}

// WithBookFilesLocked (batch save's organize) waits for an apply of the same
// book, then locks the book's CURRENT path and hands fn the book as it stands.
// Batch save used to take only a path lock, keyed on a FilePath read before
// its write-back: an apply that renamed the book P -> Q in between let the
// organize take P, re-read the book and move the files it was tagging at Q.
func TestWithBookFilesLocked_WaitsForAnApplyAndLocksTheCurrentPath(t *testing.T) {
	svc, h := newCopyHarness(t)
	root := libroot.Dir()
	vg := "vg1"
	p := filepath.Join(root, "A Book")
	q := filepath.Join(root, "A Book (renamed)")
	h.mu.Lock()
	h.books["s"] = database.Book{ID: "s", Title: "A Book", FilePath: p, VersionGroupID: &vg}
	h.mu.Unlock()
	locks := &testPathLocks{}
	svc.SetPathLocker(locks.lock)
	tagging := make(chan struct{})
	proceed := make(chan struct{})
	var once sync.Once
	svc.tagWriter = func(context.Context, string) (int, error) {
		once.Do(func() { close(tagging) })
		<-proceed
		// The apply moves S's files to Q before it releases S: after the
		// organize started waiting, so only a read made under S's lock sees Q.
		h.mu.Lock()
		b := h.books["s"]
		b.FilePath = q
		h.books["s"] = b
		h.mu.Unlock()
		return 1, nil
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		assert.NoError(t, svc.FinishApplyFileWork(context.Background(), "s", "", true, true, Unattended, nil))
	})
	select {
	case <-tagging:
	case <-time.After(5 * time.Second):
		close(proceed)
		t.Fatal("the apply of S never reached its tag write")
	}
	organized := make(chan string, 1)
	wg.Go(func() {
		assert.NoError(t, svc.WithBookFilesLocked("s", func(b *database.Book) error {
			organized <- b.FilePath
			return nil
		}))
	})
	got := ""
	select {
	case got = <-organized:
		t.Error("the organize ran while an apply of the same book was tagging its files")
	case <-time.After(200 * time.Millisecond):
	}
	close(proceed)
	wg.Wait()
	if got == "" {
		got = <-organized
	}
	assert.Equal(t, q, got, "the organize must get the book as it stands after the apply")
	keys := locks.taken()
	require.NotEmpty(t, keys)
	assert.Equal(t, q, keys[len(keys)-1], "the organize must lock the book's current path; keys: %v", keys)
}

// WriteBackMetadataForBook and RunApplyPipelineRenameOnly take the file work's
// locks in its order: their own book, the version group (only while a copy is
// made), the copy, then the path of the files written. Both used to make the
// copy with no lock at all. The rename makes the copy and stops there
// (ErrRenameOtherBook): it writes no file of another book, so it takes no path.
func TestWriteBackAndRenameOnly_TakeTheFileWorkLocksInOrder(t *testing.T) {
	for _, tc := range []struct {
		name       string
		writesCopy bool
		call       func(*Service) error
	}{
		{"WriteBackMetadataForBook", true, func(s *Service) error { _, err := s.WriteBackMetadataForBook("a", Unattended); return err }},
		{"RunApplyPipelineRenameOnly", false, func(s *Service) error {
			return s.RunApplyPipelineRenameOnly(context.Background(), "a", &database.Book{ID: "a"}, Unattended)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, h := newCopyHarness(t)
			locks := &testPathLocks{}
			svc.SetPathLocker(locks.lock)
			_ = tc.call(svc)
			h.mu.Lock()
			made, sPath := h.made, h.books["s"].FilePath
			h.mu.Unlock()
			require.Equal(t, 1, made)
			keys := locks.taken()
			want := []string{bookLockKey("a"), "vg:vg1", bookLockKey("s")}
			if tc.writesCopy {
				want = append(want, sPath)
			} else {
				require.Len(t, keys, len(want), "a rename that moves nothing locks no path: %v", keys)
			}
			require.GreaterOrEqual(t, len(keys), len(want), "locks taken: %v", keys)
			assert.Equal(t, want, keys[:len(want)])
		})
	}
}

// Every entry point, run at once on one version group, finishes -- no lock
// order cycle -- and the group gets one library copy. Run it under -race.
func TestFileWork_MixedEntryPointsOnOneGroupNeverDeadlock(t *testing.T) {
	svc, h := newCopyHarness(t)
	svc.SetPathLocker((&testPathLocks{}).lock)
	svc.tagWriter = func(context.Context, string) (int, error) { return 1, nil }
	jobs := []func(){
		func() { _ = svc.FinishApplyFileWork(context.Background(), "a", "", true, true, Unattended, nil) },
		func() { _ = svc.FinishApplyFileWork(context.Background(), "c", "", true, true, Unattended, nil) },
		func() { _ = svc.ApplyMetadataFileIO(context.Background(), "c", Unattended) },
		func() { _ = svc.FinishAutoFetchFileWork(context.Background(), "a", "", true, Unattended) },
		func() { _, _ = svc.WriteBackMetadataForBook("a", Unattended) },
		func() { _, _ = svc.WriteBackMetadataForBook("c", Unattended) },
		func() { _ = svc.RunApplyPipelineRenameOnly(context.Background(), "c", nil, Unattended) },
		func() { _ = svc.FinishApplyFileWork(context.Background(), "s", "", true, true, Unattended, nil) },
	}
	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		for range 5 {
			for _, job := range jobs {
				wg.Go(job)
			}
		}
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("file work on one version group deadlocked")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	assert.Equal(t, 1, h.made, "one library copy for the version group")
}

// An unattended job makes no library copy of a book nobody matched, and does
// not take that for a failure. A person's own apply still does.
func TestFinishApplyFileWork_UnconfirmedBookGetsNoLibraryCopy(t *testing.T) {
	svc, h := newCopyHarness(t)
	b := h.books["a"]
	b.MetadataReviewStatus = nil
	h.books["a"] = b
	tagged := 0
	svc.tagWriter = func(context.Context, string) (int, error) { tagged++; return 1, nil }

	require.NoError(t, svc.FinishApplyFileWork(context.Background(), "a", "", true, true, Unattended, nil))
	require.NoError(t, svc.ApplyMetadataFileIO(context.Background(), "a", Unattended))
	assert.Zero(t, h.made)
	assert.Zero(t, tagged)

	require.NoError(t, svc.FinishApplyFileWork(context.Background(), "a", "", true, true, Interactive, nil))
	assert.Equal(t, 1, h.made)
	assert.Equal(t, 1, tagged)
}

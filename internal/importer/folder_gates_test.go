// file: internal/importer/folder_gates_test.go
// guid: 8d5c2a47-3b19-4e6f-a0c1-7f92d4e1b638

package importer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
)

// These tests pin the folder import to the gates a scan applies to the same
// files: the library state a new book gets, the partial-download hold, the
// unreadable-audio refusal and the chapter grouping. None of them is parallel:
// the download source and the duration probe are process-wide.

// downloading installs a download-client answer for the test and removes it
// after.
func downloading(t *testing.T, paths []string, err error) {
	t.Helper()
	scanner.SetUnfinishedDownloadsSource(func(context.Context, logger.Logger) ([]string, error) {
		return paths, err
	})
	t.Cleanup(func() { scanner.SetUnfinishedDownloadsSource(nil) })
}

// assertNothingCreated is the proof a refusal made no book and no file row.
func (e *folderEnv) assertNothingCreated() {
	e.t.Helper()
	if n := e.bookCount(); n != 0 {
		e.t.Fatalf("a refused import left %d book(s) behind", n)
	}
}

// age sets every file's modification time to an hour ago, past the quiet window
// that holds recently written files.
func age(t *testing.T, paths []string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	for _, p := range paths {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
}

// A folder book gets the state a scan and ImportFile give a new row. Without it
// the row has no state, which every state test reads as "not organized".
func TestImportFolder_BookGetsTheScansImportedState(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Year One", chapterNames(3)...)
	resp, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
	if err != nil {
		t.Fatalf("ImportFolder: %v", err)
	}
	book, err := e.store.GetBookByID(resp.ID)
	if err != nil || book == nil {
		t.Fatalf("GetBookByID: %v %v", book, err)
	}
	if book.LibraryState == nil || *book.LibraryState != scanner.LibraryStateImported {
		t.Errorf("library state = %v, want %q", book.LibraryState, scanner.LibraryStateImported)
	}
}

// THE HOLD. A folder, or one file of it, that belongs to a torrent still below
// 100% is refused whole: no book, no rows, and the same folder imports once the
// torrent has finished. A scan skips the held files and imports the rest; here
// that would make a short book, which is the defect the gate exists for.
func TestImportFolder_FolderOfAnUnfinishedDownloadIsHeldWhole(t *testing.T) {
	cases := []struct {
		name    string
		content func(dir string, files []string) []string
	}{
		{"the folder is the torrent's content", func(dir string, _ []string) []string { return []string{dir} }},
		{"one file is the torrent's content", func(_ string, files []string) []string { return []string{files[1]} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newFolderEnv(t)
			dir, files := e.folder("Knightfall", chapterNames(4)...)
			downloading(t, tc.content(e.real(dir), mapReal(e, files)), nil)

			_, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
			if !errors.Is(err, ErrFolderHeld) {
				t.Fatalf("err = %v, want ErrFolderHeld", err)
			}
			var held *FolderHeldError
			if !errors.As(err, &held) || held.Reason != scanner.FolderHoldPartialDownload || held.Count < 1 {
				t.Errorf("held = %+v", held)
			}
			e.assertNothingCreated()

			// The torrent finishes.
			downloading(t, nil, nil)
			resp, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
			if err != nil || resp.FileCount != 4 {
				t.Fatalf("after the download finished: %v %+v", err, resp)
			}
		})
	}
}

func mapReal(e *folderEnv, paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = e.real(p)
	}
	return out
}

// A torrent still downloading elsewhere holds nothing: the gate is by content
// path, never by a shared save path.
func TestImportFolder_AnotherFoldersDownloadDoesNotHoldThisOne(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Year One", chapterNames(2)...)
	other, _ := e.folder("Year Two", chapterNames(2)...)
	downloading(t, []string{e.real(other)}, nil)

	if _, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir}); err != nil {
		t.Fatalf("ImportFolder: %v", err)
	}
}

// With the download client unreachable the scan cannot tell what is downloading
// and holds back files written in the last few minutes. The folder import holds
// the folder on the same evidence and, once the files are old, lets it through.
func TestImportFolder_DownloadClientDownHoldsRecentlyWrittenFiles(t *testing.T) {
	e := newFolderEnv(t)
	dir, files := e.folder("The Court of Owls", chapterNames(3)...)
	downloading(t, nil, errors.New("deluge unreachable"))

	_, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
	var held *FolderHeldError
	if !errors.As(err, &held) || held.Reason != scanner.FolderHoldRecentlyWritten || held.Count != 3 {
		t.Fatalf("err = %v, held = %+v; want recently_written for 3 files", err, held)
	}
	e.assertNothingCreated()

	age(t, files)
	resp, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
	if err != nil || resp.FileCount != 3 {
		t.Fatalf("old files with the client down: %v %+v", err, resp)
	}
}

// A file whose tags and audio both fail to read is the scan's "no book for it"
// rule; one such file refuses the folder whole and names it. A probe that could
// not run (ffprobe missing) says nothing about the file and refuses nothing.
func TestImportFolder_FolderWithUnreadableAudioIsRefusedWhole(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("A Death in the Family", chapterNames(4)...)
	stubAudio(t, func(path string) (*mediainfo.MediaInfo, error) {
		if filepath.Base(path) == "ch03.mp3" {
			return &mediainfo.MediaInfo{}, nil // reads zero seconds
		}
		return &mediainfo.MediaInfo{Duration: 60}, nil
	})

	_, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
	var bad *FolderUnreadableError
	if !errors.Is(err, ErrFolderUnreadableAudio) || !errors.As(err, &bad) ||
		!slices.Equal(bad.Files, []string{"ch03.mp3"}) || bad.Count != 1 {
		t.Fatalf("err = %v, unreadable = %+v", err, bad)
	}
	e.assertNothingCreated()

	stubAudio(t, func(string) (*mediainfo.MediaInfo, error) { return nil, exec.ErrNotFound })
	resp, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
	if err != nil || resp.FileCount != 4 {
		t.Fatalf("with no ffprobe: %v %+v", err, resp)
	}
}

// A cancelled request stops the file reads and creates nothing.
func TestImportFolder_CancelledRequestCreatesNothing(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Dark Victory", chapterNames(3)...)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := e.svc.ImportFolder(ctx, &ImportFolderRequest{FolderPath: dir}); err == nil {
		t.Fatal("a cancelled import succeeded")
	}
	e.assertNothingCreated()
}

// A chapter folder is ONE book, with every chapter in reading order. The names
// are the nested "Part N, Chapter M" shape the scan's grouping learned to fold
// (scanner's TestGroupFolderFiles_ChapterFolderIsOneBook pins that the grouping
// itself recognises it); this pins the endpoint's whole output for it.
func TestImportFolder_ChapterFolderBecomesOneBook(t *testing.T) {
	e := newFolderEnv(t)
	names := []string{
		"Part 1, Chapter 01.mp3", "Part 1, Chapter 02.mp3", "Part 1, Chapter 10.mp3",
		"Part 2, Chapter 01.mp3", "Part 2, Chapter 02.mp3", "Part 2, Chapter 03.mp3",
	}
	dir, _ := e.folder("No Man's Land", names...)

	resp, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
	if err != nil {
		t.Fatalf("ImportFolder: %v", err)
	}
	if n := e.bookCount(); n != 1 {
		t.Fatalf("%d books, want 1", n)
	}
	var got []string
	for _, f := range resp.Files {
		got = append(got, f.FileName)
	}
	if !slices.Equal(got, names) {
		t.Errorf("chapter order = %v, want %v", got, names)
	}
}

// A folder the scan's grouping would SPLIT is still one book when the caller
// names it: the endpoint is the explicit statement that the folder is one book.
// The split is the scan's inference from file names; the request is the user's
// word, and the other gates (downloads, readability, duplicates) still apply.
func TestImportFolder_FolderTheScanWouldSplitIsStillOneBookWhenNamed(t *testing.T) {
	e := newFolderEnv(t)
	names := []string{"Hush.mp3", "Knightfall.mp3", "Zero Year.mp3"}
	dir, _ := e.folder("Collected Stories", names...)
	e.tags(map[string]metadata.Metadata{})
	files := make([]string, len(names))
	for i, n := range names {
		files[i] = filepath.Join(e.real(dir), n)
	}
	if _, books := scanner.GroupFolderFiles(context.Background(), files); books < 2 {
		t.Fatalf("the scan's grouping made %d book(s) of the fixture; it is meant to split", books)
	}

	resp, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
	if err != nil {
		t.Fatalf("ImportFolder: %v", err)
	}
	if n := e.bookCount(); n != 1 || resp.FileCount != 3 {
		t.Errorf("%d books, %d files; want 1 book of 3 files", n, resp.FileCount)
	}
}

// The organize flag is the HTTP layer's: the importer resolves it with the same
// tri-state rule as ImportFileRequest and never organizes.
func TestImportFolderRequest_ShouldOrganizeIsTriState(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name string
		org  *bool
		auto bool
		want bool
	}{
		{"omitted, auto on", nil, true, true},
		{"omitted, auto off", nil, false, false},
		{"false, auto on", &no, true, false},
		{"true, auto off", &yes, false, true},
	}
	for _, tc := range cases {
		if got := (&ImportFolderRequest{Organize: tc.org}).ShouldOrganize(tc.auto); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A file with part of its audio missing holds the folder even when no torrent
// is known to be unfinished: the client may have dropped it or be wrong.
func TestImportFolder_AFileWithMissingAudioHoldsTheFolder(t *testing.T) {
	e := newFolderEnv(t)
	dir, files := e.folder("Knightfall", chapterNames(4)...)
	missingAudio(t, files[2])

	_, err := e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
	var held *FolderHeldError
	if !errors.As(err, &held) || held.Reason != scanner.FolderHoldMissingAudio || held.Count != 1 {
		t.Fatalf("err = %v, held = %+v", err, held)
	}
	e.assertNothingCreated()
}

func TestImportFile_RefusesAFileWithMissingAudio(t *testing.T) {
	withSupportedExt(t)
	dir, path := stageFixture(t)
	missingAudio(t, path)
	var rows []*database.BookFile
	_, err := NewImportService(importStore(t, dir, &rows)).ImportFile(context.Background(), &ImportFileRequest{FilePath: path})
	if !errors.Is(err, fileops.ErrAudioGap) {
		t.Fatalf("err = %v, want ErrAudioGap", err)
	}
	if len(rows) != 0 {
		t.Fatalf("a refused import wrote %d file row(s)", len(rows))
	}
}

// missingAudio gives path a blank stretch at its end, as a download that never
// finished leaves it.
func missingAudio(t *testing.T, path string) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, fi.Size()+4<<20); err != nil {
		t.Fatal(err)
	}
	if err := fileops.CheckNoGap(path); !errors.Is(err, fileops.ErrAudioGap) {
		t.Skipf("the test folder's file system does not report holes: %v", err)
	}
}

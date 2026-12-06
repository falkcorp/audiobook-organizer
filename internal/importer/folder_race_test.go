// file: internal/importer/folder_race_test.go
// version: 1.0.0
// guid: 5b0e7c34-91d2-4f68-a3c5-d6e1f4a82b79
// last-edited: 2026-12-03

package importer

import (
	"context"
	"errors"
	"sync"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
)

// folderImportLocks keeps two folder imports apart; it does not stop a scan,
// which creates its row under scanner.LockBookPath alone. These tests pin the
// folder import to that same stripe: it re-reads the folder's path and creates
// the row inside it, so a row any other writer put there first is found, not
// duplicated.

// createRivalBook is the scanner's create-if-absent at a path, as
// scanner.go does it: take the path stripe, re-read, create when absent.
func createRivalBook(s Store, dir string) (created bool, err error) {
	unlock := scanner.LockBookPath(dir)
	defer unlock()
	existing, err := s.GetBookByFilePath(dir)
	if err != nil || existing != nil {
		return false, err
	}
	_, err = s.CreateBook(&database.Book{Title: "Hush", FilePath: dir})
	return err == nil, err
}

// afterCheckStore runs hook once, right after the importer's duplicate check
// has read the folder's path and found nothing: the exact window between that
// check and the row's creation.
type afterCheckStore struct {
	Store
	dir  string
	once sync.Once
	hook func()
}

func (s *afterCheckStore) GetBookByFilePath(p string) (*database.Book, error) {
	b, err := s.Store.GetBookByFilePath(p)
	if p == s.dir && b == nil && err == nil {
		s.once.Do(s.hook)
	}
	return b, err
}

// A writer that creates the folder's row between the importer's check and its
// create must win cleanly: the import is refused (409, naming that book) and the
// folder has ONE book. Without the re-read inside the path stripe the importer
// creates a second row at the folder.
func TestImportFolder_RowCreatedAfterTheCheckIsFoundNotDuplicated(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Hush", chapterNames(3)...)
	realDir := e.real(dir)

	var rivalErr error
	svc := NewImportService(&afterCheckStore{Store: e.store, dir: realDir, hook: func() {
		_, rivalErr = createRivalBook(e.store, realDir)
	}})

	_, err := svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
	if rivalErr != nil {
		t.Fatal(rivalErr)
	}
	var claimed *FolderAlreadyImportedError
	if !errors.As(err, &claimed) || !errors.Is(err, ErrFolderAlreadyImported) {
		t.Fatalf("want the 409 error, got %v", err)
	}
	rival := e.bookAtFolder(realDir)
	if len(claimed.Owners) != 1 || claimed.Owners[0].BookID != rival.ID {
		t.Errorf("refused naming %+v, want the book that won, %s", claimed.Owners, rival.ID)
	}
	if n := e.bookCount(); n != 1 {
		t.Fatalf("%d books at the folder, want 1", n)
	}
}

// Folder imports and scanner-style creators racing for one folder, all released
// together: whichever wins, there is ONE book at the folder, and every import
// either made it or was refused with the 409. Run under -race.
func TestImportFolder_ConcurrentImportsAndScannerWritersMakeOneBook(t *testing.T) {
	e := newFolderEnv(t)
	dir, _ := e.folder("Knightfall", chapterNames(4)...)
	realDir := e.real(dir)

	const importers, scanners = 4, 4
	start := make(chan struct{})
	importErrs := make([]error, importers)
	scanErrs := make([]error, scanners)
	var wg sync.WaitGroup
	for i := range importErrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, importErrs[i] = e.svc.ImportFolder(context.Background(), &ImportFolderRequest{FolderPath: dir})
		}()
	}
	for i := range scanErrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, scanErrs[i] = createRivalBook(e.store, realDir)
		}()
	}
	close(start)
	wg.Wait()

	for i, err := range scanErrs {
		if err != nil {
			t.Errorf("scanner writer %d: %v", i, err)
		}
	}
	for i, err := range importErrs {
		var claimed *FolderAlreadyImportedError
		if err != nil && !errors.As(err, &claimed) {
			t.Errorf("import %d: want success or the 409, got %v", i, err)
		}
	}
	if n := e.bookCount(); n != 1 {
		t.Fatalf("%d books at the folder, want 1", n)
	}
}

// file: internal/books/tasks_cutover_owner_test.go
// version: 1.0.0
// guid: 8c4e1b73-2f90-4d65-a6b8-0e5d7c3a9f12
// last-edited: 2026-11-28

package books

import (
	"context"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover"
	"github.com/falkcorp/mediacore/log"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// stampingImporter is a tasks importer that can stamp a View (M4 requires one)
// and refuses everything else: the Cutover func only builds steps.
type stampingImporter struct{ tasks.Importer }

func (stampingImporter) StampView(context.Context, *storage.Batch, tasks.Kind, tasks.KindView) error {
	return nil
}

type shapeLogImporter struct{ log.Importer }

// TestManifest_TasksFlipDeclaresM4UnderTheBooksOwner (F5-18 reach N1, link
// cell): with the tasks flip on, books' real Manifest.Cutover returns the M4
// step (the one that stamps imported kinds), and every step it returns belongs
// to the books owner, the module whose ID the kernel scopes this Cutover's
// importers to (lateTasks.StampView accepts only kinds of that module). The
// m4 corpus cell proves M4 stamps only books kinds; this one proves M4 runs from
// books' manifest and under books' ID. Killed by cutoverSteps dropping M4.
func TestManifest_TasksFlipDeclaresM4UnderTheBooksOwner(t *testing.T) {
	t.Cleanup(SetTasksFlipForTest(true))
	if string(ID) != "books" || cutover.BooksOwner != "books" {
		t.Fatalf("module ID %q, owner %q: the kernel's kind-namespace check scopes the stamps of kinds %q", ID, cutover.BooksOwner, "books.*")
	}
	man := flipOn().Manifest()
	if man.Cutover == nil {
		t.Fatal("no Manifest.Cutover")
	}
	imp := shapeImporters()
	imp.Tasks, imp.Log = stampingImporter{}, shapeLogImporter{}
	steps := man.Cutover(imp)
	var m4Seen bool
	for _, s := range steps {
		if s.Owner != cutover.BooksOwner {
			t.Errorf("step %s is owned by %q, want %q", s.ID, s.Owner, cutover.BooksOwner)
		}
		if s.ID == cutover.TasksCutoverID {
			m4Seen = true
		}
	}
	if !m4Seen {
		ids := make([]string, 0, len(steps))
		for _, s := range steps {
			ids = append(ids, s.ID)
		}
		t.Errorf("Manifest.Cutover's steps %v lack M4 (%s)", ids, cutover.TasksCutoverID)
	}
}

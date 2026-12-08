// file: internal/books/tasks_flip_test.go
// version: 0.2.0
// guid: 37daf04e-c619-49ad-8e9e-ac9b44e8fae1
// last-edited: 2026-12-06

package books

import (
	"slices"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover"
	"github.com/falkcorp/mediacore/storage"
)

// TestTasksFlip_OnForGood: since the F5-18 switch commit every build, shipped or
// test, runs ABO's tasks on core's executor. The manifest asks for the tasks
// flip, books.level-3 follows books.level-2 at the next version, and Spec.Level
// is the last level step's.
func TestTasksFlip_OnForGood(t *testing.T) {
	if !tasksFlipOn() {
		t.Fatal("the tasks predicate is off: the F5-18 switch turned it on for good")
	}
	if flipShapeOptions().Tasks == nil {
		t.Fatal("flipShapeOptions does not ask for the tasks flip")
	}
	on := flipOn().Manifest().Storage
	lvl3, ok := versionOf(on.Migrations, cutover.BooksTasksLevelStepID)
	if !ok {
		t.Fatalf("no %s in the manifest", cutover.BooksTasksLevelStepID)
	}
	if lvl3.Version != booksLevelStepVersion+2 || lvl3.RaisesLevel != cutover.BooksTasksLevel || on.Level != cutover.BooksTasksLevel {
		t.Errorf("level-3 = %+v, Spec.Level %d; want version %d raising to %d", lvl3, on.Level, booksLevelStepVersion+2, cutover.BooksTasksLevel)
	}
}

// TestTasksFlip_StandaloneOpensAreAtTheTasksLevel: a standalone open (a CLI or
// restore) is at the tasks level, with both level steps.
func TestTasksFlip_StandaloneOpensAreAtTheTasksLevel(t *testing.T) {
	has := func(s storage.Spec, id string) bool {
		return slices.ContainsFunc(s.Migrations, func(m storage.Migration) bool { return m.Name == id })
	}
	spec := StandaloneSpec(flipOn().Manifest().Storage)
	if spec.Level != cutover.BooksTasksLevel {
		t.Errorf("StandaloneSpec level = %d, want %d", spec.Level, cutover.BooksTasksLevel)
	}
	for _, id := range []string{cutover.BooksIdentityLevelStepID, cutover.BooksTasksLevelStepID} {
		if !has(spec, id) {
			t.Errorf("StandaloneSpec carries no %s", id)
		}
	}
}

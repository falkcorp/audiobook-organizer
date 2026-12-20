// file: internal/books/flip_test.go
// guid: 06b0e303-7983-433d-a796-945be241d842

package books

import (
	"slices"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/flipshape"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// nopTasks is a task importer the manifest test never calls.
type nopTasks struct{ tasks.Importer }

// versionOf finds a versioned step by name.
func versionOf(ms []storage.Migration, name string) (storage.Migration, bool) {
	i := slices.IndexFunc(ms, func(m storage.Migration) bool { return m.Name == name })
	if i < 0 {
		return storage.Migration{}, false
	}
	return ms[i], true
}

// TestManifest_DeclaresTheFlipShape: a books module over a database declares
// what stays of the R2 cutover once its data steps are deleted, plus 18i's
// side-records level: books.level-1..5 at contiguous versions from
// booksLevelStepVersion, Spec.Level at the last of them, M8 after books.level-5,
// and one Cutover step, the side-records conversion after books.level-5.
func TestManifest_DeclaresTheFlipShape(t *testing.T) {
	man := flipOn().Manifest()
	if man.Cutover == nil {
		t.Error("no Manifest.Cutover: the side-records step (18i) must be declared")
	} else if steps := man.Cutover(module.Importers{Tasks: nopTasks{}}); len(steps) != 1 || steps[0].ID != flipshape.SideRecordsCutoverID ||
		steps[0].RaisesLevel != flipshape.BooksSideRecordsLevel ||
		!slices.Equal(steps[0].After, []storage.StepRef{flipshape.BooksLevelStepRef(booksLevelStepVersion + 4)}) {
		t.Errorf("Manifest.Cutover = %+v; want only %s raising to %d after books.level-5", steps, flipshape.SideRecordsCutoverID, flipshape.BooksSideRecordsLevel)
	}
	for i, c := range []struct {
		id    string
		level int
	}{
		{flipshape.BooksCutoverLevelStepID, flipshape.BooksCutoverLevel},
		{flipshape.BooksIdentityLevelStepID, flipshape.BooksIdentityLevel},
		{flipshape.BooksTasksLevelStepID, flipshape.BooksTasksLevel},
		{flipshape.BooksIntegrationsLevelStepID, flipshape.BooksIntegrationsLevel},
		{flipshape.BooksSideRecordsLevelStepID, flipshape.BooksSideRecordsLevel},
	} {
		m, ok := versionOf(man.Storage.Migrations, c.id)
		if !ok {
			t.Errorf("no %s in the manifest", c.id)
			continue
		}
		if m.Version != booksLevelStepVersion+i || m.RaisesLevel != c.level {
			t.Errorf("%s = version %d raising to %d; want version %d raising to %d", c.id, m.Version, m.RaisesLevel, booksLevelStepVersion+i, c.level)
		}
	}
	if man.Storage.Level != flipshape.BooksSideRecordsLevel {
		t.Errorf("Spec.Level = %d, want %d", man.Storage.Level, flipshape.BooksSideRecordsLevel)
	}
	if man.Rewrite == nil {
		t.Fatal("no Manifest.Rewrite: M8's ID must stay declared")
	}
	want := []storage.StepRef{flipshape.BooksLevelStepRef(booksLevelStepVersion + 4)}
	if man.Rewrite.ID != flipshape.RewriteID || !slices.Equal(man.Rewrite.After, want) {
		t.Errorf("Rewrite = %s after %v; want %s after %v", man.Rewrite.ID, man.Rewrite.After, flipshape.RewriteID, want)
	}
}

// TestManifest_DeclaresTheUpgradeFloor: books' R3 floor names LegacyCap, every
// step of the deleted cutover and v0.233.0, on the manifest and on the
// standalone opens alike, and with no database named too.
func TestManifest_DeclaresTheUpgradeFloor(t *testing.T) {
	var req []storage.StepRef
	for _, id := range []string{"books.config-cutover", "books.identity-cutover", "books.tasks-cutover",
		"books.tasks-activity-rewrite", "books.log-cutover", "books.integrations-cutover"} {
		req = append(req, storage.StepRef{Owner: "books", DataMigration: id})
	}
	for name, spec := range map[string]storage.Spec{
		"manifest":              flipOn().Manifest().Storage,
		"no database":           (&booksModule{}).Manifest().Storage,
		"StandaloneSpecForTest": StandaloneSpecForTest(database.BooksSpec(nil)),
	} {
		f := spec.UpgradeFloor
		if f == nil {
			t.Errorf("%s: no upgrade floor", name)
			continue
		}
		if f.Owner != "books" || f.Version != database.LegacyCap || f.InstallFirst != "v0.233.0" || !slices.Equal(f.Requires, req) {
			t.Errorf("%s: floor = %+v; want books at %d requiring %v, install v0.233.0 first", name, *f, database.LegacyCap, req)
		}
	}
}

// TestManifest_FlipNeedsADatabase: a books module no database was named for
// (the help listing's) declares no level step and no M8.
func TestManifest_FlipNeedsADatabase(t *testing.T) {
	man := (&booksModule{}).Manifest()
	if man.Rewrite != nil || man.Storage.Level != 0 {
		t.Errorf("Rewrite %v, Level %d: a module with no database declares no flip", man.Rewrite, man.Storage.Level)
	}
}

// TestFlips_OnForGood: every flip predicate the shape stands for is on.
func TestFlips_OnForGood(t *testing.T) {
	if !identityOn() || !tasksFlipOn() || !integrationsFlipOn() {
		t.Fatalf("identity %v, tasks %v, integrations %v: every R2 flip is on for good", identityOn(), tasksFlipOn(), integrationsFlipOn())
	}
}

// TestDeclareIntegrations_DeclaresTheExclusionMarker: core's library browse
// route marks a folder excluded by the scanner's own marker (R33).
func TestDeclareIntegrations_DeclaresTheExclusionMarker(t *testing.T) {
	var ao app.Options
	if err := declareIntegrations(&ao, nil); err != nil {
		t.Fatal(err)
	}
	if len(ao.LibraryExclusionMarkers) != 1 || ao.LibraryExclusionMarkers[0] != roots.ExclusionMarker {
		t.Fatalf("LibraryExclusionMarkers = %v, want [%s]", ao.LibraryExclusionMarkers, roots.ExclusionMarker)
	}
}

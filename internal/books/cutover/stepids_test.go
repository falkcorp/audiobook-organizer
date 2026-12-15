// file: internal/books/cutover/stepids_test.go
// guid: 5f6a3c0e-2c0d-4b64-9a0a-0f6b1b8e7a11

package cutover

import (
	"github.com/falkcorp/audiobook-organizer/internal/books/flipshape"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
)

// stepNameRE is a step ID's <name> half (03 §3.8; F3-06's brief).
var stepNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// TestStepIDs_UniqueAndWellFormed: every reserved ID is "<owner>.<name>" with
// the name matching [a-z][a-z0-9-]*, no two are equal, the eleven IDs of
// 03 §3.8's order (the identity flip's level step between M2 and M3, the tasks
// flip's before M4 and its activity rewrite after it, the integrations flip's
// before M6) are all
// there, in that order, and each level step's ID is the one storage derives
// for books' level.
func TestStepIDs_UniqueAndWellFormed(t *testing.T) {
	ids := StepIDs()
	want := []string{
		BooksCutoverLevelStepID, ConfigCutoverID, BooksIdentityLevelStepID, IdentityCutoverID, BooksTasksLevelStepID, TasksCutoverID, TasksActivityRewriteID, LogCutoverID, BooksIntegrationsLevelStepID, IntegrationsCutoverID, RewriteID,
	}
	if len(ids) != len(want) {
		t.Fatalf("StepIDs() lists %d IDs, want %d", len(ids), len(want))
	}
	seen := map[string]bool{}
	for i, id := range ids {
		if id != want[i] {
			t.Errorf("StepIDs()[%d] = %q, want %q (03 §3.8's order)", i, id, want[i])
		}
		owner, name, ok := strings.Cut(id, ".")
		switch {
		case !ok:
			t.Errorf("%q is not <owner>.<name>", id)
		case owner != string(BooksOwner):
			t.Errorf("%q: owner %q, want %q", id, owner, BooksOwner)
		case !stepNameRE.MatchString(name):
			t.Errorf("%q: name %q does not match %s", id, name, stepNameRE)
		}
		if seen[id] {
			t.Errorf("%q is reserved twice", id)
		}
		seen[id] = true
	}
	if got := storage.LevelStepName(BooksOwner, BooksCutoverLevel); got != BooksCutoverLevelStepID {
		t.Errorf("BooksCutoverLevelStepID = %q, storage names books' level-%d step %q", BooksCutoverLevelStepID, BooksCutoverLevel, got)
	}
	if got := flipshape.BooksLevelStep(69, BooksCutoverLevel).Name; got != BooksCutoverLevelStepID {
		t.Errorf("BooksLevelStep names its step %q, want %q", got, BooksCutoverLevelStepID)
	}
	if BooksIdentityLevel != BooksCutoverLevel+1 {
		t.Errorf("BooksIdentityLevel = %d, want the level after BooksCutoverLevel (%d)", BooksIdentityLevel, BooksCutoverLevel+1)
	}
	if got := storage.LevelStepName(BooksOwner, BooksIdentityLevel); got != BooksIdentityLevelStepID {
		t.Errorf("BooksIdentityLevelStepID = %q, storage names books' level-%d step %q", BooksIdentityLevelStepID, BooksIdentityLevel, got)
	}
	if got := flipshape.BooksLevelStep(70, BooksIdentityLevel).Name; got != BooksIdentityLevelStepID {
		t.Errorf("BooksLevelStep names the identity level step %q, want %q", got, BooksIdentityLevelStepID)
	}
	if BooksTasksLevel != BooksIdentityLevel+1 {
		t.Errorf("BooksTasksLevel = %d, want the level after BooksIdentityLevel (%d)", BooksTasksLevel, BooksIdentityLevel+1)
	}
	if got := storage.LevelStepName(BooksOwner, BooksTasksLevel); got != BooksTasksLevelStepID {
		t.Errorf("BooksTasksLevelStepID = %q, storage names books' level-%d step %q", BooksTasksLevelStepID, BooksTasksLevel, got)
	}
	if BooksIntegrationsLevel != BooksTasksLevel+1 {
		t.Errorf("BooksIntegrationsLevel = %d, want the level after BooksTasksLevel (%d)", BooksIntegrationsLevel, BooksTasksLevel+1)
	}
	if got := storage.LevelStepName(BooksOwner, BooksIntegrationsLevel); got != BooksIntegrationsLevelStepID {
		t.Errorf("BooksIntegrationsLevelStepID = %q, storage names books' level-%d step %q", BooksIntegrationsLevelStepID, BooksIntegrationsLevel, got)
	}
}

// TestStepIDs_NoLiteralOutsideStepIDs: the package spells an ID only in
// stepids.go (F3-06's brief: "use only these constants in this package").
func TestStepIDs_NoLiteralOutsideStepIDs(t *testing.T) {
	for _, id := range StepIDs() {
		if strings.Count(id, ".") != 1 {
			t.Fatalf("%q is not one owner and one name", id)
		}
	}
	// The ID of M2 reaches the migration through the constant.
	m := ConfigStep(nil, nil, ConfigStepOptions{LevelStepVersion: 69, DatabasePath: rigStore})
	if m.ID != ConfigCutoverID || m.Owner != BooksOwner {
		t.Errorf("ConfigStep is %s of %s, want %s of %s", m.ID, m.Owner, ConfigCutoverID, BooksOwner)
	}
	if r := flipshape.RewriteStep(); r.ID != RewriteID || r.Owner != BooksOwner {
		t.Errorf("RewriteStep is %s of %s, want %s of %s", r.ID, r.Owner, RewriteID, BooksOwner)
	}
}

// TestShippedLevels_NameRegisteredStepsAtTheirLevel (c6): ShippedLevels is a
// manual pin of what releases shipped, so it is held to the code: every row
// names at least one step, and each step it names is a data step the full
// flip (identity on) registers, owned by that level owner, at that row's
// level as its RaisesLevel. A row naming a step at the wrong level, or one no
// longer registered, fails here.
func TestShippedLevels_NameRegisteredStepsAtTheirLevel(t *testing.T) {
	if len(ShippedLevels) == 0 {
		t.Fatal("ShippedLevels is empty, but F3's flip (books level 1, M2) shipped")
	}
	on := mustFlip(t, true)
	for owner, levels := range ShippedLevels {
		for level, ids := range levels {
			if len(ids) == 0 {
				t.Errorf("%s level %d shipped with no step", owner, level)
			}
			for _, id := range ids {
				i := slices.IndexFunc(on.Data, func(m datamigrate.DataMigration) bool { return m.ID == id })
				switch {
				case i < 0:
					t.Errorf("%s level %d names %s, which the flip does not register", owner, level, id)
				case levelOwnerOfStorageOwner(on.Data[i].Owner) != owner || on.Data[i].RaisesLevel != level:
					t.Errorf("%s level %d names %s, which raises %s to %d", owner, level, id, levelOwnerOfStorageOwner(on.Data[i].Owner), on.Data[i].RaisesLevel)
				}
			}
		}
	}
}

// TestShippedLevels_PinsEveryShippedFlip: the pin is exactly what prod has
// shipped, row for row. Level 1 is M2 (F3, never edited) and level 2 is M3
// (F4-08, applied 2026-12-02). A row dropped, edited or added without a
// release behind it fails here, which the registered-step check above cannot
// see (it only holds the rows that exist).
func TestShippedLevels_PinsEveryShippedFlip(t *testing.T) {
	want := map[storage.Owner]map[int][]string{
		BooksOwner: {
			BooksCutoverLevel:  {ConfigCutoverID},
			BooksIdentityLevel: {IdentityCutoverID},
		},
	}
	if !reflect.DeepEqual(ShippedLevels, want) {
		t.Errorf("ShippedLevels = %v, want %v", ShippedLevels, want)
	}
}

// TestShippedLevels_RefuseAStepJoiningBooksLevel2: with the identity flip
// shipped, the real registered list plus a late data step raising books to
// level 2 is refused naming level 2, while the list as registered passes.
func TestShippedLevels_RefuseAStepJoiningBooksLevel2(t *testing.T) {
	f := mustFlip(t, true)
	l := flipList(f, BooksIdentityLevel)
	if err := ValidateCutoverList(l); err != nil {
		t.Fatalf("the registered identity flip list is invalid against ShippedLevels: %v", err)
	}
	late := dataStep("books.arkham-import", BooksOwner, BooksIdentityLevel, BooksLevelStepRef(booksLevelVersion+1))
	joined := l
	n := len(l.Entries)
	joined.Entries = slices.Insert(slices.Clone(l.Entries), n-1, DataEntry(late))
	wantProblem(t, joined, "data step books.arkham-import raises books to 2, but level 2 shipped without it; a step joining after its level shipped must raise a new level")
}

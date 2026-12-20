// file: internal/books/flip.go
// guid: 5a82d1c7-3e94-4f60-b7a8-0c19e6d4f253

package books

import (
	"context"
	"slices"

	"github.com/falkcorp/audiobook-organizer/internal/books/configkeys"
	"github.com/falkcorp/audiobook-organizer/internal/books/flipshape"
	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	"github.com/falkcorp/audiobook-organizer/internal/books/sidecutover"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/kernel"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
)

// What stays of books' R2 cutover (03 section 3.8 rows M2..M8) once R3 deleted
// its data steps: the level steps books.level-1..4 on books' storage spec with
// the spec's Level raised to match (M7), the claims the cutover retired, M8 in
// Manifest.Rewrite, and the upgrade floor that refuses a store on which any of
// M2..M6 is not done (floor.go). They are declared on one predicate,
// declaresFlip. Core's half of M7 is the kernel's (kernel.CoreCutoverOwner).

// flipConfigNames are the config lists app.Options carries: the retired env
// names and file keys (HEAD's names, which core config replaces) and the OPENAI
// ecosystem bindings, with the predicate that lets core config place those
// bindings (and the integrations values M2 stages) onto paths no registered
// section owns (configkeys.ConfigPassthrough).
func flipConfigNames() (retired []coreconfig.RetiredName, bindings []coreconfig.EnvName, passthrough func(coreconfig.Path) bool) {
	return configkeys.RetiredConfigNames(), configkeys.ConfigEnvBindings(), configkeys.ConfigPassthrough
}

// booksLevelStepVersion is the version books.level-1 takes: books' next
// contiguous one, pinned. The cutover-list cell fails when
// nextBooksVersion (the tests' count of the R1 steps) drifts from it, which is a versioned step added
// ahead of the level step that has already shipped.
const booksLevelStepVersion = database.LegacyCap + 3

// StandaloneSpecForTest is books' storage spec for a test's open that plans
// no manifest (OpenStandalone over a store a serve boot raised): the R1 spec
// with the level step and the level the serve boot raises the store to
// (flipShape); base carries books' upgrade floor (database.BooksSpec).
// Without it such an open refuses a flipped store as written by a newer
// build. No production path opens a store this way since child mode went.
func StandaloneSpecForTest(base storage.Spec) storage.Spec {
	return flipShape().Spec(base)
}

// StandaloneOptionsForTest is o with the flip's storage declarations added
// for a test's open that plans no manifest: books' spec through
// StandaloneSpecForTest and core's level owner (kernel.CoreOwners), so a
// store the serve boot raised opens at both of its levels.
func StandaloneOptionsForTest(o database.StandaloneOptions) database.StandaloneOptions {
	o.Spec = StandaloneSpecForTest
	m := Module().(*booksModule)
	m.dbPath = "standalone" // declaresFlip needs a database named; only the declaration is read
	o.ExtraOwners = append(slices.Clone(o.ExtraOwners), kernel.CoreOwners(m)...)
	return o
}

// FastExitModule is books' module as main's app.FastExit reads it
// (--print-storage-levels, --print-capabilities): the manifest a serve boot
// hands app.New, the flip's level step included. Module() alone names no
// database and so declares no flip (declaresFlip); a level vector printed from
// it would read books 0 for a build that raises the store to the cutover
// level. Only the declaration is read: nothing opens the placeholder path.
func FastExitModule() module.Module {
	m := Module().(*booksModule)
	m.dbPath = "fast-exit"
	return m
}

// declaresFlip reports whether this manifest declares the flip's level steps:
// Options has named the database (a module built without one, the help
// listing's, opens no store).
func (m *booksModule) declaresFlip() bool { return m.dbPath != "" }

// storageSpec is books' storage declaration: the R1 spec (books' upgrade floor
// included), plus the level steps, their level and the retired claims when the
// flip is declared (flipShape). The level steps are appended after the
// observed ones: they write nothing, so they must not run the HNSW observer.
func (m *booksModule) storageSpec() storage.Spec {
	spec := database.BooksSpec(m.beforeMigration)
	if m.declaresFlip() {
		spec = flipShape().Spec(spec)
	}
	spec.Migrations = append(spec.Migrations, database.ObserveMigrations(slices.Clone(m.nextSteps), m.beforeMigration)...)
	if derivedIndexesOn() {
		// Books' derived indexes (derived_flip.go): the full-text index, the
		// memdb and the two vector backends.
		spec.Derived = searchindex.DerivedIndexes()
	}
	return spec
}

// rewriteStep is Manifest.Rewrite (M8): nil unless the flip is declared. On a
// store past books' upgrade floor it is done; it stays declared so its ID
// stays reserved.
func (m *booksModule) rewriteStep() *storage.RewriteStep {
	if !m.declaresFlip() {
		return nil
	}
	r := flipShape().Rewrite
	return &r
}

// flipShape is the shape of every R2 flip: the level steps books.level-1..4,
// the retired claims and M8.
func flipShape() flipshape.Shape {
	return flipshape.New(flipshape.Options{
		LevelStepVersion: booksLevelStepVersion,
		Identity:         true,
		Tasks:            true,
		Integrations:     true,
		SideRecords:      true,
	})
}

// cutoverSteps is Manifest.Cutover: the data steps that run behind a level
// step this build adds after R3 deleted the R2 ones. Today that is the
// side-records step (TASK-08i) behind books.level-5. nil unless the flip is
// declared (a manifest with no database opens no store).
func (m *booksModule) cutoverSteps(imp module.Importers) []datamigrate.DataMigration {
	if !m.declaresFlip() {
		return nil
	}
	levels := flipShape().Levels
	last := levels[len(levels)-1]
	dm, _, err := sidecutover.New(sidecutover.Config{Tasks: imp.Tasks, Logger: logger.FromContext(context.Background())},
		flipshape.SideRecordsCutoverID, flipshape.BooksSideRecordsLevel, []storage.StepRef{flipshape.BooksLevelStepRef(last.Version)})
	if err != nil {
		// Only a nil importer or a bad declaration fails New, both build
		// defects; the kernel's P1 reports a step with no Step func.
		return []datamigrate.DataMigration{{ID: flipshape.SideRecordsCutoverID, Owner: flipshape.BooksOwner, Description: err.Error()}}
	}
	return []datamigrate.DataMigration{dm}
}

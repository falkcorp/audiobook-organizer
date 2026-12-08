// file: internal/metafetch/service_run_store_test.go
// version: 1.0.0
// guid: 7b3f1d64-2a9c-4e58-8d07-5c1e6a4b9f23
// last-edited: 2026-12-06

package metafetch

import (
	"reflect"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/openlibrary"
)

// runStoreFieldClass is every Service field and what ForRunStore does with it.
// A field added to Service fails TestForRunStore_EveryFieldIsClassified until
// it is placed here, so a new route to the store cannot reach a run's service
// unnoticed.
var runStoreFieldClass = map[string]string{
	"db":                      "replaced by the run's gated store",
	"olStoreSource":           "copied",
	"overrideSources":         "copied",
	"catalogMatcher":          "copied",
	"asinLookupOverride":      "copied",
	"localISBNLookupOverride": "copied",
	"asinBackfillQueue":       "left out: clears no-match markers and enqueues outside the run",
	"activityService":         "copied",
	"outcomes":                "copied",
	"provenance":              "left out: file work is not wired for native runs",
	"dedupEngine":             "left out: post-apply CheckBook writes around the gate",
	"opEnqueuer":              "left out: goes with dedupEngine",
	"metadataScorer":          "copied",
	"llmScorer":               "copied",
	"safeWriteDeps":           "copied",
	"chainMu":                 "own (unused: the chain is the process service's)",
	"cachedChain":             "own (unused)",
	"cachedChainFP":           "own (unused)",
	"chainFrom":               "set to the process service",
	"organizeOnce":            "own: built lazily over the gated store",
	"organizeSvc":             "own: built lazily over the gated store",
	"tagWriter":               "left out: test hook of the file work",
	"coverDownload":           "left out: test hook of the file work",
	"libraryCopyMaker":        "left out: test hook of the file work",
	"fileWorkScheduler":       "left out: file work is not wired for native runs",
	"pathLock":                "copied",
	"fileWriteSlot":           "left out: file work is not wired for native runs",
	"fileTagWrite":            "left out: test hook of the file work",
}

func TestForRunStore_EveryFieldIsClassified(t *testing.T) {
	typ := reflect.TypeFor[Service]()
	seen := map[string]bool{}
	for f := range typ.Fields() {
		seen[f.Name] = true
		if _, ok := runStoreFieldClass[f.Name]; !ok {
			t.Errorf("Service.%s is not classified for ForRunStore (runStoreFieldClass)", f.Name)
		}
	}
	for name := range runStoreFieldClass {
		if !seen[name] {
			t.Errorf("runStoreFieldClass names %s, which Service no longer has", name)
		}
	}
}

func TestForRunStore_CopiesTheWiringAndNoRouteToTheStore(t *testing.T) {
	var processDB, runDB Store = &database.MockStore{}, &database.MockStore{}
	proc := NewService(processDB)
	olSrc := func() *openlibrary.OLStore { return nil }
	proc.SetOLStoreSource(olSrc)
	proc.SetOverrideSources([]metadata.MetadataSource{nil})
	proc.SetDedupEngine(&dedup.Engine{})
	proc.SetASINBackfillQueue(&ASINBackfillQueue{})
	proc.SetProvenance(&database.PebbleStore{})
	proc.SetPathLocker(func(string) func() { return func() {} })
	proc.SetFileWriteGate(func() (func(), bool) { return func() {}, true })
	proc.SetFileWorkScheduler(nil)

	run := proc.ForRunStore(runDB)
	if run.db != runDB {
		t.Fatal("the run's service does not use the run's store")
	}
	if run.chainFrom != proc {
		t.Fatal("the run's service does not share the process source chain")
	}
	if run.liveOLStore() != nil || run.olStoreSource.Load() == nil {
		t.Fatal("the Open Library source was not copied")
	}
	if len(run.overrideSources) != 1 {
		t.Fatal("the override sources were not copied")
	}
	if run.pathLock == nil {
		t.Fatal("the path lock was not copied")
	}
	if run.dedupEngine != nil || run.opEnqueuer != nil {
		t.Fatal("the dedup engine reached the run's service: a write route around the gate")
	}
	if run.asinBackfillQueue.Load() != nil {
		t.Fatal("the ASIN backfill queue reached the run's service")
	}
	if run.provenance != nil || run.fileWorkScheduler != nil || run.fileWriteSlot != nil {
		t.Fatal("file work reached the run's service")
	}
	// A service made from a run's service still shares the process chain.
	if again := run.ForRunStore(runDB); again.chainFrom != proc {
		t.Fatal("a nested ForRunStore does not point at the process service")
	}
}

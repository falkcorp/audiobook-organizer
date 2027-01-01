// file: internal/plugins/maintenance/fixer_plans_write_nothing_test.go
// guid: 45d9bbaf-f3c6-4d94-9b9b-3d7adb9db66e

package maintenance

// A Repairs fixer's plan (the dry run) is dispatched beside live repairs
// applies on the claim that a plan only reads. This file measures that claim
// for Fixer.Plan of every registered fixer.
//
// Four signals are taken around Plan alone (fixture setup is not measured):
//   - every key of every batch committed through the store's gate, seen by a
//     recording index stager (it does not see StageCoreBatch);
//   - the store's count of non-empty commits (PebbleStore.CommittedWrites),
//     which StageCoreBatch and a rewrite of an identical value both move;
//   - a hash of the value of every key books' claims cover, before and after
//     (core's own c/ and m/ keyspaces are not visible to books' iterators);
//   - path, size, mode, mtime and content of every file under the fixture's
//     directories.
//
// What this does not cover: the plugin deps that are in-memory fakes here (plan
// row store, verdict labels, torrent client), and the steps a dispatched dry
// run takes around Plan (repairs.RunPlan's guard pass, SavePlan).

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// planKeyRecorder is an IndexStager that records every key of every committing
// batch and stages nothing.
type planKeyRecorder struct {
	mu   sync.Mutex
	keys []string
}

func (r *planKeyRecorder) StageIndex(_ context.Context, _ *storage.Batch, ws []database.IndexWrite) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, w := range ws {
		k := string(w.Key)
		if w.Kind == database.IndexWriteDeleteRange {
			k += " .. " + string(w.End)
		}
		r.keys = append(r.keys, k)
	}
	return nil
}

// planWrites is what one measured step changed.
type planWrites struct {
	recorded []string // keys the stager saw
	commits  uint64   // non-empty commits
	changed  []string // store keys added, removed or rewritten
	files    []string // files and directories added, removed or changed
}

func (w planWrites) any() bool {
	return len(w.recorded) > 0 || w.commits > 0 || len(w.changed) > 0 || len(w.files) > 0
}

func (w planWrites) String() string {
	first := func(s []string) []string { return s[:min(len(s), 20)] }
	return fmt.Sprintf("%d commits; %d keys recorded %q; %d store keys changed %q; %d files changed %q",
		w.commits, len(w.recorded), first(w.recorded), len(w.changed), first(w.changed), len(w.files), first(w.files))
}

func planStoreSnapshot(t *testing.T, st *database.PebbleStore) map[string]string {
	t.Helper()
	it, err := st.DB().NewIter(nil)
	require.NoError(t, err)
	out := map[string]string{}
	for ok := it.First(); ok; ok = it.Next() {
		v, err := it.ValueAndErr()
		require.NoError(t, err)
		out[string(it.Key())] = fmt.Sprintf("%x", sha256.Sum256(v))
	}
	require.NoError(t, it.Error())
	require.NoError(t, it.Close())
	return out
}

func planTreeSnapshot(t *testing.T, roots []string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, root := range roots {
		require.NotEmpty(t, root)
		require.NoError(t, filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := os.Lstat(p)
			if err != nil {
				return err
			}
			sig := fmt.Sprintf("%d %s %s", info.Size(), info.Mode(), info.ModTime().Format(time.RFC3339Nano))
			switch {
			case info.Mode().IsRegular():
				data, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				sig += fmt.Sprintf(" %x", sha256.Sum256(data))
			case info.Mode()&os.ModeSymlink != 0:
				target, err := os.Readlink(p)
				if err != nil {
					return err
				}
				sig += " -> " + target
			}
			out[p] = sig
			return nil
		}))
	}
	return out
}

func planSnapshotDiff(before, after map[string]string) []string {
	var out []string
	for k, v := range before {
		if a, ok := after[k]; !ok {
			out = append(out, "removed "+k)
		} else if a != v {
			out = append(out, "changed "+k)
		}
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			out = append(out, "added "+k)
		}
	}
	slices.Sort(out)
	return out
}

// measurePlanWrites runs step and returns everything it wrote.
func measurePlanWrites(t *testing.T, st *database.PebbleStore, roots []string, step func()) planWrites {
	t.Helper()
	st.WaitForWarmup()
	// A raw-engine store counts no commits, which would pass anything.
	require.Positive(t, st.CommittedWrites(), "the fixture's setup must have committed through the counted handle")
	keysBefore, filesBefore := planStoreSnapshot(t, st), planTreeSnapshot(t, roots)
	require.NotEmpty(t, keysBefore)

	rec := &planKeyRecorder{}
	require.NoError(t, st.DB().SetIndexStager(rec))
	commits := st.CommittedWrites()
	step()
	commits = st.CommittedWrites() - commits
	require.NoError(t, st.DB().SetIndexStager(nil))

	rec.mu.Lock()
	defer rec.mu.Unlock()
	return planWrites{
		recorded: slices.Clone(rec.keys),
		commits:  commits,
		changed:  planSnapshotDiff(keysBefore, planStoreSnapshot(t, st)),
		files:    planSnapshotDiff(filesBefore, planTreeSnapshot(t, roots)),
	}
}

// planCase is one fixer over a seeded library.
type planCase struct {
	st     *database.PebbleStore
	fx     repairs.Fixer
	params json.RawMessage
	roots  []string
	// ctx and reporter default to context.Background and a fakeReporter.
	ctx      context.Context
	reporter repairs.Reporter
}

type planEntry struct {
	id    string
	build func(t *testing.T) planCase
}

// planFragCase is a case over a fragment-family fixture, whose plans are read
// with an op-id reporter.
func planFragCase(f *fragFixture, fx repairs.Fixer) planCase {
	return planCase{st: f.s, fx: fx, roots: []string{f.root}, reporter: &repairsOpReporter{id: "op-plan"}}
}

func planFixerEntries() []planEntry {
	return []planEntry{
		{id: vgPrimaryFixerID, build: func(t *testing.T) planCase {
			f, p, _ := newRepairsFixture(t, &scriptedScan{renewsLeft: -1})
			fx, ok := p.Repairs().Get(vgPrimaryFixerID)
			require.True(t, ok)
			return planCase{st: f.s, fx: fx, roots: []string{f.root}, reporter: &opIDReporter{id: "op-plan"}}
		}},
		{id: fragFixerID, build: func(t *testing.T) planCase {
			f := newFragFixture(t)
			f.seed(t)
			return planFragCase(f, newFragmentFixer(f.p))
		}},
		{id: junkTitlesFixerID, build: func(t *testing.T) planCase {
			l := newJunkLib(t)
			fx := newJunkTitleFixer(&Plugin{deps: fakeDeps{store: l.store}})
			return planCase{st: l.store, fx: fx}
		}},
		{id: reparseFolderNamesFixerID, build: func(t *testing.T) planCase {
			st := newRepairPebble(t)
			add := func(title, path string) string {
				b, err := st.CreateBook(&database.Book{Title: title, FilePath: path, Format: "m4b"})
				require.NoError(t, err)
				return b.ID
			}
			add("2018", "/srv/library/Mara Quill/2018/2018 - Glasswake")
			locked := add("2020", "/srv/library/Mara Quill/2020/2020 - Ember Road")
			add("Glass Orchard", "/srv/library/Mara Quill/2021/2021 - Glass Orchard Deluxe")
			require.NoError(t, st.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: locked, Field: "title",
				OverrideLocked: true, UpdatedAt: time.Now()}))
			return planCase{st: st, fx: newReparseFolderNamesFixer(&Plugin{deps: fakeDeps{store: st}})}
		}},
		{id: junkAuthorFixerID, build: func(t *testing.T) planCase {
			f := newJunkFixture(t)
			seedJunkLibrary(f)
			return planCase{st: f.s, fx: f.fixer}
		}},
		{id: fbFixerID, build: func(t *testing.T) planCase {
			f := newGlobalRootFragFixture(t)
			f.seedAlfredShelf(t, fbITunes, "endgame")
			return planFragCase(f, newFolderBooksFixer(f.p))
		}},
		{id: dcFixerID, build: func(t *testing.T) planCase {
			d := newDCFixture(t)
			d.dune(t)
			d.copyBook(t, "u1", "Hyperion", "lib/Hyperion", dcRow{track: 1, dur: 600, hash: "x1"}, dcRow{track: 2, dur: 600, hash: "x2"})
			d.copyBook(t, "u2", "Hyperion", "lib/Hyperion 2", dcRow{track: 1, dur: 600, hash: "y1"}, dcRow{track: 2, dur: 600, hash: "y2"})
			return planFragCase(d.fragFixture, newDuplicateCopiesFixer(d.p))
		}},
		{id: mergeCleanupFixerID, build: func(t *testing.T) planCase {
			x := newMCFixture(t)
			x.wrongWork("pop-loser", "pop-target")
			x.fragment("frag-loser", "frag-target", "g-frag")
			return planCase{st: x.st, fx: x.f, roots: []string{x.root}}
		}},
		{id: swappedFixerID, build: func(t *testing.T) planCase {
			l := newSwapLib(t)
			l.populate()
			return planCase{st: l.store, fx: l.fixer}
		}},
		{id: combinedAuthorFixerID, build: func(t *testing.T) planCase {
			l := newCombinedLib(t)
			l.populate()
			return planCase{st: l.store, fx: l.fixer}
		}},
		{id: authorConflictFixerID, build: func(t *testing.T) planCase {
			l := newConflictLib(t)
			ann, bob := l.author("Ann Leckie", "B000ANN001"), l.author("Bob Stone")
			pair := l.author("Ann Leckie, Bob Stone")
			l.book("snap", bob, ann, "Bob Stone")
			applyMetadataForTest(t, l.store, "snap", "B00BOOK001", listedAuthor("A. Leckie", "B000ANN001"))
			l.book("combined", bob, pair, "Ann Leckie")
			return planCase{st: l.store, fx: l.fixer}
		}},
		{id: tagFranchiseFixerID, build: func(t *testing.T) planCase {
			l := newTFLib(t)
			l.book("dw", tfBook{title: "Placebo Effect", path: "/lib/Doctor Who/Placebo Effect", size: 5 << 20})
			l.book("twin", tfBook{title: "Unknown", path: "/lib/Unknown Author/Unknown", size: 5 << 20})
			l.book("conflict", tfBook{title: "End Game", path: "/lib/Doctor Who/End Game"})
			require.NoError(t, l.store.AddBookTagWithSource(l.ids["conflict"], "franchise:torchwood", "user"))
			return planCase{st: l.store, fx: l.fixer}
		}},
		{id: audibleReadStatusFixerID, build: func(t *testing.T) planCase {
			l := newARSLib(t)
			l.book("fresh", arsBook{title: "Fresh Finish", author: "Pat Example", asin: "B0TEST0001", minutes: 600})
			l.item("B0TEST0001", "Fresh Finish", "Pat Example", 600, "finished", 0, new(arsAudibleTS))
			l.book("done", arsBook{title: "Done Already", author: "Pat Example", asin: "B0TEST0002", minutes: 600})
			l.setState("done", database.UserBookState{Status: database.UserBookStatusFinished, ProgressPct: 100,
				LastActivityAt: arsAudibleTS.Add(-48 * time.Hour)})
			l.item("B0TEST0002", "Done Already", "Pat Example", 600, "finished", 0, new(arsAudibleTS))
			l.book("prog", arsBook{title: "Halfway There", author: "Pat Example", asin: "B0TEST0005", minutes: 600})
			l.item("B0TEST0005", "Halfway There", "Pat Example", 600, "progress", 40, new(arsAudibleTS))
			return planCase{st: l.store, fx: l.fixer, params: l.params()}
		}},
		{id: ownerRatingsFixerID, build: func(t *testing.T) planCase {
			l := newORLib(t)
			l.rated("one", 4)
			l.rated("two", 2)
			l.setState("two", database.UserBookState{Rating: &database.UserRating{Overall: new(5.0), RatedAt: arsAudibleTS}})
			return planCase{st: l.store, fx: l.fixer, params: json.RawMessage(`{"user_id":"` + l.user + `"}`)}
		}},
		{id: lostCandidatesFixerID, build: func(t *testing.T) planCase {
			l := newLCLib(t)
			asin := "B00LOSTAS1"
			l.book("lost-asin", "/lib/A/Lost Asin", "matched", func(b *database.Book) { b.ASIN = &asin })
			l.book("lost-plain", "/lib/A/Lost Plain", "matched", nil)
			l.book("has-cands", "/lib/A/Has Cands", "matched", nil)
			l.putCache("has-cands", 2, lcMatchedAt)
			return planCase{st: l.st, fx: l.fixer}
		}},
		{id: autoFilledStatusFixerID, build: func(t *testing.T) planCase {
			l := newAFLibrary(t)
			return planCase{st: l.st, fx: newAutoFilledStatusFixer(&Plugin{deps: fakeDeps{store: l.st}})}
		}},
		{id: outdatedNamesFixerID, build: func(t *testing.T) planCase {
			l := newONLibrary(t)
			return planCase{st: l.st, fx: l.fixer}
		}},
		{id: addedAtBackfillFixerID, build: func(t *testing.T) planCase {
			l := newAALibrary(t)
			return planCase{st: l.st, fx: newAddedAtBackfillFixer(&Plugin{deps: fakeDeps{store: l.st}})}
		}},
		{id: leftoverFixerID, build: func(t *testing.T) planCase {
			f := newLFFixture(t)
			f.whm(t)
			f.leftover(t, "NM", "lib/A5/S5/06 - Five/06 - Five.mp3", 2400, "")
			f.combined(t, "CN", "lib/A5/S5/Five", map[string]int{"Five - 06.mp3": 9999}, nil)
			return planFragCase(f.fragFixture, newConsolidationLeftoversFixer(f.p))
		}},
		{id: authorNamedSeriesFixerID, build: func(t *testing.T) planCase {
			l := newANSLibrary(t)
			return planCase{st: l.st, fx: newAuthorNamedSeriesFixer(&Plugin{deps: fakeDeps{store: l.st}})}
		}},
		{id: scanTitleRevertFixerID, build: func(t *testing.T) planCase {
			l := newSTRLibrary(t)
			return planCase{st: l.st, fx: newScanTitleRevertFixer(&Plugin{deps: fakeDeps{store: l.st}}),
				params: l.params(t, l.all()...)}
		}},
		{id: versionTwinFixerID, build: func(t *testing.T) planCase {
			l := newVTLib(t)
			l.book("p", "g-applied", true, nil)
			l.appliedTwin("t", "g-applied", vtSaga(), nil)
			return planCase{st: l.st, fx: l.fixer}
		}},
		{id: relinkPreFixFixerID, build: func(t *testing.T) planCase {
			f := newPreFixFixture(t)
			pfrSeed(t, f)
			return planFragCase(f, newRelinkPreFixFixer(f.p))
		}},
		{id: seriesPruneFixerID, build: func(t *testing.T) planCase {
			l := newSPLibrary(t)
			return planCase{st: l.st, fx: newSeriesPruneFixer(&Plugin{deps: fakeDeps{store: l.st}})}
		}},
		{id: reconcileFixerID, build: func(t *testing.T) planCase {
			f := newRMFixture(t)
			one := f.missingBook(t, "Book One", "old/Book One.m4b", nil)
			lost := f.missingBook(t, "Book Three", "old/Book Three.m4b", nil)
			f.file(t, "new/Book One.m4b")
			f.match(one, "Book One", "old/Book One.m4b", "new/Book One.m4b", "hash", "high")
			f.unmatched(lost, "Book Three", "old/Book Three.m4b")
			return planCase{st: f.s, fx: f.fx, roots: []string{f.dir}}
		}},
		{id: retiredVersionsFixerID, build: func(t *testing.T) planCase {
			rf := newRetiredFixture(t)
			rf.seedEveryCategory()
			return planCase{st: rf.st, fx: rf.f, roots: []string{rf.root}, ctx: rf.cx()}
		}},
		{id: masterListImportFixerID, build: func(t *testing.T) planCase {
			l := newMLLab(t)
			l.book("alpha", mlBook{title: "Alpha Voyage", author: "Ann Author", asin: "B000000001", minutes: 600})
			l.book("delta", mlBook{title: "Delta Fields", author: "Dee Penn", minutes: 500})
			listID := l.upload(
				csvLine("Alpha Voyage", "Ann Author", "B000000001", "", "", "", "", "600", "finished", "2026-09-01T10:00:00Z"),
				csvLine("Delta Fields", "Dee Penn", "", "", "", "", "", "500", "finished", "2026-09-03T10:00:00Z"),
				csvLine("Nobody Home", "Xan Yu", "", "", "", "", "", "", "finished"),
			)
			return planCase{st: l.store, fx: l.fixer, params: l.params(listID)}
		}},
		{id: importStateFixerID, build: func(t *testing.T) planCase {
			l := newISLibrary(t)
			return planCase{st: l.st, fx: newImportStateFixer(&Plugin{deps: fakeDeps{store: l.st}})}
		}},
		{id: bookFolderSizeFixerID, build: func(t *testing.T) planCase {
			l := newBFSLibrary(t)
			l.book("Hush", 3, true)
			return planCase{st: l.st, fx: newBookFolderSizeFixer(&Plugin{deps: fakeDeps{store: l.st}})}
		}},
		{id: bookPathFixerID, build: func(t *testing.T) planCase {
			l := newBFSLibrary(t)
			id, _ := l.book("Hush", 1, false)
			_, err := l.st.ModifyBook(id, func(b *database.Book) error { b.FilePath = l.root + "/gone"; return nil })
			require.NoError(t, err)
			return planCase{st: l.st, fx: newBookPathFixer(&Plugin{deps: fakeDeps{store: l.st}})}
		}},
		{id: lateFilesFixerID, build: func(t *testing.T) planCase {
			l := newLFLibrary(t)
			l.book("Start", 2)
			return planCase{st: l.st, fx: l.fixer, roots: []string{l.root, l.downloads}}
		}},
		{id: fileHashFixerID, build: func(t *testing.T) planCase {
			l := newFHLibrary(t)
			l.file("Robin", 3<<20, l.head, nil)
			return planCase{st: l.st, fx: l.fixer(), roots: []string{l.root}}
		}},
		{id: missingSeriesFixerID, build: func(t *testing.T) planCase {
			l := newMSLibrary(t)
			l.book(msBook{title: "Night Falls", series: l.dead})
			return planCase{st: l.st, fx: l.fixer()}
		}},
		{id: staleMergeMarksFixerID, build: func(t *testing.T) planCase {
			l := newSMLibrary(t)
			gone := l.add(smBook{state: "deleted", trashed: true, secs: hcHour})
			l.add(smBook{state: "organized", primary: true, secs: 10 * hcHour, mark: gone})
			return planCase{st: l.st, fx: l.fixer(), roots: []string{l.dir}}
		}},
		{id: hiddenCopiesFixerID, build: func(t *testing.T) planCase {
			l := newSMLibrary(t)
			dead := l.add(smBook{group: "g", state: "organized", primary: true})
			win := l.add(smBook{group: "g", state: "organized", secs: 10 * hcHour})
			for _, id := range []string{dead, win} {
				l.edit(id, func(b *database.Book) { h := "same-metadata"; b.MetadataSourceHash = &h })
			}
			return planCase{st: l.st, fx: l.hidden(), roots: []string{l.dir}}
		}},
		{id: linkCopiesFixerID, build: func(t *testing.T) planCase {
			l := newLCLibrary(t)
			l.copy(lcBook{group: "g", hash: "h1"})
			l.copy(lcBook{group: "h", hash: "h1"})
			return planCase{st: l.st, fx: l.link(), roots: []string{l.dir}}
		}},
		{id: partialCopiesFixerID, build: func(t *testing.T) planCase {
			l := pcKitchenSink(t)
			return planCase{st: l.st, fx: l.fixer(l.torrent), roots: []string{l.dir}}
		}},
	}
}

func TestFixerPlans_WriteNothing(t *testing.T) {
	entries := planFixerEntries()

	// Every registered fixer has exactly one entry, so a new one must join.
	var registered, listed []string
	for _, f := range New(nil).Repairs().List() {
		registered = append(registered, f.ID())
	}
	for _, e := range entries {
		listed = append(listed, e.id)
	}
	assert.ElementsMatch(t, registered, listed, "the table (second list) must hold each registered fixer id once")

	// Not parallel: some fixtures set process-wide config.
	for _, e := range entries {
		t.Run(e.id, func(t *testing.T) {
			c := e.build(t)
			require.Equal(t, e.id, c.fx.ID())
			if c.ctx == nil {
				c.ctx = context.Background()
			}
			if c.reporter == nil {
				c.reporter = &fakeReporter{}
			}

			var rows []repairs.Row
			var planErr error
			w := measurePlanWrites(t, c.st, c.roots, func() {
				rows, planErr = c.fx.Plan(c.ctx, c.params, c.reporter)
			})
			require.NoError(t, planErr)

			applicable := 0
			for _, r := range rows {
				if r.Applicable() {
					applicable++
				}
			}
			t.Logf("%s: %d rows (%d applicable), wrote: %s", e.id, len(rows), applicable, w)

			require.NotEmpty(t, rows, "%s: the dry run must find work, or it proves little", e.id)
			assert.False(t, w.any(), "%s: Plan wrote: %s", e.id, w)
		})
	}
}

// The harness catches a write: without this, a detector that saw nothing would
// pass every fixer.
func TestFixerPlans_WriteNothing_RecorderCatchesAWrite(t *testing.T) {
	seeded := func(t *testing.T) *database.PebbleStore {
		st := newRepairPebble(t)
		require.NoError(t, st.SetSetting("plan.control", "before", "string"))
		return st
	}

	t.Run("store write", func(t *testing.T) {
		st := seeded(t)
		w := measurePlanWrites(t, st, nil, func() {
			require.NoError(t, st.SetSetting("plan.control", "after", "string"))
		})
		assert.NotEmpty(t, w.recorded)
		assert.Positive(t, w.commits)
		assert.NotEmpty(t, w.changed)
	})

	// StageCoreBatch bypasses the stager; the other two store signals see it.
	t.Run("core batch", func(t *testing.T) {
		st := seeded(t)
		w := measurePlanWrites(t, st, nil, func() {
			require.NoError(t, st.DB().StageCoreBatch(func(b *storage.Batch) error {
				return b.Set([]byte("idx:stagetest:plan"), []byte{1})
			}))
		})
		assert.Empty(t, w.recorded)
		assert.Positive(t, w.commits)
		assert.Equal(t, []string{"added idx:stagetest:plan"}, w.changed)
	})

	t.Run("file write", func(t *testing.T) {
		st, dir := seeded(t), t.TempDir()
		path := filepath.Join(dir, "control.txt")
		w := measurePlanWrites(t, st, []string{dir}, func() {
			require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
		})
		assert.Contains(t, w.files, "added "+path)
	})
}

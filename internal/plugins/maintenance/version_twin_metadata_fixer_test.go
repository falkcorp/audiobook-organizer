// file: internal/plugins/maintenance/version_twin_metadata_fixer_test.go
// version: 1.3.12
// guid: 7a1e3c95-4d28-4b6f-a0c7-93e2d5b8f146
// last-edited: 2026-11-29

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

const vtTestOpID = "op-version-twin-apply"

type vtLib struct {
	t     *testing.T
	st    *database.PebbleStore
	p     *Plugin
	fixer *versionTwinFixer
	ids   map[string]string
	// author is the shared author every fixture book credits.
	author *database.Author
}

func newVTLib(t *testing.T) *vtLib {
	t.Helper()
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	// memdb serving reads, as in production after warmup: the apply's
	// under-lock guard reads the record hash from memdb only.
	st.WaitForWarmup()
	p := &Plugin{deps: fakeDeps{store: st}, standDownWait: noWait}
	// The fixer reads the ASIN index only once it is built (production
	// state); an unbuilt index holds every row that would fill an ASIN.
	require.NoError(t, st.SetISBNIndexBuilt())
	a, err := st.CreateAuthor("Synthetic Author A")
	require.NoError(t, err)
	return &vtLib{t: t, st: st, p: p, fixer: newVersionTwinFixer(p), ids: map[string]string{}, author: a}
}

// vtSaga is the record the twins are applied from.
func vtSaga() metafetch.MetadataCandidate { return vtSagaASIN("B0SYNTH001") }

// vtSagaASIN is vtSaga under another ASIN: each group's twin gets its own
// record, so groups never share one (which is itself a hold).
func vtSagaASIN(asin string) metafetch.MetadataCandidate {
	return metafetch.MetadataCandidate{Title: "Synthetic Saga", Author: "Synthetic Author A", Narrator: "Synthetic Narrator A",
		Publisher: "Synthetic Audio House", ASIN: asin, Source: "audible", Score: 0.97}
}

// vtDWASIN is a Doctor Who record (owner-manual-only).
func vtDWASIN(asin string) metafetch.MetadataCandidate {
	c := vtSagaASIN(asin)
	c.Title = "Doctor Who: Synthetic Story"
	return c
}

// book creates a group member. primary decides IsPrimaryVersion; every book
// is organized and credits the shared author unless edit says otherwise.
func (l *vtLib) book(key, group string, primary bool, edit func(*database.Book)) string {
	l.t.Helper()
	path := "/lib/Synthetic Author A/" + key
	b := &database.Book{Title: "Synthetic Saga", Format: "m4b", FilePath: path, AuthorID: &l.author.ID,
		VersionGroupID: new(group), IsPrimaryVersion: new(primary), LibraryState: new("organized"),
		Duration: new(75600)}
	if edit != nil {
		edit(b)
	}
	created, err := l.st.CreateBook(b)
	require.NoError(l.t, err)
	require.NoError(l.t, l.st.CreateBookFile(&database.BookFile{BookID: created.ID, FilePath: b.FilePath + "/01.m4b", Format: "m4b"}))
	l.ids[key] = created.ID
	return created.ID
}

// appliedTwin creates an applied twin whose cache holds the record it was
// applied from (and a decoy candidate ranked above it).
func (l *vtLib) appliedTwin(key, group string, cand metafetch.MetadataCandidate, edit func(*database.Book)) string {
	l.t.Helper()
	hash := metafetch.CandidateSourceHash(cand)
	id := l.book(key, group, false, func(b *database.Book) {
		b.MetadataReviewStatus = new("matched")
		b.MetadataSource = new(cand.Source)
		b.MetadataSourceHash = new(hash)
		b.ASIN = new(cand.ASIN)
		b.Narrator = new(cand.Narrator)
		if edit != nil {
			edit(b)
		}
	})
	decoy := metafetch.MetadataCandidate{Title: "Synthetic Saga Two", Author: "Synthetic Author A", ASIN: "B00DECOY01", Source: "audible", Score: 0.99}
	l.putCache(id, []metafetch.MetadataCandidate{decoy, cand}, "")
	return id
}

func (l *vtLib) putCache(id string, cands []metafetch.MetadataCandidate, sourceHash string) {
	l.t.Helper()
	raw := make([]json.RawMessage, 0, len(cands))
	for _, c := range cands {
		b, err := json.Marshal(c)
		require.NoError(l.t, err)
		raw = append(raw, b)
	}
	require.NoError(l.t, l.st.PutMetadataCache(&database.MetadataCandidateCache{BookID: id, FetchedAt: time.Now().UTC(),
		Candidates: raw, SourceHash: sourceHash}))
}

func (l *vtLib) get(key string) *database.Book {
	l.t.Helper()
	b, err := l.st.GetBookByID(l.ids[key])
	require.NoError(l.t, err)
	require.NotNil(l.t, b)
	return b
}

func (l *vtLib) plan() (*repairs.PlanResult, map[string]repairs.Row) {
	l.t.Helper()
	series, err := l.st.GetAllSeries()
	require.NoError(l.t, err)
	res, err := repairs.RunPlan(context.Background(), l.fixer, nil, l.p.repairsPlanDeps(l.st, series), &fakeReporter{})
	require.NoError(l.t, err)
	stored := roundTripPlan(l.t, res)
	byGroup := map[string]repairs.Row{}
	for _, r := range stored.Rows {
		byGroup[r.RowID] = r
	}
	return &stored, byGroup
}

func (l *vtLib) apply(plan *repairs.PlanResult, dry bool, groups ...string) *repairs.ApplyResult {
	l.t.Helper()
	series, err := l.st.GetAllSeries()
	require.NoError(l.t, err)
	deps := repairs.ApplyDeps{Guard: l.st, Tags: repairsGuardTags(l.p.deps), Series: repairs.SeriesNamesFrom(series), OpID: vtTestOpID}
	if !dry {
		deps.Writer = repairs.NewWriter(l.st, l.st, l.fixer.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, vtTestOpID)
	}
	// The apply op's reporter names the op, as in production
	// (runRepairsApply), so Replan can recognise this op's own writes.
	res, err := repairs.RunApply(context.Background(), l.fixer, plan, "op-version-twin-plan", groups, dry, deps,
		&repairsOpReporter{id: vtTestOpID})
	require.NoError(l.t, err)
	return res
}

// primaryFlags snapshots every book's primary flag and merge target, which
// the fixer must never change.
func (l *vtLib) primaryFlags() map[string]string {
	l.t.Helper()
	out := map[string]string{}
	for k := range l.ids {
		b := l.get(k)
		out[k] = vtBoolStr(b.IsPrimaryVersion) + "|" + dcStr(b.MergedIntoBookID) + "|" + dcStr(b.VersionGroupID)
	}
	return out
}

func ptrCore(b *database.Book) *database.BookCore {
	c := b.Core()
	return &c
}

// An applied twin's record is applied to the primary through the normal
// apply (journaled history, match stamped, fill-only) and "undo last apply"
// reverts it. A dry run writes nothing; the primary flags never move.
func TestVersionTwinFixer_AppliedTwinCopyAndUndo(t *testing.T) {
	l := newVTLib(t)
	l.book("p", "g-applied", true, nil)
	l.appliedTwin("t", "g-applied", vtSaga(), nil)
	flags := l.primaryFlags()

	plan, rows := l.plan()
	row, ok := rows["g-applied"]
	require.True(t, ok, "rows %v", rows)
	require.True(t, row.Applicable(), "skipped %s: %s", row.Skipped, row.SkipReason)
	require.Equal(t, vtClassApplied, row.Class)
	require.Equal(t, l.ids["p"], row.Current["primary_id"])
	require.Equal(t, l.ids["t"], row.Current["twin_id"])
	require.Equal(t, "matched", row.Current["twin_review_status"])
	require.Equal(t, "B0SYNTH001", row.Current["twin_asin"])
	require.Equal(t, "75600", row.Current["primary_duration"])
	require.Contains(t, row.Reason, "B0SYNTH001")
	require.Equal(t, "matched", row.Proposed["primary_review_status"])
	require.Equal(t, row.Current["primary_title"], row.Proposed["primary_title"],
		"display keys are proposed unchanged, so the lane does not read them as cleared")
	require.Equal(t, row.Current["twin_id"], row.Proposed["twin_id"])
	require.Equal(t, "Synthetic Narrator A", row.Proposed["primary_narrator"])

	dry := l.apply(plan, true, "g-applied")
	require.Equal(t, 1, dry.ByOutcome[repairs.OutcomeWouldApply])
	require.Nil(t, l.get("p").MetadataReviewStatus, "a dry run writes nothing")

	res := l.apply(plan, false, "g-applied")
	require.Equal(t, 1, res.Applied, "outcomes %v rows %+v", res.ByOutcome, res.Rows)
	p := l.get("p")
	require.True(t, database.MetadataApplied(p.MetadataReviewStatus), "status %v", dcStr(p.MetadataReviewStatus))
	require.Equal(t, "Synthetic Narrator A", dcStr(p.Narrator), "the record's empty fields are filled")
	require.Equal(t, "B0SYNTH001", dcStr(p.ASIN), "the proposed ASIN fill lands")
	require.Equal(t, "Synthetic Saga", p.Title)
	require.Equal(t, metafetch.CandidateSourceHash(vtSaga()), dcStr(p.MetadataSourceHash))
	require.Equal(t, flags, l.primaryFlags(), "no book's primary flag, merge target or group changed")
	require.Equal(t, "matched", dcStr(l.get("t").MetadataReviewStatus), "the twin is not written")

	hist, err := l.st.GetBookChangeHistory(l.ids["p"], 50)
	require.NoError(t, err)
	require.NotEmpty(t, hist, "the apply journals metadata history")

	_, err = metafetch.NewService(l.st).UndoLastApply(l.ids["p"])
	require.NoError(t, err)
	p = l.get("p")
	require.Empty(t, dcStr(p.Narrator), "undo reverts the filled narrator")
	require.False(t, database.MetadataApplied(p.MetadataReviewStatus), "undo reverts the match stamp")
	require.Equal(t, flags, l.primaryFlags())
}

// A twin a plain fetch filled (review status auto_filled) is not an applied
// twin: the fixer keeps the strict database.MetadataApplied, so the twin's
// record is not read as a verified copy source. The group is a candidates
// group, nothing is stamped on the primary, and a primary that is itself
// auto_filled is not held as "resolved" (the fetch filled it, nobody verified
// the match, so the fixer may still offer it the twin's candidates).
func TestVersionTwinFixer_AutoFilledTwinIsNotAnAppliedTwin(t *testing.T) {
	l := newVTLib(t)
	l.book("p", "g-filled", true, nil)
	tid := l.book("t", "g-filled", false, func(b *database.Book) {
		b.MetadataReviewStatus = new(database.MetadataReviewAutoFilled)
	})
	l.putCache(tid, []metafetch.MetadataCandidate{vtSaga()}, metafetch.BatchSourceHash(tid, "Synthetic Saga", "Synthetic Author A"))

	plan, rows := l.plan()
	row, ok := rows["g-filled"]
	require.True(t, ok, "rows %v", rows)
	require.Equal(t, vtClassCandidates, row.Class, "an auto_filled twin is not the applied class")
	require.NotEqual(t, database.MetadataReviewAutoFilled, row.Proposed["primary_review_status"])

	res := l.apply(plan, false, "g-filled")
	require.Equal(t, 1, res.Applied, "outcomes %v rows %+v", res.ByOutcome, res.Rows)
	require.False(t, database.MetadataApplied(l.get("p").MetadataReviewStatus), "nothing is stamped as verified")
	require.Nil(t, l.get("p").MetadataReviewStatus)

	// An auto_filled primary is not "resolved": a fixer hold of that name
	// would stop the twin's candidates reaching a book nobody verified.
	l2 := newVTLib(t)
	l2.book("p", "g-filled-primary", true, func(b *database.Book) {
		b.MetadataReviewStatus = new(database.MetadataReviewAutoFilled)
	})
	tid2 := l2.book("t", "g-filled-primary", false, nil)
	l2.putCache(tid2, []metafetch.MetadataCandidate{vtSaga()}, metafetch.BatchSourceHash(tid2, "Synthetic Saga", "Synthetic Author A"))
	_, rows2 := l2.plan()
	row2, ok := rows2["g-filled-primary"]
	require.True(t, ok, "rows %v", rows2)
	require.NotEqual(t, vtHoldResolved, row2.Skipped, "an auto_filled primary is not held as resolved")
}

// A twin holding candidates (none applied) has them copied onto the primary,
// re-keyed so the primary's identity check accepts them; nothing is applied
// and the copy is journaled.
func TestVersionTwinFixer_CandidatesTwinCopy(t *testing.T) {
	l := newVTLib(t)
	l.book("p", "g-cands", true, nil)
	tid := l.book("t", "g-cands", false, nil)
	l.putCache(tid, []metafetch.MetadataCandidate{vtSaga()}, metafetch.BatchSourceHash(tid, "Synthetic Saga", "Synthetic Author A"))
	flags := l.primaryFlags()

	plan, rows := l.plan()
	row := rows["g-cands"]
	require.True(t, row.Applicable(), "skipped %s: %s", row.Skipped, row.SkipReason)
	require.Equal(t, vtClassCandidates, row.Class)

	res := l.apply(plan, false, "g-cands")
	require.Equal(t, 1, res.Applied, "outcomes %v rows %+v", res.ByOutcome, res.Rows)
	entry, err := l.st.GetMetadataCache(l.ids["p"])
	require.NoError(t, err)
	require.NotNil(t, entry)
	require.Len(t, entry.Candidates, 1)
	p := l.get("p")
	require.NoError(t, metafetch.NewService(l.st).ValidateCachedIdentityForBook(entry, p, []string{"Synthetic Author A"}),
		"the copy passes the primary's own identity check")
	require.Nil(t, p.MetadataReviewStatus, "nothing is applied")
	require.Equal(t, flags, l.primaryFlags())
	changes, err := l.st.GetOperationChanges(vtTestOpID)
	require.NoError(t, err)
	require.Len(t, changes, 1)
	require.Equal(t, undo.ChangeTypeMetadataCacheCopy, changes[0].ChangeType)

	// A re-plan: the primary holds candidates now, so the group is no row.
	_, rows = l.plan()
	_, still := rows["g-cands"]
	require.False(t, still)
}

// Every hold is a skipped row with its own kind, and apply never writes it.
func TestVersionTwinFixer_Holds(t *testing.T) {
	l := newVTLib(t)
	cases := map[string]string{}
	hold := func(group, kind string) { cases[group] = kind }

	// Two applied twins carrying different records.
	l.book("dis-p", "g-disagree", true, nil)
	l.appliedTwin("dis-t1", "g-disagree", vtSaga(), nil)
	other := vtSaga()
	other.ASIN = "B00OTHER01"
	l.appliedTwin("dis-t2", "g-disagree", other, nil)
	hold("g-disagree", vtHoldTwinsDisagree)

	// A locked field on the primary.
	l.book("lock-p", "g-locked", true, nil)
	l.appliedTwin("lock-t", "g-locked", vtSagaASIN("B0TWIN0001"), nil)
	require.NoError(t, l.st.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: l.ids["lock-p"],
		Field: database.FieldKeyTitle, OverrideValue: new(`"Synthetic Saga"`), OverrideLocked: true, UpdatedAt: time.Now()}))
	hold("g-locked", vtHoldLocked)

	// Different editions: runtime, abridgement, narrator.
	l.book("dur-p", "g-duration", true, func(b *database.Book) { b.Duration = new(60000) })
	l.appliedTwin("dur-t", "g-duration", vtSagaASIN("B0TWIN0002"), nil)
	hold("g-duration", vtHoldEdition)
	l.book("abr-p", "g-abridged", true, func(b *database.Book) { b.Abridged = new(true) })
	l.appliedTwin("abr-t", "g-abridged", vtSagaASIN("B0TWIN0003"), func(b *database.Book) { b.Abridged = new(false) })
	hold("g-abridged", vtHoldEdition)
	l.book("nar-p", "g-narrator", true, func(b *database.Book) { b.Narrator = new("Synthetic Narrator C") })
	l.appliedTwin("nar-t", "g-narrator", vtSagaASIN("B0TWIN0004"), nil)
	hold("g-narrator", vtHoldEdition)

	// Doctor Who: the twin's record names it, so the fixer's own record
	// check holds it before the framework's owner-manual guard (which also
	// would, on the books' titles).
	l.book("dw-p", "g-dw", true, func(b *database.Book) { b.Title = "Doctor Who: Synthetic Story" })
	l.appliedTwin("dw-t", "g-dw", vtDWASIN("B0TWIN0005"), func(b *database.Book) { b.Title = "Doctor Who: Synthetic Story" })
	hold("g-dw", vtHoldOwnerManual)

	// An iTunes-linked primary.
	l.book("it-p", "g-itunes", true, func(b *database.Book) { b.ITunesPersistentID = new("ABCDEF0123456789") })
	l.appliedTwin("it-t", "g-itunes", vtSagaASIN("B0TWIN0006"), nil)
	hold("g-itunes", vtHoldITunes)

	// A primary ABS does not list.
	l.book("abs-p", "g-abs", true, func(b *database.Book) { b.LibraryState = new("imported") })
	l.appliedTwin("abs-t", "g-abs", vtSagaASIN("B0TWIN0007"), nil)
	hold("g-abs", vtHoldNotABSListed)

	// A different title.
	l.book("id-p", "g-identity", true, func(b *database.Book) { b.Title = "Synthetic Saga Three" })
	l.appliedTwin("id-t", "g-identity", vtSagaASIN("B0TWIN0008"), nil)
	hold("g-identity", vtHoldIdentity)

	// An applied twin whose record is no longer in its cache.
	l.book("lost-p", "g-lost", true, nil)
	lt := l.appliedTwin("lost-t", "g-lost", vtSagaASIN("B0TWIN0009"), nil)
	require.NoError(t, l.st.DeleteMetadataCache(lt))
	hold("g-lost", vtHoldUnrecoverable)

	// The primary carries another ASIN.
	l.book("asin-p", "g-asin", true, func(b *database.Book) { b.ASIN = new("B00ELSEWH1") })
	l.appliedTwin("asin-t", "g-asin", vtSagaASIN("B0TWIN0010"), nil)
	hold("g-asin", vtHoldASINConflict)

	// The record is also on a book in another group.
	l.book("hash-p", "g-hash", true, nil)
	l.appliedTwin("hash-t", "g-hash", vtSaga(), nil)
	l.book("hash-out", "g-elsewhere", true, func(b *database.Book) {
		b.MetadataReviewStatus = new("matched")
		b.MetadataSourceHash = new(metafetch.CandidateSourceHash(vtSaga()))
	})
	hold("g-hash", vtHoldHashShared)

	// A primary whose files sit under books/itunes/** (no iTunes id): the
	// framework path guard is off for this fixer (ITunesDatabaseOnly), so
	// the fixer's own check is what holds it.
	l.book("itp-p", "g-itunes-path", true, func(b *database.Book) { b.FilePath = "/media/books/itunes/Synthetic Author A/Synthetic Saga" })
	l.appliedTwin("itp-t", "g-itunes-path", vtSagaASIN("B0TWIN0015"), nil)
	hold("g-itunes-path", vtHoldITunes)

	// Applied class, identity_stale: the twin's cache was fetched for an ASIN
	// the twin no longer carries, and the record does not carry the new one.
	l.book("stale-p", "g-stale-applied", true, nil)
	stale := vtSagaASIN("B0TWIN0016")
	st := l.appliedTwin("stale-t", "g-stale-applied", stale, func(b *database.Book) { b.ASIN = new("B0TWINNEW1") })
	entry, err := l.st.GetMetadataCache(st)
	require.NoError(t, err)
	entry.FetchedForASIN = "B0TWIN0016"
	require.NoError(t, l.st.PutMetadataCache(entry))
	hold("g-stale-applied", vtHoldIdentityStale)

	// Candidates class, identity_stale: the twin's candidates were fetched
	// for a title it no longer has.
	l.book("cstale-p", "g-stale-cands", true, nil)
	cst := l.book("cstale-t", "g-stale-cands", false, nil)
	l.putCache(cst, []metafetch.MetadataCandidate{vtSagaASIN("B0TWIN0017")}, metafetch.BatchSourceHash(cst, "Synthetic Saga Two", "Synthetic Author A"))
	hold("g-stale-cands", vtHoldIdentityStale)

	// Candidates class, twins_disagree: two unapplied twins with candidates
	// for different titles.
	l.book("cdis-p", "g-cand-disagree", true, nil)
	cd1 := l.book("cdis-t1", "g-cand-disagree", false, nil)
	l.putCache(cd1, []metafetch.MetadataCandidate{vtSagaASIN("B0TWIN0018")}, metafetch.BatchSourceHash(cd1, "Synthetic Saga", "Synthetic Author A"))
	cd2 := l.book("cdis-t2", "g-cand-disagree", false, func(b *database.Book) { b.Title = "Synthetic Saga Two" })
	l.putCache(cd2, []metafetch.MetadataCandidate{vtSagaASIN("B0TWIN0019")}, metafetch.BatchSourceHash(cd2, "Synthetic Saga Two", "Synthetic Author A"))
	hold("g-cand-disagree", vtHoldTwinsDisagree)

	// Two primaries in one group.
	l.book("amb-p1", "g-ambiguous", true, nil)
	l.book("amb-p2", "g-ambiguous", true, nil)
	l.appliedTwin("amb-t", "g-ambiguous", vtSagaASIN("B0TWIN0011"), nil)
	hold("g-ambiguous", vtHoldPrimaryAmbiguous)

	// Candidates twin with a different author is held too.
	other2, err2 := l.st.CreateAuthor("Synthetic Author B")
	err = err2
	require.NoError(t, err)
	l.book("ca-p", "g-cand-author", true, func(b *database.Book) { b.AuthorID = &other2.ID })
	cat := l.book("ca-t", "g-cand-author", false, nil)
	l.putCache(cat, []metafetch.MetadataCandidate{vtSaga()}, metafetch.BatchSourceHash(cat, "Synthetic Saga", "Synthetic Author A"))
	hold("g-cand-author", vtHoldIdentity)

	flags := l.primaryFlags()
	plan, rows := l.plan()
	var groups []string
	for g, kind := range cases {
		row, ok := rows[g]
		require.True(t, ok, "group %s is a row", g)
		require.Equal(t, kind, row.Skipped, "group %s: %s", g, row.SkipReason)
		require.NotEmpty(t, row.SkipReason, g)
		groups = append(groups, g)
	}
	res := l.apply(plan, false, groups...)
	require.Zero(t, res.Applied, "outcomes %v", res.ByOutcome)
	for k := range l.ids {
		b := l.get(k)
		if k == "hash-out" || !vtIsPrimary(ptrCore(b)) {
			continue
		}
		require.Nil(t, b.MetadataReviewStatus, "held primary %s was applied", k)
		require.NotEqual(t, "Synthetic Narrator A", dcStr(b.Narrator), "held primary %s was filled", k)
		entry, err := l.st.GetMetadataCache(b.ID)
		require.NoError(t, err)
		require.Nil(t, entry, "held primary %s got candidates", k)
	}
	require.Equal(t, flags, l.primaryFlags())
}

// A row whose primary changed after the plan is refused changed_since_plan:
// demoted (re-elected elsewhere), applied by someone else, or retitled.
func TestVersionTwinFixer_ChangedSincePlan(t *testing.T) {
	l := newVTLib(t)
	l.book("demote-p", "g-demote", true, nil)
	l.appliedTwin("demote-t", "g-demote", vtSagaASIN("B0TWIN0012"), nil)
	l.book("applied-p", "g-applied-later", true, nil)
	l.appliedTwin("applied-t", "g-applied-later", vtSagaASIN("B0TWIN0013"), nil)
	l.book("retitle-p", "g-retitle", true, nil)
	l.appliedTwin("retitle-t", "g-retitle", vtSagaASIN("B0TWIN0014"), nil)

	plan, rows := l.plan()
	for _, g := range []string{"g-demote", "g-applied-later", "g-retitle"} {
		require.True(t, rows[g].Applicable(), "%s: %s", g, rows[g].SkipReason)
	}
	_, err := l.st.ModifyBook(l.ids["demote-p"], func(b *database.Book) error { b.IsPrimaryVersion = new(false); return nil })
	require.NoError(t, err)
	_, err = l.st.ModifyBook(l.ids["applied-p"], func(b *database.Book) error { b.MetadataReviewStatus = new("matched"); return nil })
	require.NoError(t, err)
	_, err = l.st.ModifyBook(l.ids["retitle-p"], func(b *database.Book) error { b.Title = "Synthetic Saga (Unabridged)"; return nil })
	require.NoError(t, err)

	res := l.apply(plan, false, "g-demote", "g-applied-later", "g-retitle")
	require.Equal(t, 3, res.ChangedSincePlan, "outcomes %v rows %+v", res.ByOutcome, res.Rows)
	require.Empty(t, dcStr(l.get("demote-p").Narrator))
	require.Empty(t, dcStr(l.get("retitle-p").Narrator))
	require.False(t, *l.get("demote-p").IsPrimaryVersion, "the fixer never re-elects")
}

// The apply's under-lock guard: a primary demoted between the re-plan and
// the write is refused inside the commit, and nothing is written.
func TestVersionTwinFixer_UnderLockGuardRefusesDemotedPrimary(t *testing.T) {
	l := newVTLib(t)
	l.book("p", "g-race", true, nil)
	l.appliedTwin("t", "g-race", vtSaga(), nil)
	_, rows := l.plan()
	fresh, err := l.fixer.Replan(context.Background(), nil, rows["g-race"], &fakeReporter{})
	require.NoError(t, err)
	require.True(t, fresh.Applicable(), fresh.SkipReason)

	_, err = l.st.ModifyBook(l.ids["p"], func(b *database.Book) error { b.IsPrimaryVersion = new(false); return nil })
	require.NoError(t, err)
	w := repairs.NewWriter(l.st, l.st, l.fixer.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, vtTestOpID)
	err = l.fixer.Apply(context.Background(), w, fresh)
	require.Error(t, err)
	require.True(t, errors.Is(err, repairs.ErrChangedSincePlan), err.Error())
	p := l.get("p")
	require.Nil(t, p.MetadataReviewStatus)
	require.Empty(t, dcStr(p.Narrator))
	require.False(t, *p.IsPrimaryVersion)
}

// retiringTwinService is the real metadata service, except that it retires one
// book the moment the apply is asked to write it: the window between the
// fixer's own pre-write check (vtPreWrite) and the apply's commit, which no
// check before the write can close.
type retiringTwinService struct {
	VersionTwinMetadataService
	retire func(id string)
}

func (r retiringTwinService) ApplyMetadataCandidateWithOptions(id string, c metafetch.MetadataCandidate, fields []string, opts metafetch.ApplyOptions) (*metafetch.FetchMetadataResponse, error) {
	r.retire(id)
	return r.VersionTwinMetadataService.ApplyMetadataCandidateWithOptions(id, c, fields, opts)
}

// retiringTwinDeps hands the fixer retiringTwinService over the fixture store.
type retiringTwinDeps struct {
	fakeDeps
	retire func(id string)
}

func (d retiringTwinDeps) VersionTwinMetadataService() VersionTwinMetadataService {
	return retiringTwinService{VersionTwinMetadataService: d.fakeDeps.VersionTwinMetadataService(), retire: d.retire}
}

// A primary retired (trashed, or merged into another book) AFTER the fixer's
// pre-write check and before the apply's commit is refused, and the row
// reports changed_since_plan like every other race, not a failure: the
// metafetch apply refuses a retired book before this fixer's own under-lock
// guard runs, so the refusal has to be mapped back.
func TestVersionTwinFixer_PrimaryRetiredBeforeWriteIsChangedSincePlan(t *testing.T) {
	retire := map[string]func(*database.Book) error{
		"trashed": func(b *database.Book) error { b.MarkedForDeletion = new(true); return nil },
		"merged":  func(b *database.Book) error { b.MergedIntoBookID = new("someone-else"); return nil },
	}
	for name, mutate := range retire {
		t.Run(name, func(t *testing.T) {
			l := newVTLib(t)
			l.book("p", "g-retire-race", true, nil)
			l.appliedTwin("t", "g-retire-race", vtSaga(), nil)
			_, rows := l.plan()
			fresh, err := l.fixer.Replan(context.Background(), nil, rows["g-retire-race"], &fakeReporter{})
			require.NoError(t, err)
			require.True(t, fresh.Applicable(), fresh.SkipReason)

			// The apply retires the primary the moment it is asked to write it.
			l.p.deps = retiringTwinDeps{store: l.st, retire: func(id string) {
				_, merr := l.st.ModifyBook(id, mutate)
				require.NoError(t, merr)
			}}
			w := repairs.NewWriter(l.st, l.st, l.fixer.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, vtTestOpID)
			err = l.fixer.Apply(context.Background(), w, fresh)
			require.Error(t, err)
			require.True(t, errors.Is(err, repairs.ErrChangedSincePlan), "got %v", err)
			p := l.get("p")
			require.Nil(t, p.MetadataReviewStatus, "a retired primary must not be written")
			require.Empty(t, dcStr(p.Narrator))
		})
	}
}

// A primary retired AFTER the replan and BEFORE the apply starts is refused by
// the fixer's own pre-write check (vtStillNeeds), not only by the metafetch
// apply behind it: that second refusal would also map to changed_since_plan, so
// the layer is pinned by the error text. A merged-into id of only whitespace is
// retired by the one rule, so it takes the same path.
func TestVersionTwinFixer_PrimaryRetiredBeforeTheApplyIsRefusedByTheFixersOwnCheck(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*database.Book) error
		want   string
	}{
		{"trashed", func(b *database.Book) error { b.MarkedForDeletion = new(true); return nil }, "is gone"},
		{"merged", func(b *database.Book) error { b.MergedIntoBookID = new("someone-else"); return nil }, "was merged into"},
		{"whitespace_only_merged_into", func(b *database.Book) error { b.MergedIntoBookID = new("   "); return nil }, "was merged into"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l := newVTLib(t)
			l.book("p", "g-pre-write", true, nil)
			l.appliedTwin("t", "g-pre-write", vtSaga(), nil)
			_, rows := l.plan()
			fresh, err := l.fixer.Replan(context.Background(), nil, rows["g-pre-write"], &fakeReporter{})
			require.NoError(t, err)
			require.True(t, fresh.Applicable(), fresh.SkipReason)

			_, err = l.st.ModifyBook(l.ids["p"], c.mutate)
			require.NoError(t, err)
			w := repairs.NewWriter(l.st, l.st, l.fixer.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, vtTestOpID)
			err = l.fixer.Apply(context.Background(), w, fresh)

			require.Error(t, err)
			require.True(t, errors.Is(err, repairs.ErrChangedSincePlan), "got %v", err)
			require.Contains(t, err.Error(), c.want, "the fixer's own check, not the apply behind it")
			require.Nil(t, l.get("p").MetadataReviewStatus, "a retired primary must not be written")
		})
	}
}

// "Live" is the one retired rule (BookCore.IsRetired), not a local reading of
// the merged-into id: a primary whose merged-into id is only whitespace is
// retired by that rule (it does not trim), so its group is not planned. The old
// local copy trimmed the id and called such a primary live. No writer produces
// a whitespace-only id, so this pins agreement with the rule, not a population.
func TestVersionTwinFixer_PrimaryWithWhitespaceOnlyMergedIntoIsRetiredByTheOneRule(t *testing.T) {
	// Two libraries, not two groups in one: a second group with the same title
	// and author is a cross-group collision the planner holds on its own.
	live := newVTLib(t)
	live.book("p", "g", true, nil)
	live.appliedTwin("t", "g", vtSaga(), nil)
	_, liveRows := live.plan()
	require.True(t, liveRows["g"].Applicable(), "control: a live primary's group is planned: %+v", liveRows["g"])

	spaces := newVTLib(t)
	spaces.book("p", "g", true, func(b *database.Book) { b.MergedIntoBookID = new("   ") })
	spaces.appliedTwin("t", "g", vtSaga(), nil)
	require.True(t, spaces.get("p").IsRetired(), "fixture: the one rule must call a whitespace-only merged-into id retired")
	_, rows := spaces.plan()
	if r, ok := rows["g"]; ok {
		require.False(t, r.Applicable(), "a retired primary's group is not applicable: %+v", r)
	}
}

// The fixer is registered in the Repairs lane, cleared for iTunes twins'
// database rows, and holds the scan stand-down for its writes.
func TestVersionTwinFixer_Registered(t *testing.T) {
	p := &Plugin{deps: fakeDeps{}}
	f, ok := p.Repairs().Get(versionTwinFixerID)
	require.True(t, ok)
	require.True(t, repairs.AllowsITunesDatabaseOnly(f))
	require.False(t, repairs.SkipsScanStandDown(f))
}

// The local catalog's manual-only tag holds a candidate for the version-twin
// copy whatever its visible fields say (the catalog also flags by subtitle-free
// series membership the checks below do not see).
func TestVTRecordManualOnly_CatalogTagHoldsNeutralFields(t *testing.T) {
	c := metafetch.MetadataCandidate{Title: "Synthetic Field Notes", Publisher: "Synthetic Press", Series: "Synthetic Series",
		Source: "Audible Catalog (local)"}
	require.Empty(t, vtRecordManualOnly(&c), "fixture: neutral fields are not held")
	c.ManualOnly = true
	require.Contains(t, vtRecordManualOnly(&c), "manual-only by the local catalog")

	raw, err := json.Marshal(c)
	require.NoError(t, err)
	row := &database.MetadataCandidateCache{BookID: "b1", Candidates: []json.RawMessage{raw}}
	require.Contains(t, vtCandidatesManualOnly(row), "(#1)")
}

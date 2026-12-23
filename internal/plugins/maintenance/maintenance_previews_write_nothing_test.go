// file: internal/plugins/maintenance/maintenance_previews_write_nothing_test.go
// guid: 284d4919-6a6a-4d85-8408-a820aeb85451

package maintenance

// A books.maintenance.* kind that declares Effects.PreviewReads has its dry run
// dispatched claiming no writes, so it runs beside every writer. Core refuses
// only what it sees (rc.Writer().Do, rc.StandDown, a Live child): a store call
// the body makes directly is not seen. So a kind opts in only after its NATIVE
// definition, built with the production deps over a real store, has been run in
// Preview on a fixture where it finds work and been measured to write nothing.
//
// The measure is the one fixer_plans_write_nothing_test.go makes
// (measurePlanWrites: a recording IndexStager, the committed-write counter, a
// digest of every key and value, a digest of the fixture directories). Each case
// then runs the same definition Live on the same fixture and requires the same
// measure to see writes: that shows it looks at the store the kind writes.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/jobs"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
	"github.com/stretchr/testify/require"
)

// previewGateWriter is the run's writer. In Preview it does what core's does:
// it does not call fn and answers ErrPreview. In Live it makes the write.
type previewGateWriter struct {
	mode tasks.Mode

	mu    sync.Mutex
	asked []string
}

func (w *previewGateWriter) Do(ctx context.Context, wr tasks.Write, fn func(context.Context) ([]tasks.Change, error)) error {
	w.mu.Lock()
	w.asked = append(w.asked, wr.Name)
	w.mu.Unlock()
	if w.mode == tasks.ModePreview {
		return tasks.ErrPreview
	}
	_, err := fn(ctx)
	return err
}

func (*previewGateWriter) MarkRowApplied(context.Context, string)           {}
func (*previewGateWriter) RowApplied(context.Context, string) (bool, error) { return false, nil }

// previewText collects a run's log records and progress lines.
type previewText struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (p *previewText) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.buf.Write(b)
}

func (p *previewText) String() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.buf.String()
}

// previewHost is t6g1Host, which records stand-downs, plus what the run said and
// what it asked to enqueue. A Preview run is refused a stand-down and a child,
// as core refuses a PreviewReads run.
type previewHost struct {
	*t6g1Host
	text *previewText

	enqMu sync.Mutex
	enq   []tasks.Kind
}

func (h *previewHost) Log() *slog.Logger {
	return slog.New(slog.NewTextHandler(h.text, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func (h *previewHost) ReportUpdate(_ int64, _ tasks.Total, msg string) {
	fmt.Fprintf(h.text, "progress: %s\n", msg)
}

func (h *previewHost) StandDown(key tasks.Key) (tasks.Hold, error) {
	hold, err := h.t6g1Host.StandDown(key)
	if h.mode == tasks.ModePreview {
		return nil, tasks.ErrPreviewWrites
	}
	return hold, err
}

func (h *previewHost) Enqueue(kind tasks.Kind, _ any, _ ...tasks.StartOption) (tasks.RunRef, error) {
	h.enqMu.Lock()
	defer h.enqMu.Unlock()
	h.enq = append(h.enq, kind)
	return tasks.RunRef{}, tasks.ErrPreviewWrites
}

// previewRun is what one run of a definition left behind.
type previewRun struct {
	res        json.RawMessage
	text       string
	asked      []string
	standDowns []tasks.Key
	enqueued   []tasks.Kind
}

// previewFixture is one kind built over one seeded store.
type previewFixture struct {
	st     *database.PebbleStore
	def    tasks.Definition
	params string
	// roots are the directories the run could write files into.
	roots []string
	// liveParams is the control run's params where a live run takes others.
	liveParams string
	// morePreviews are further params a Preview of the kind reaches different
	// code with; each is measured to write nothing.
	morePreviews []string
	// liveWritesFiles requires the control run to write a file under roots: the
	// kind's Preview takes the same report param and must not.
	liveWritesFiles bool
	// found asserts that the Preview found work to do.
	found func(t *testing.T, run previewRun)
}

// previewWriteSwitches are params that ask for a write, or for more of one.
var previewWriteSwitches = map[string]any{"apply": true, "dry_run": false, "dryRun": false, "force": true}

// previewWithSwitch is params, a JSON object or "", with key set to v.
func previewWithSwitch(t *testing.T, params, key string, v any) string {
	t.Helper()
	m := map[string]any{}
	if params != "" {
		require.NoError(t, json.Unmarshal([]byte(params), &m))
	}
	m[key] = v
	out, err := json.Marshal(m)
	require.NoError(t, err)
	return string(out)
}

func runMaintenancePreviewDef(t *testing.T, f previewFixture, mode tasks.Mode) previewRun {
	t.Helper()
	params := f.params
	if mode == tasks.ModeLive && f.liveParams != "" {
		params = f.liveParams
	}
	run, err := tryMaintenancePreviewDef(t, f, mode, params)
	require.NoError(t, err, "%s run:\n%s", mode, run.text)
	return run
}

// tryMaintenancePreviewDef runs the fixture's definition with params and
// returns what the run left behind, and its refusal or failure.
func tryMaintenancePreviewDef(t *testing.T, f previewFixture, mode tasks.Mode, params string) (previewRun, error) {
	t.Helper()
	decode, task := t6g1Runner(t, f.def)
	var raw json.RawMessage
	if params != "" {
		raw = json.RawMessage(params)
	}
	p, err := decode(raw)
	if err != nil {
		return previewRun{}, err
	}
	w := &previewGateWriter{mode: mode}
	h := &previewHost{
		t6g1Host: &t6g1Host{FakeRun: taskstest.NewFakeRun(context.Background(), f.def.Kind()), mode: mode, w: w},
		text:     &previewText{},
	}
	// Several of these kinds log their counts to the process logger, not the
	// run's, so it is collected too.
	prev, prevOut, prevFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(h.Log())
	defer func() {
		slog.SetDefault(prev)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()
	res, err := task.Run(tasks.NewRC(h), p)
	return previewRun{res: res, text: h.text.String(), asked: w.asked, standDowns: h.standDowns(), enqueued: h.enq}, err
}

// previewG1 builds kind with group 1's production deps over st. results are what
// the metadata source answers a fetch.
func previewG1(t *testing.T, st *database.PebbleStore, kind tasks.Kind, results []metadata.BookMetadata) tasks.Definition {
	t.Helper()
	deps, err := newT6G1Deps(st, g1NoRuns{}, g1TestInputs(st, results), g1TestKey)
	require.NoError(t, err)
	return t6g1ByKind(t, (&Plugin{}).t6g1Kinds(deps, nil), kind)
}

// previewJob is the native kind of one maintenance job over its production
// deps.
func previewJob(t *testing.T, st *database.PebbleStore, id string) tasks.Definition {
	t.Helper()
	deps, err := newJobsDeps(st)
	require.NoError(t, err)
	defs, err := jobs.Kinds(deps, nil)
	require.NoError(t, err)
	return t6g1ByKind(t, defs, previewJobKind(id))
}

func previewJobKind(id string) tasks.Kind { return tasks.Kind("books.maintenance." + id) }

// previewWriteFile makes path, and its directories, holding content.
func previewWriteFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func previewCreateBook(t *testing.T, s *database.PebbleStore, b *database.Book) *database.Book {
	t.Helper()
	out, err := s.CreateBook(b)
	require.NoError(t, err)
	return out
}

// previewSays requires each want in what the run logged and reported.
func previewSays(wants ...string) func(*testing.T, previewRun) {
	return func(t *testing.T, run previewRun) {
		t.Helper()
		for _, want := range wants {
			require.Contains(t, run.text, want, "the preview did not find the work the fixture holds")
		}
	}
}

// previewJunkAuthor is an author row the creation gate would refuse today, made
// the way the library's own came to be: created under one name, then renamed.
func previewJunkAuthor(t *testing.T, s *database.PebbleStore, name string) *database.Author {
	t.Helper()
	a := repairAuthor(t, s, fmt.Sprintf("Placeholder Person %x", name))
	require.NoError(t, s.UpdateAuthorName(a.ID, name))
	a.Name = name
	return a
}

// previewBook is a book of one version group, credited to one author.
func previewBook(t *testing.T, s *database.PebbleStore, id, title, group string, a *database.Author) {
	t.Helper()
	_, err := s.CreateBook(&database.Book{ID: id, Title: title, FilePath: "/lib/" + id + ".m4b", AuthorID: &a.ID, VersionGroupID: &group})
	require.NoError(t, err)
	require.NoError(t, s.SetBookAuthors(id, []database.BookAuthor{{BookID: id, AuthorID: a.ID, Role: "author"}}))
}

// maintenancePreviewCases is one fixture per kind measured.
func maintenancePreviewCases() map[tasks.Kind]func(t *testing.T) previewFixture {
	return map[tasks.Kind]func(t *testing.T) previewFixture{
		authorConjunctionRepairKind: func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			jane := repairAuthor(t, s, "Selina Kyle")
			merge := previewJunkAuthor(t, s, "& Selina Kyle")
			rename := previewJunkAuthor(t, s, "& Dick Grayson")
			repairBook(t, s, "keep", &jane.ID, jane.ID)
			repairBook(t, s, "merge-me", &merge.ID, merge.ID)
			repairBook(t, s, "rename-me", &rename.ID, rename.ID)
			return previewFixture{
				st: s, def: previewG1(t, s, authorConjunctionRepairKind, nil),
				found: previewSays("would_merge_into_existing:1", "would_rename_in_place:1"),
			}
		},
		authorStripMergeKind: func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			real := repairAuthor(t, s, "Bruce Wayne")
			numbered := previewJunkAuthor(t, s, "001-147 Bruce Wayne")
			junk := previewJunkAuthor(t, s, "Track 01")
			repairBook(t, s, "bk-merge", &numbered.ID, numbered.ID)
			repairBook(t, s, "bk-junk", &real.ID, real.ID, junk.ID)
			unmatched := previewJunkAuthor(t, s, "003 Harvey Dent")
			repairBook(t, s, "bk-unmatched", &real.ID, real.ID, unmatched.ID)
			// An author row that is a book's own title, with a version sibling
			// that names the person: the relink plan's read path.
			title := previewJunkAuthor(t, s, "The Long Halloween")
			previewBook(t, s, "bk-title", "The Long Halloween", "vg1", title)
			previewBook(t, s, "bk-sibling", "The Long Halloween (remaster)", "vg1", real)
			return previewFixture{
				st: s, def: previewG1(t, s, authorStripMergeKind, nil),
				// Every branch a params flag opens is in the measured preview.
				params: `{"delete_unmatched":true,"delete_title_as_author":true,"relink_title_as_author":true}`,
				found: previewSays("mergeable=1", "junk=1", "title-as-author=1", "relink-planned=1",
					`001-147 Bruce Wayne`, `delete \"Track 01\"`, `delete \"003 Harvey Dent\"`),
			}
		},
		authorIDRepairKind: func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			x := repairAuthor(t, s, "Bruce Wayne")
			y := repairAuthor(t, s, "bruce twin")
			w := repairAuthor(t, s, "Dick Grayson")
			require.NoError(t, s.UpdateAuthorName(y.ID, "BRUCE WAYNE"))
			dangling := 99999
			repairBook(t, s, "xonly1", &x.ID, x.ID)
			repairBook(t, s, "dangl", &dangling, dangling, w.ID)
			return previewFixture{
				st: s, def: previewG1(t, s, authorIDRepairKind, nil),
				found: func(t *testing.T, run previewRun) {
					var r authorIDRepairResult
					require.NoError(t, json.Unmarshal(run.res, &r))
					require.Equal(t, 1, r.DanglingBooks, "a book with an author id no row has")
					require.Equal(t, 1, r.DuplicateOutcomes[authorIDMergeWouldMerge], "outcomes %v", r.DuplicateOutcomes)
				},
			}
		},
		authorPathLinkKind: func(t *testing.T) previewFixture {
			s := pathLinkPebble(t)
			a, err := s.CreateAuthor("Bruce Wayne")
			require.NoError(t, err)
			for i := range 3 {
				pathLinkCreateBook(t, s, fmt.Sprintf("fill%d", i), fmt.Sprintf("/lib/Filler/f%d/x.m4b", i), &a.ID)
			}
			pathLinkCreateBook(t, s, "link-me", "/lib/Bruce Wayne/Year One/x.m4b", nil)
			pathLinkCreateBook(t, s, "create-me", "/lib/Selina Kyle/Hunted/x.m4b", nil)
			return previewFixture{
				st: s, def: previewG1(t, s, authorPathLinkKind, nil),
				found: func(t *testing.T, run previewRun) {
					var r authorPathLinkResult
					require.NoError(t, json.Unmarshal(run.res, &r))
					require.Equal(t, 1, r.Outcomes[authorPathLinkWouldLink], "outcomes %v", r.Outcomes)
					require.Equal(t, 1, r.Outcomes[authorPathLinkWouldCreate], "outcomes %v", r.Outcomes)
				},
			}
		},
		splitJoinedNarratorsKind: func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			joined, err := s.CreateNarrator("Kevin Conroy & Tara Strong")
			require.NoError(t, err)
			narrated := func(id string) {
				_, err := s.CreateBook(&database.Book{ID: id, Title: "T " + id, FilePath: "/lib/" + id + ".m4b"})
				require.NoError(t, err)
				require.NoError(t, s.SetBookNarrators(id, []database.BookNarrator{{BookID: id, NarratorID: joined.ID, Role: "narrator"}}))
			}
			narrated("duet")
			// Credited to an author who is no narrator, so the book is split, not held.
			author := repairAuthor(t, s, "Paul Dini")
			require.NoError(t, s.SetBookAuthors("duet", []database.BookAuthor{{BookID: "duet", AuthorID: author.ID, Role: "author"}}))
			// A link whose book row is gone: the orphan branch of the plan.
			require.NoError(t, s.SetBookNarrators("gone", []database.BookNarrator{{BookID: "gone", NarratorID: joined.ID, Role: "narrator"}}))
			deps := newT6G5Deps(s, &g5TestHost{s: s, root: t.TempDir()}, g5TestKey)
			return previewFixture{
				st: s, def: t6g1ByKind(t, (&Plugin{}).t6g5Kinds(deps, nil), splitJoinedNarratorsKind),
				found: func(t *testing.T, run previewRun) {
					var r splitJoinedReport
					require.NoError(t, json.Unmarshal(run.res, &r))
					require.Equal(t, 1, r.BooksAffected, "%+v", r)
					require.Equal(t, 1, r.OrphanLinks, "%+v", r)
					require.Zero(t, r.HeldForReview, "%+v", r)
				},
			}
		},
		resolveProductionAuthorsKind: func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			prod, err := s.CreateAuthor("Gotham Playhouse Theater")
			require.NoError(t, err)
			repairBook(t, s, "b1", &prod.ID, prod.ID)
			results := []metadata.BookMetadata{{Title: "T b1", Author: "Bruce Wayne", Publisher: "Wayne Enterprises"}}
			return previewFixture{
				st: s, def: previewG1(t, s, resolveProductionAuthorsKind, results),
				found: previewSays("would re-fetch metadata for 1 books"),
			}
		},
	}
}

// maintenanceJobPreviewCases is one fixture per maintenance job measured.
func maintenanceJobPreviewCases() map[tasks.Kind]func(t *testing.T) previewFixture {
	return map[tasks.Kind]func(t *testing.T) previewFixture{
		previewJobKind("fix-author-narrator-swap"): func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			a := repairAuthor(t, s, "Kevin Conroy")
			previewCreateBook(t, s, &database.Book{ID: "swapped", Title: "Year One", FilePath: "/lib/swapped.m4b", AuthorID: &a.ID, Narrator: new("Kevin Conroy")})
			return previewFixture{
				st: s, def: previewJob(t, s, "fix-author-narrator-swap"),
				found: previewSays("Author/narrator swap detected: Kevin Conroy", "found=1"),
			}
		},
		previewJobKind("fix-read-by-narrator"): func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			a := repairAuthor(t, s, "Year One")
			previewCreateBook(t, s, &database.Book{ID: "read-by", Title: "read by Kevin Conroy", FilePath: "/lib/read-by.m4b", AuthorID: &a.ID})
			return previewFixture{
				st: s, def: previewJob(t, s, "fix-read-by-narrator"),
				found: previewSays("found=1"),
			}
		},
		previewJobKind("cleanup-series"): func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			a := repairAuthor(t, s, "Bruce Wayne")
			b := repairAuthor(t, s, "Dick Grayson")
			inSeries := func(name string, author *database.Author, ids ...string) {
				ser, err := s.CreateSeries(name, &author.ID)
				require.NoError(t, err)
				for _, id := range ids {
					previewCreateBook(t, s, &database.Book{ID: id, Title: "T " + id, FilePath: "/lib/" + id + ".m4b", AuthorID: &author.ID, SeriesID: &ser.ID})
				}
			}
			inSeries("Solo", a, "solo1")
			inSeries("Gotham Files", a, "g1", "g2", "g3")
			inSeries("Gotham Files", b, "g4", "g5")
			return previewFixture{
				st: s, def: previewJob(t, s, "cleanup-series"),
				found: previewSays("singleFound=1", "dupFound=1", "dupMergeFromSeries=1"),
			}
		},
		previewJobKind("fix-version-groups"): func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			grouped := func(id, title string) {
				previewCreateBook(t, s, &database.Book{ID: id, Title: title, FilePath: "/nowhere/" + id + ".m4b", VersionGroupID: new("vg1")})
			}
			grouped("v1", "Year One")
			grouped("v2", "Year One (remaster)")
			grouped("v3", "Hush")
			// A book whose path is an author directory holding two books.
			root := t.TempDir()
			author := filepath.Join(root, "Jeph Loeb")
			previewWriteFile(t, filepath.Join(author, "The Long Halloween", "01.mp3"), "halloween")
			previewWriteFile(t, filepath.Join(author, "Dark Victory", "01.mp3"), "victory")
			previewCreateBook(t, s, &database.Book{ID: "authordir", Title: "The Long Halloween", FilePath: author})
			return previewFixture{
				st: s, def: previewJob(t, s, "fix-version-groups"), roots: []string{root},
				found: previewSays("mismatch_fixed=1", "author_dir_fixed=1"),
			}
		},
		previewJobKind("normalize-primary-flags"): func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			previewCreateBook(t, s, &database.Book{ID: "hidden", Title: "Year One", FilePath: "/lib/hidden.m4b", IsPrimaryVersion: new(false)})
			return previewFixture{
				st: s, def: previewJob(t, s, "normalize-primary-flags"),
				found: previewSays("would_write=1"),
			}
		},
		previewJobKind("repoint-version-primary"): func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			a := repairAuthor(t, s, "Bruce Wayne")
			single := func(path string, b *database.Book) {
				b.FilePath, b.Duration, b.AuthorID = path, new(1200), &a.ID
				created := previewCreateBook(t, s, b)
				require.NoError(t, s.CreateBookFile(&database.BookFile{BookID: created.ID, FilePath: path, Duration: database.Secs(1200)}))
			}
			// A chapter run whose members are all non-primary, each version
			// grouped with an organized single-file twin.
			for i := range 3 {
				group := fmt.Sprintf("vg-%d", i+1)
				single(fmt.Sprintf("/lib/imported/Saga/Saga - %d.mp3", i+1), &database.Book{
					Title: fmt.Sprint(i + 1), IsPrimaryVersion: new(false), VersionGroupID: &group, LibraryState: new("imported"),
				})
				single(fmt.Sprintf("/lib/org/Saga %d/Saga %d.mp3", i+1, i+1), &database.Book{
					Title: fmt.Sprintf("Saga %d", i+1), IsPrimaryVersion: new(true), VersionGroupID: &group, LibraryState: new("organized"),
				})
			}
			return previewFixture{
				st: s, def: previewJob(t, s, "repoint-version-primary"),
				found: func(t *testing.T, run previewRun) {
					var r struct {
						Counts map[string]int `json:"counts"`
					}
					require.NoError(t, json.Unmarshal(run.res, &r))
					require.Equal(t, 3, r.Counts["would_repoint"], "%s", run.res)
				},
			}
		},
		previewJobKind("recompute-book-aggregates"): func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			b := previewCreateBook(t, s, &database.Book{ID: "stale", Title: "Year One", FilePath: "/lib/stale.m4b"})
			require.NoError(t, s.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: "/lib/stale.m4b", Duration: database.Secs(1200), FileSize: 10}))
			_, err := s.ModifyBook(b.ID, func(cur *database.Book) error {
				cur.Duration = new(1)
				return nil
			})
			require.NoError(t, err)
			return previewFixture{
				st: s, def: previewJob(t, s, "recompute-book-aggregates"),
				found: previewSays("updated=1"),
			}
		},
	}
}

// previewTags makes the metadata package read byBase as the tags of the files
// with those names.
func previewTags(t *testing.T, byBase map[string]metadata.Metadata) {
	t.Helper()
	metadata.SetMetadataExtractor(&mapTagExtractor{byBase: byBase})
	t.Cleanup(func() { drainAbandonedTagReads(t); metadata.SetMetadataExtractor(nil) })
}

// previewG7 builds kind with group 7's production deps over st, with root as
// the library root. prober stands in for ffprobe, a read; a tag read goes
// through the metadata package's extractor, which a case may set.
func previewG7(t *testing.T, st *database.PebbleStore, kind tasks.Kind, root string, prober versionprimary.ChapterProber) tasks.Definition {
	t.Helper()
	deps := newT6G7Deps(G7Inputs{
		Reads: st, Writes: st,
		RootDir:               func() string { return root },
		StandDownKey:          "books.gotham-watch",
		InvalidateSeriesCache: func() {},
		SupportedExtensions:   func() []string { return []string{".m4b", ".mp3"} },
		ChapterProber:         func() (versionprimary.ChapterProber, error) { return prober, nil },
	})
	return t6g1ByKind(t, (&Plugin{}).t6g7Kinds(deps, nil), kind)
}

// maintenanceG7PreviewCases is one fixture per group 7 kind measured.
func maintenanceG7PreviewCases() map[tasks.Kind]func(t *testing.T) previewFixture {
	return map[tasks.Kind]func(t *testing.T) previewFixture{
		titleBackfillKind: func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			previewCreateBook(t, s, &database.Book{ID: "marked", Title: "(76/85) Year One", FilePath: "/lib/marked.m4b"})
			return previewFixture{
				st: s, def: previewG7(t, s, titleBackfillKind, t.TempDir(), nil),
				found: previewSays("book marked: "),
			}
		},
		titleRepairKind: func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			root := t.TempDir()
			b := previewCreateBook(t, s, &database.Book{ID: "leaked", Title: "Opening Credits", FilePath: filepath.Join(root, "leaked")})
			for _, name := range []string{"01.m4b", "02.m4b"} {
				path := filepath.Join(root, "leaked", name)
				previewWriteFile(t, path, name)
				require.NoError(t, s.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: path}))
			}
			// Every chapter's tag agrees on the book's title.
			previewTags(t, map[string]metadata.Metadata{"01.m4b": {Title: "Year One"}, "02.m4b": {Title: "Year One"}})
			return previewFixture{
				st: s, def: previewG7(t, s, titleRepairKind, root, nil), roots: []string{root},
				found: previewSays("would_retitle=1"),
			}
		},
		seriesDenumberKind: func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			root := t.TempDir()
			seedDenumberRun(t, s)
			return previewFixture{
				st: s, def: previewG7(t, s, seriesDenumberKind, root, nil), roots: []string{root},
				params: `{"reportPath":"denumber.tsv"}`, liveWritesFiles: true,
				found: func(t *testing.T, run previewRun) {
					var r seriesDenumberResult
					require.NoError(t, json.Unmarshal(run.res, &r))
					require.Equal(t, 3, r.Selected, "%s", run.res)
					require.Len(t, r.ReportRows, 6, "a plan row and a book row per series: %s", run.res)
					require.Equal(t, "denumber.tsv", r.ReportPathIgnored)
					require.Empty(t, r.ReportPath)
					require.NoDirExists(t, filepath.Join(root, ".reports"), "a preview prepared the report directory")
				},
			}
		},
		seriesPhantomRepairKind: func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			root := t.TempDir()
			seedSeriesPhantomFixture(t, s)
			return previewFixture{
				st: s, def: previewG7(t, s, seriesPhantomRepairKind, root, nil), roots: []string{root},
				params: `{"report_path":"phantom.tsv"}`,
				morePreviews: []string{
					`{"mode":"null","report_path":"phantom.tsv"}`,
					`{"mode":"recreate","names":{"777":"Year One"},"report_path":"phantom.tsv"}`,
				},
				liveParams: `{"mode":"null","report_path":"phantom.tsv"}`, liveWritesFiles: true,
				found: func(t *testing.T, run previewRun) {
					var r seriesPhantomRepairResult
					require.NoError(t, json.Unmarshal(run.res, &r))
					require.Equal(t, 2, r.PhantomSeries, "%s", run.res)
					require.Len(t, r.ReportRows, 4, "a row per holder: %s", run.res)
					require.Equal(t, "phantom.tsv", r.ReportPathIgnored)
					require.Empty(t, r.ReportPath)
					require.NoDirExists(t, filepath.Join(root, ".reports"), "a preview prepared the report directory")
				},
			}
		},
		vgPrimaryRepairKind: func(t *testing.T) previewFixture {
			f := &vgRepairFixture{s: newRepairPebble(t), root: t.TempDir(), chapters: map[string]int{}}
			f.seed(t)
			return previewFixture{
				st: f.s, def: previewG7(t, f.s, vgPrimaryRepairKind, f.root, f.probe), roots: []string{f.root},
				liveParams: `{"group_ids":["vg-double"]}`,
				found: func(t *testing.T, run previewRun) {
					var r vgRepairReport
					require.NoError(t, json.Unmarshal(run.res, &r))
					require.Equal(t, 2, r.Candidates, "%s", run.res)
					require.Equal(t, 1, r.ByDecision[versionprimary.DecisionElect], "%s", run.res)
				},
			}
		},
		tagBackfillKind: func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			root := t.TempDir()
			b := previewCreateBook(t, s, &database.Book{ID: "untagged", Title: "Year One", FilePath: filepath.Join(root, "untagged")})
			for _, name := range []string{"01.mp3", "02.mp3"} {
				path := filepath.Join(root, "untagged", name)
				previewWriteFile(t, path, name)
				require.NoError(t, s.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: path}))
			}
			previewTags(t, map[string]metadata.Metadata{
				"01.mp3": tagMeta(1, 2, 0, 0),
				"02.mp3": tagMeta(2, 2, 0, 0),
			})
			return previewFixture{
				st: s, def: previewG7(t, s, tagBackfillKind, root, nil), roots: []string{root},
				found: previewSays("would backfill judged-rows=2"),
			}
		},
		nameIdentifiersBackfillKind: func(t *testing.T) previewFixture {
			s := newRepairPebble(t)
			path := "/lib/Bruce Wayne/Year One/Year One [B0GOTHAM99].m4b"
			b := previewCreateBook(t, s, &database.Book{ID: "named", Title: "Year One", FilePath: path})
			require.NoError(t, s.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: path}))
			return previewFixture{
				st: s, def: previewG7(t, s, nameIdentifiersBackfillKind, t.TempDir(), nil),
				liveParams: `{"book_ids":["named"]}`,
				found: func(t *testing.T, run previewRun) {
					var r nameIdentifiersBackfillResult
					require.NoError(t, json.Unmarshal(run.res, &r))
					require.Equal(t, int64(1), r.WouldWrite, "%s", run.res)
				},
			}
		},
	}
}

// A measured Preview writes nothing, asks for no write, no stand-down and no
// child; the same kind Live on the same fixture is seen to write.
func TestMaintenancePreviews_WriteNothing(t *testing.T) {
	cases := maintenancePreviewCases()
	maps.Copy(cases, maintenanceJobPreviewCases())
	maps.Copy(cases, maintenanceG7PreviewCases())
	kinds := make([]tasks.Kind, 0, len(cases))
	for k := range cases {
		kinds = append(kinds, k)
	}
	slices.Sort(kinds)
	for _, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			f := cases[kind](t)
			require.Equal(t, kind, f.def.Kind())

			var preview previewRun
			w := measurePlanWrites(t, f.st, f.roots, func() { preview = runMaintenancePreviewDef(t, f, tasks.ModePreview) })
			require.False(t, w.any(), "the preview wrote: %s", w)
			require.Empty(t, preview.asked, "the preview asked the run's writer for a write")
			require.Empty(t, preview.standDowns, "the preview asked for a stand-down")
			require.Empty(t, preview.enqueued, "the preview asked to start a run")
			f.found(t, preview)

			// The run's mode is the one switch: a Preview whose params ask for
			// a write is refused, or runs and writes no store key.
			for key, v := range previewWriteSwitches {
				params := previewWithSwitch(t, f.params, key, v)
				var run previewRun
				var err error
				sw := measurePlanWrites(t, f.st, f.roots, func() { run, err = tryMaintenancePreviewDef(t, f, tasks.ModePreview, params) })
				require.False(t, sw.any(), "the preview with %s wrote (run error %v): %s", params, err, sw)
				require.Empty(t, run.asked, "the preview with %s asked for a write", params)
				require.Empty(t, run.standDowns, "the preview with %s asked for a stand-down", params)
				require.Empty(t, run.enqueued, "the preview with %s asked to start a run", params)
			}

			for _, params := range f.morePreviews {
				var run previewRun
				var err error
				mw := measurePlanWrites(t, f.st, f.roots, func() { run, err = tryMaintenancePreviewDef(t, f, tasks.ModePreview, params) })
				require.NoError(t, err, "preview with %s:\n%s", params, run.text)
				require.False(t, mw.any(), "the preview with %s wrote: %s", params, mw)
				require.Empty(t, run.asked, "the preview with %s asked for a write", params)
				require.Empty(t, run.standDowns, "the preview with %s asked for a stand-down", params)
				require.Empty(t, run.enqueued, "the preview with %s asked to start a run", params)
			}

			var live previewRun
			lw := measurePlanWrites(t, f.st, f.roots, func() { live = runMaintenancePreviewDef(t, f, tasks.ModeLive) })
			require.Positive(t, lw.commits, "the live run committed nothing: the measure may be looking at the wrong store\n%s", live.text)
			require.NotEmpty(t, lw.changed, "the live run changed no key\n%s", live.text)
			if f.liveWritesFiles {
				require.NotEmpty(t, lw.files, "the live run wrote no report file\n%s", live.text)
			}
		})
	}
}

// previewedByFixGroups is the books.maintenance.* kinds measured for the fix
// groups' dry runs (internal/fixgroups). "" means the kind declares
// PreviewReads; anything else says why it does not.
var previewedByFixGroups = map[tasks.Kind]string{
	authorConjunctionRepairKind:  "",
	authorStripMergeKind:         "",
	authorIDRepairKind:           "",
	authorPathLinkKind:           "",
	resolveProductionAuthorsKind: "",
	splitJoinedNarratorsKind:     "",
	titleBackfillKind:            "",
	titleRepairKind:              "",
	vgPrimaryRepairKind:          "",
	tagBackfillKind:              "",
	nameIdentifiersBackfillKind:  "",

	previewJobKind("cleanup-series"):            "",
	previewJobKind("fix-author-narrator-swap"):  "",
	previewJobKind("fix-read-by-narrator"):      "",
	previewJobKind("fix-version-groups"):        "",
	previewJobKind("normalize-primary-flags"):   "",
	previewJobKind("recompute-book-aggregates"): "",
	previewJobKind("repoint-version-primary"):   "",

	seriesDenumberKind:                  "",
	seriesPhantomRepairKind:             "",
	previewJobKind("tombstone-cleanup"): "it refuses a preview: it only runs live",
}

// The list above, the definitions and the measured cases agree: a kind listed
// as opted in declares PreviewReads and has a case that measures no write; one
// listed with a reason does not declare it.
func TestMaintenancePreviews_OptInsAreTheMeasuredKinds(t *testing.T) {
	p := &Plugin{}
	defs, err := jobs.Kinds(jobs.KindDeps{}, nil)
	require.NoError(t, err)
	defs = append(defs, p.t6g1Kinds(t6g1Deps{}, nil)...)
	defs = append(defs, p.t6g3Kinds(t6g3Deps{}, nil)...)
	defs = append(defs, p.t6g5Kinds(t6g5Deps{}, nil)...)
	defs = append(defs, p.t6g7Kinds(t6g7Deps{}, nil)...)

	cases := maintenancePreviewCases()
	maps.Copy(cases, maintenanceJobPreviewCases())
	maps.Copy(cases, maintenanceG7PreviewCases())
	for kind := range cases {
		require.Contains(t, previewedByFixGroups, kind, "a case for a kind the list does not name")
	}
	for kind, why := range previewedByFixGroups {
		d := t6g1ByKind(t, defs, kind)
		require.Equal(t, why == "", tasks.CommonOf(d).Effects.IsPreviewReads(),
			"%s: PreviewReads on the definition and the list disagree (%q)", kind, why)
		if why == "" {
			require.Contains(t, cases, kind, "%s is opted in with no measured case", kind)
		}
	}

	// tombstone-cleanup has no dry run to measure.
	_, task := t6g1Runner(t, t6g1ByKind(t, defs, previewJobKind("tombstone-cleanup")))
	h := &t6g1Host{FakeRun: taskstest.NewFakeRun(context.Background(), previewJobKind("tombstone-cleanup")), mode: tasks.ModePreview, w: &previewGateWriter{mode: tasks.ModePreview}}
	_, err = task.Run(tasks.NewRC(h), json.RawMessage(nil))
	require.ErrorContains(t, err, "preview not supported")
}

// file: internal/plugins/maintenance/partial_copies_fixer_test.go
// version: 1.0.0
// guid: 7b3d9e15-2c46-4a80-9f1e-d5a08c3b6e72
// last-edited: 2026-12-03

package maintenance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/deluge"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// pcFakeTorrents answers the fixer's one Deluge read from a fixed list, the
// way the real client does: a hash it does not know is simply absent.
type pcFakeTorrents struct {
	details []deluge.TorrentDetail
	err     error
	calls   atomic.Int32
	// hang makes the read wait for its context, as a stuck Deluge does.
	hang bool
}

func (r *pcFakeTorrents) ListTorrentDetailsContext(ctx context.Context, hashes []string) ([]deluge.TorrentDetail, error) {
	r.calls.Add(1)
	if r.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if r.err != nil {
		return nil, r.err
	}
	want := map[string]bool{}
	for _, h := range hashes {
		want[h] = true
	}
	var out []deluge.TorrentDetail
	for _, d := range r.details {
		if want[d.Hash] {
			out = append(out, d)
		}
	}
	return out, nil
}

// pcScenario describes one Batman copy, the torrent it was made from and what
// is on disk.
type pcScenario struct {
	// expected is the size Deluge reports for the torrent's one file.
	expected int64
	// copyData is the organized copy's content; srcData the finished file at
	// the torrent's path (nil = not on disk).
	copyData, srcData []byte
	// torrent state.
	finished  bool
	progress  float64 // percent, 0-100
	fileProg  float64 // fraction; negative = Deluge reports no per-file progress
	completed time.Duration
	// noCompleted: Deluge has no completion time.
	noCompleted bool
	// unknown: Deluge does not return the torrent at all.
	unknown bool
	// hash overrides the stored torrent hash (a malformed one).
	hash string
	// onSourceOnly: the copy's own row has no torrent hash, only the source's.
	onSourceOnly bool
	// noJournal: no organize record, so the source is found by the group alone.
	noJournal bool
	// noMatch: no file of the torrent can be told to be the copy's.
	noMatch bool
	// series names the copy's series ("" = none).
	series string
	// origHash makes both rows carry the same sampled original hash.
	origHash bool
}

// pcLibrary is the fixture: every scenario is one source + one copy in a
// group of its own, a torrent in the fake Deluge and files in a temp dir.
type pcLibrary struct {
	t       *testing.T
	st      *database.PebbleStore
	dir     string
	torrent *pcFakeTorrents
	copies  map[string]string
	n       int
}

func newPCLibrary(t *testing.T) *pcLibrary {
	t.Helper()
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return &pcLibrary{t: t, st: st, dir: t.TempDir(), torrent: &pcFakeTorrents{}, copies: map[string]string{}}
}

func pcFill(n int64) []byte { return bytes.Repeat([]byte{7}, int(n)) }

func (l *pcLibrary) add(key, title string, s pcScenario) string {
	t := l.t
	t.Helper()
	l.n++
	group := fmt.Sprintf("g-pc-%d", l.n)
	strp := func(v string) *string { return &v }
	mk := func(path, state string, mut func(*database.Book)) *database.Book {
		b, err := l.st.CreateBook(&database.Book{Title: title, FilePath: path, Format: "mp3"})
		require.NoError(t, err)
		_, err = l.st.ModifyBook(b.ID, func(x *database.Book) error {
			x.LibraryState = strp(state)
			x.VersionGroupID = strp(group)
			if mut != nil {
				mut(x)
			}
			return nil
		})
		require.NoError(t, err)
		time.Sleep(2 * time.Millisecond)
		return b
	}

	hash := fmt.Sprintf("%040x", l.n)
	save := filepath.Join(l.dir, fmt.Sprintf("dl%d", l.n))
	name := "01.mp3"
	torrentPath := filepath.Join(save, name)
	require.NoError(t, os.MkdirAll(save, 0o755))
	if s.srcData != nil {
		require.NoError(t, os.WriteFile(torrentPath, s.srcData, 0o644))
	}
	copyPath := filepath.Join(l.dir, fmt.Sprintf("lib%d", l.n)+".mp3")
	require.NoError(t, os.WriteFile(copyPath, s.copyData, 0o644))

	src := mk(torrentPath, "organized_source", nil)
	cp := mk(copyPath, "organized", func(x *database.Book) {
		if s.series != "" {
			sr, err := l.st.CreateSeries(s.series, nil)
			require.NoError(t, err)
			x.SeriesID = &sr.ID
		}
	})
	if !s.noJournal {
		require.NoError(t, l.st.CreateOperationChange(&database.OperationChange{
			ID: "chg-" + cp.ID, OperationID: "op-organize", BookID: cp.ID, ChangeType: "book_create",
			FieldName: "organized_version", NewValue: "version_of:" + src.ID + " path:/srv/library/x"}))
	}

	storedHash := hash
	if s.hash != "" {
		storedHash = s.hash
	}
	origPath, srcFilePath, fileName := torrentPath, torrentPath, name
	if s.noMatch {
		origPath, srcFilePath, fileName = "/nowhere/x.mp3", "/nowhere/y.mp3", "zzz.mp3"
	}
	origHash, kind := "", ""
	if s.origHash {
		origHash, kind = "orig-hash", database.FileHashKindSampled
	}
	srcRow := &database.BookFile{BookID: src.ID, FilePath: srcFilePath, OriginalFilename: fileName, FileSize: s.expected,
		DelugeHash: storedHash, OriginalFileHash: origHash, OriginalFileHashKind: kind}
	cpRow := &database.BookFile{BookID: cp.ID, FilePath: copyPath, OriginalFilename: fileName, FileSize: int64(len(s.copyData)),
		DelugeHash: storedHash, DelugeOriginalPath: origPath, OriginalFileHash: origHash, OriginalFileHashKind: kind}
	if s.onSourceOnly {
		cpRow.DelugeHash, cpRow.DelugeOriginalPath = "", ""
	}
	require.NoError(t, l.st.CreateBookFile(srcRow))
	require.NoError(t, l.st.CreateBookFile(cpRow))

	if !s.unknown && s.hash == "" {
		created, err := l.st.GetBookByID(cp.ID)
		require.NoError(t, err)
		require.NotNil(t, created.CreatedAt)
		d := deluge.TorrentDetail{
			TorrentStatus: deluge.TorrentStatus{Hash: hash, SavePath: save, Progress: s.progress, State: "Seeding"},
			IsFinished:    s.finished,
			Files:         []deluge.TorrentFile{{Index: 0, Path: name, Size: s.expected}},
		}
		if s.fileProg >= 0 {
			d.FileProgress = []float64{s.fileProg}
		}
		if !s.noCompleted {
			d.CompletedTime = float64(created.CreatedAt.Add(s.completed).UnixNano()) / 1e9
		}
		l.torrent.details = append(l.torrent.details, d)
	}
	l.copies[key] = cp.ID
	return cp.ID
}

func (l *pcLibrary) fixer(rd pcTorrentReader) *partialCopiesFixer {
	f := newPartialCopiesFixer(&Plugin{deps: fakeDeps{store: l.st}})
	f.torrents = func() pcTorrentReader { return rd }
	f.hash = func(string) (string, error) { return "changed-hash", nil }
	return f
}

func (l *pcLibrary) plan(ctx context.Context, f *partialCopiesFixer) (*repairs.PlanResult, map[string]repairs.Row) {
	l.t.Helper()
	series, err := l.st.GetAllSeries()
	require.NoError(l.t, err)
	res, err := repairs.RunPlan(ctx, f, nil, repairs.PlanDeps{Guard: l.st, Series: repairs.SeriesNamesFrom(series)}, &fakeReporter{})
	require.NoError(l.t, err)
	byID := map[string]repairs.Row{}
	for _, r := range res.Rows {
		byID[r.RowID] = r
	}
	return res, byID
}

// pcKitchenSink is one library with every verdict of the fixer in it.
func pcKitchenSink(t *testing.T) *pcLibrary {
	l := newPCLibrary(t)
	const full = 4096
	short := pcFill(1024)
	whole := pcFill(full)
	hour := time.Hour

	// Torrent finished after the copy was made; the copy is short; the finished
	// file is complete on disk: a re-copy.
	l.add("recopy", "Batman: Year One", pcScenario{expected: full, copyData: short, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: hour})
	// The torrent is still downloading and the copy is short: hold.
	l.add("holdProven", "Batman: The Long Halloween", pcScenario{expected: full, copyData: short, srcData: pcFill(2000), progress: 40, fileProg: 0.4})
	// Still downloading; the copy has the full size and no empty stretch, so
	// nothing proves it short, but it was copied from an unfinished file: hold.
	l.add("holdSuspected", "Batman: Hush", pcScenario{expected: full, copyData: whole, srcData: pcFill(2000), progress: 40, fileProg: 0.4})
	// Torrent finished BEFORE the copy; the copy is short (tag writes change
	// sizes): not partial on size alone.
	l.add("sizeOnly", "Batman: Dark Victory", pcScenario{expected: full, copyData: short, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: -hour})
	// Finished before the copy and the same size: clean, so no row.
	l.add("clean", "Batman: The Killing Joke", pcScenario{expected: full, copyData: whole, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: -hour})
	// Deluge no longer knows the torrent.
	l.add("gone", "Batman: Arkham Asylum", pcScenario{expected: full, copyData: short, srcData: whole, unknown: true})
	// The copy predates the torrent's finish but its bytes cannot be shown wrong
	// (the full size, no empty stretch): one leg alone.
	l.add("timeOnly", "Batman: Knightfall", pcScenario{expected: full, copyData: whole, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: hour})
	// Finished, partial, but the complete file is not on disk: not safe to re-copy.
	l.add("srcMissing", "Batman: The Cult", pcScenario{expected: full, copyData: short, finished: true, progress: 100, fileProg: 1, completed: hour})
	// A preallocated file: the full size, a 1 MiB run of zeros.
	l.add("zeroRun", "Batman: Gothic", pcScenario{expected: 1 << 20, copyData: make([]byte, 1<<20), srcData: pcFill(1 << 20), finished: true, progress: 100, fileProg: 1, completed: hour})
	// The source file changed after the copy: same recorded original hash, a
	// different hash now.
	l.add("lineage", "Batman: Venom", pcScenario{expected: full, copyData: whole, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: hour, origHash: true})
	// The torrent hash is stored on the source's row only.
	l.add("onSource", "Batman: The Court of Owls", pcScenario{expected: full, copyData: short, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: hour, onSourceOnly: true})
	// A malformed hash.
	l.add("badHash", "Batman: Earth One", pcScenario{expected: full, copyData: short, srcData: whole, hash: "not-a-hash"})
	// No per-file progress: the torrent's own state decides.
	l.add("noFileProgress", "Batman: Year Two", pcScenario{expected: full, copyData: short, srcData: pcFill(2000), progress: 40, fileProg: -1})
	// No file of the torrent can be told to be the copy's.
	l.add("noMatch", "Batman: Zero Year", pcScenario{expected: full, copyData: short, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: hour, noMatch: true})
	// Source known only by the group.
	l.add("groupFallback", "Batman: Noel", pcScenario{expected: full, copyData: short, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: hour, noJournal: true})
	// A Battlestar Galactica copy is the owner's.
	l.add("bsg", "Batman: Death of the Family", pcScenario{expected: full, copyData: short, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: hour, series: "Battlestar Galactica"})
	// Deluge has no completion time: the time leg cannot hold on a date, and the
	// torrent is finished.
	l.add("noCompletion", "Batman: Endgame", pcScenario{expected: full, copyData: short, srcData: whole, finished: true, progress: 100, fileProg: 1, noCompleted: true})
	return l
}

func TestPartialCopies_PlanVerdicts(t *testing.T) {
	l := pcKitchenSink(t)
	f := l.fixer(l.torrent)
	res, rows := l.plan(context.Background(), f)
	require.Equal(t, int32(1), l.torrent.calls.Load(), "one Deluge read per plan")

	type want struct {
		class   string
		skipped string
	}
	cases := map[string]want{
		"recopy":         {pcClassRecopy, ""},
		"holdProven":     {pcClassHold, ""},
		"holdSuspected":  {pcClassHold, ""},
		"sizeOnly":       {pcClassUnproven, pcClassUnproven},
		"gone":           {pcClassGone, pcClassGone},
		"timeOnly":       {pcClassUnproven, pcClassUnproven},
		"srcMissing":     {pcClassSourceUnverified, pcClassSourceUnverified},
		"zeroRun":        {pcClassRecopy, ""},
		"lineage":        {pcClassRecopy, ""},
		"onSource":       {pcClassRecopy, ""},
		"badHash":        {pcClassBadHash, pcClassBadHash},
		"noFileProgress": {pcClassHold, ""},
		"noMatch":        {pcClassUnproven, pcClassUnproven},
		"groupFallback":  {pcClassRecopy, pcSkipSourceLink},
		"bsg":            {pcClassRecopy, aaSkipManualBSG},
		"noCompletion":   {pcClassUnproven, pcClassUnproven},
	}
	for key, w := range cases {
		r, ok := rows[l.copies[key]]
		require.True(t, ok, "%s: no row", key)
		assert.Equal(t, w.class, r.Class, "%s: class (%s)", key, r.Reason)
		assert.Equal(t, w.skipped, r.Skipped, "%s: skipped (%s)", key, r.SkipReason)
		assert.NotEmpty(t, r.Evidence, "%s: evidence", key)
		assert.NotEmpty(t, r.Fingerprint, "%s: fingerprint", key)
	}
	_, ok := rows[l.copies["clean"]]
	assert.False(t, ok, "a complete copy of a finished torrent is not a row")
	assert.Len(t, res.Rows, len(cases))

	// The group-fallback row carries its flag; the hold names the source to
	// hand back to.
	assert.Contains(t, rows[l.copies["groupFallback"]].Flags, pcFlagGroupFallback)
	assert.NotEmpty(t, rows[l.copies["holdProven"]].Proposed["primary_version"])
	// The torrent finished and the copy is partial, the owner's gate: review.
	assert.Equal(t, repairs.RiskReview, rows[l.copies["recopy"]].Risk)
}

// A copy found only through its source's row is a row of the copy.
func TestPartialCopies_NothingIsWritten(t *testing.T) {
	l := pcKitchenSink(t)
	before, err := l.st.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	filesBefore, err := l.st.GetAllBookFilesCoreComplete()
	require.NoError(t, err)

	f := l.fixer(l.torrent)
	l.plan(context.Background(), f)

	after, err := l.st.GetAllBooksCore(0, 0)
	require.NoError(t, err)
	filesAfter, err := l.st.GetAllBookFilesCoreComplete()
	require.NoError(t, err)
	assert.Equal(t, before, after)
	assert.Equal(t, filesBefore, filesAfter)
}

func TestPartialCopies_PlanOnlyAndApplyRefuses(t *testing.T) {
	l := newPCLibrary(t)
	f := l.fixer(l.torrent)
	assert.True(t, repairs.IsPlanOnly(f))
	assert.True(t, f.NoScanStandDown())
	err := f.Apply(context.Background(), nil, repairs.Row{RowID: "r1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "plan-only")
	assert.Equal(t, partialCopiesFixerID, f.ID())
}

// Deluge down means nothing is judged: every linked copy is listed held, none
// is called partial and none is applicable.
func TestPartialCopies_FailsClosedWhenDelugeIsDown(t *testing.T) {
	cases := map[string]struct {
		rd      pcTorrentReader
		timeout time.Duration
	}{
		"read error":     {rd: &pcFakeTorrents{err: errors.New("connection refused")}},
		"not configured": {rd: nil},
		"timed out":      {rd: &pcFakeTorrents{hang: true}, timeout: 80 * time.Millisecond},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			l := pcKitchenSink(t)
			f := l.fixer(c.rd)
			f.delugeTimeout = c.timeout
			_, rows := l.plan(context.Background(), f)

			// The copies that are linked to a torrent at all are all listed, held.
			require.NotEmpty(t, rows)
			for id, r := range rows {
				assert.Equal(t, pcClassUnreachable, r.Class, "%s", id)
				assert.Equal(t, pcClassUnreachable, r.Skipped, "%s", id)
				assert.False(t, r.Applicable(), "%s", id)
			}
			// Every verdict that needs Deluge is absent, the clean copy included:
			// it is not judged either, so it is listed too.
			_, ok := rows[l.copies["clean"]]
			assert.True(t, ok, "a copy that cannot be judged is listed, never assumed clean")
		})
	}
}

// A Deluge that is up but answers with no torrents at all is not "down": the
// rows are torrent_gone, never assumed complete.
func TestPartialCopies_EmptyAnswerIsGoneNotComplete(t *testing.T) {
	l := pcKitchenSink(t)
	rd := &pcFakeTorrents{}
	f := l.fixer(rd)
	_, rows := l.plan(context.Background(), f)
	for id, r := range rows {
		if r.Class == pcClassBadHash {
			continue
		}
		assert.Equal(t, pcClassGone, r.Class, "%s", id)
		assert.False(t, r.Applicable(), "%s", id)
	}
}

// The plan's rows do not change between runs, and a re-plan of one row reaches
// the verdict the plan did.
func TestPartialCopies_FingerprintStableAndReplanAgrees(t *testing.T) {
	l := pcKitchenSink(t)
	f := l.fixer(l.torrent)
	_, first := l.plan(context.Background(), f)
	_, second := l.plan(context.Background(), f)
	require.Equal(t, len(first), len(second))
	for id, r := range first {
		assert.Equal(t, r.Fingerprint, second[id].Fingerprint, "%s", id)
	}
	for key, id := range l.copies {
		planned, ok := first[id]
		re, err := f.Replan(context.Background(), nil, repairs.Row{RowID: id}, &fakeReporter{})
		require.NoError(t, err, key)
		if !ok {
			assert.Equal(t, pcSkipNotPartial, re.Skipped, "%s: a clean copy re-plans as not partial", key)
			continue
		}
		assert.Equal(t, planned.Class, re.Class, "%s", key)
		assert.Equal(t, planned.Skipped, re.Skipped, "%s", key)
		assert.Equal(t, planned.Fingerprint, re.Fingerprint, "%s", key)
	}
	// A re-plan that cannot reach Deluge holds the row.
	down := l.fixer(&pcFakeTorrents{err: errors.New("down")})
	re, err := down.Replan(context.Background(), nil, repairs.Row{RowID: l.copies["recopy"]}, &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, pcClassUnreachable, re.Skipped)
	assert.False(t, re.Applicable())
}

func TestPartialCopies_ReplanOfGoneOrRetiredBook(t *testing.T) {
	l := pcKitchenSink(t)
	f := l.fixer(l.torrent)
	re, err := f.Replan(context.Background(), nil, repairs.Row{RowID: "missing-book"}, &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, pcSkipGone, re.Skipped)
	assert.False(t, re.Applicable())

	id := l.copies["recopy"]
	_, err = l.st.ModifyBook(id, func(b *database.Book) error {
		yes := true
		b.MarkedForDeletion = &yes
		return nil
	})
	require.NoError(t, err)
	re, err = f.Replan(context.Background(), nil, repairs.Row{RowID: id}, &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, pcSkipRetired, re.Skipped)
}

// The per-copy evidence runs on a pool: two copies are inside the evidence
// reads at once, no more than the pool's size are, and every row is decided
// exactly once. Run under -race this also covers the Label closure reading the
// progress counter while the workers write it.
func TestPartialCopies_PlanRunsOnAPool(t *testing.T) {
	l := newPCLibrary(t)
	const copies = 24
	full := pcFill(4096)
	for i := 0; i < copies; i++ {
		l.add(fmt.Sprintf("c%d", i), fmt.Sprintf("Batman: Issue %d", i), pcScenario{expected: 4096, copyData: pcFill(1024), srcData: full,
			finished: true, progress: 100, fileProg: 1, completed: time.Hour})
	}
	f := l.fixer(l.torrent)

	var inflight, peak atomic.Int32
	var mu sync.Mutex
	pair := make(chan struct{})
	var once sync.Once
	var seen = map[string]int{}
	f.stat = func(path string) (int64, error) {
		n := inflight.Add(1)
		defer inflight.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		if n >= 2 {
			once.Do(func() { close(pair) })
		}
		// Hold until a second worker is inside, so a sequential run cannot pass.
		select {
		case <-pair:
		case <-time.After(5 * time.Second):
		}
		mu.Lock()
		seen[path]++
		mu.Unlock()
		return pcStatSize(path)
	}

	res, rows := l.plan(context.Background(), f)
	select {
	case <-pair:
	default:
		t.Fatal("no two copies were ever in the evidence read together: the plan ran sequentially")
	}
	assert.LessOrEqual(t, int(peak.Load()), partialCopiesWorkers*2, "the pool is bounded (each worker holds at most a copy's stat and its source's)")
	require.Len(t, res.Rows, copies)
	for key, id := range l.copies {
		assert.Equal(t, pcClassRecopy, rows[id].Class, key)
	}
	assert.Equal(t, int32(1), l.torrent.calls.Load())
}

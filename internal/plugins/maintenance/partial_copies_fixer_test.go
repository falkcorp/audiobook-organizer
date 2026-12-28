// file: internal/plugins/maintenance/partial_copies_fixer_test.go
// guid: 7b3d9e15-2c46-4a80-9f1e-d5a08c3b6e72

package maintenance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/deluge"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/repairrun"
)

// pcFakeTorrents answers the fixer's Deluge reads from a fixed list, the way
// the real client does: a hash it does not know is simply absent.
type pcFakeTorrents struct {
	details []deluge.TorrentDetail
	// incomplete is Deluge's download_location.
	incomplete string
	// err fails every detail read; listErr and rootsErr fail the listing and the
	// settings read.
	err, listErr, rootsErr error
	// failHash fails the one detail chunk that asks for this hash.
	failHash                           string
	listCalls, rootsCalls, detailCalls atomic.Int32
	// hang makes a detail read wait for its context, as a stuck Deluge does.
	hang bool
	// wrapHang makes the hung read return its context's error worded with %v, so
	// errors.Is cannot see through it (a client that does not wrap with %w).
	wrapHang bool
	// listFailOnce fails the first listing read only.
	listFailOnce atomic.Bool
	mu           sync.Mutex
	// chunks records the hashes of each detail read.
	chunks [][]string
}

func (r *pcFakeTorrents) ListTorrentsContext(context.Context) (map[string]deluge.TorrentStatus, error) {
	r.listCalls.Add(1)
	if r.listFailOnce.CompareAndSwap(true, false) {
		return nil, errors.New("connection reset")
	}
	if r.listErr != nil {
		return nil, r.listErr
	}
	out := map[string]deluge.TorrentStatus{}
	for _, d := range r.details {
		out[d.Hash] = d.TorrentStatus
	}
	return out, nil
}

func (r *pcFakeTorrents) DownloadLocationsContext(context.Context) (deluge.DownloadLocations, error) {
	r.rootsCalls.Add(1)
	if r.rootsErr != nil {
		return deluge.DownloadLocations{}, r.rootsErr
	}
	return deluge.DownloadLocations{Incomplete: r.incomplete}, nil
}

func (r *pcFakeTorrents) ListTorrentDetailsContext(ctx context.Context, hashes []string) ([]deluge.TorrentDetail, error) {
	r.detailCalls.Add(1)
	r.mu.Lock()
	r.chunks = append(r.chunks, slices.Clone(hashes))
	r.mu.Unlock()
	if r.hang {
		<-ctx.Done()
		if r.wrapHang {
			return nil, fmt.Errorf("deluge: read failed: %v", ctx.Err())
		}
		return nil, ctx.Err()
	}
	if r.err != nil {
		return nil, r.err
	}
	want := map[string]bool{}
	for _, h := range hashes {
		want[h] = true
	}
	if r.failHash != "" && want[r.failHash] {
		return nil, errors.New("connection reset")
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
	// expected is the size Deluge reports for the torrent's file.
	expected int64
	// copyData is the organized copy's content; srcData the finished file at
	// the torrent's path (nil = not on disk).
	copyData, srcData []byte
	// torrent state.
	finished  bool
	progress  float64 // percent, 0-100
	fileProg  float64 // fraction; negative = Deluge reports no per-file progress
	completed time.Duration
	// noCompleted: Deluge has no completion time. (A scenario that is not
	// finished and has no completed offset has none either.)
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
	// hashStays makes the source file hash to that recorded original hash now
	// (the default answer is a different hash: the source changed).
	hashStays bool

	// state is Deluge's state of the torrent ("" = Seeding).
	state string
	// noCopyFile: the copy's file is not on disk.
	noCopyFile bool
	// copyMissing: the copy's file row is marked missing.
	copyMissing bool
	// copySec and srcSec are the measured lengths recorded on the copy's and the
	// source's file rows (0 = not measured).
	copySec, srcSec int
	// area: no row names a torrent and no torrent exists, but the source's file
	// and import folder are under Deluge's download folder.
	area bool
	// areaPath is area with no import folder recorded: only the file path says.
	areaPath bool
	// pathOnly: no row names a torrent, but the source's file is the content
	// path of a torrent Deluge lists.
	pathOnly bool
	// pack: the torrent is a two-book pack; this book's file is BookA/01.mp3 (at
	// fileProg, priority 1) and the other book's BookB/01.mp3 is deselected
	// (priority 0, unstarted).
	pack bool
	// track2 makes the book two files in a "Book" folder of the torrent: "both"
	// (the source has both rows), "torrentOnly" (the source has one row, the
	// torrent wants the second file) or "deselected" (as torrentOnly, the second
	// file at priority 0). The copy always has the first file only.
	track2 string
	// foldIn adds a second copy row for the same track: "missingTwin" (marked
	// missing) or "twoDownloads" (live, of another torrent).
	foldIn string
	// pieceLength is the torrent's piece size (0 = not reported).
	pieceLength int64
	// fileSizeNote: leave the source row's size alone (no effect on verdicts).
}

// pcLibrary is the fixture: every scenario is one source + one copy in a
// group of its own, a torrent in the fake Deluge and files in a temp dir.
type pcLibrary struct {
	t       *testing.T
	st      *database.PebbleStore
	dir     string
	torrent *pcFakeTorrents
	copies  map[string]string
	sources map[string]string
	// hashes is the hash the fixer's hash fake answers for a path ("changed-hash"
	// for any path not here).
	hashes map[string]string
	n      int
}

func newPCLibrary(t *testing.T) *pcLibrary {
	t.Helper()
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	dir := t.TempDir()
	return &pcLibrary{t: t, st: st, dir: dir, torrent: &pcFakeTorrents{incomplete: filepath.Join(dir, "bt", "incomplete")},
		copies: map[string]string{}, sources: map[string]string{}, hashes: map[string]string{}}
}

func pcFill(n int64) []byte { return bytes.Repeat([]byte{7}, int(n)) }

func (l *pcLibrary) hashOf(n int) string { return fmt.Sprintf("%040x", n) }

func (l *pcLibrary) add(key, title string, s pcScenario) string {
	t := l.t
	t.Helper()
	l.n++
	group := fmt.Sprintf("g-pc-%d", l.n)
	strp := func(v string) *string { return &v }
	downloads := filepath.Join(l.dir, "bt", "complete")
	if s.area || s.areaPath {
		downloads = l.torrent.incomplete
	}
	importRoot := ""
	if s.area {
		importRoot = l.torrent.incomplete
	}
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

	hash := l.hashOf(l.n)
	save := filepath.Join(downloads, fmt.Sprintf("dl%d", l.n))
	name := "01.mp3"
	dirRel := ""
	switch {
	case s.pack:
		dirRel = "BookA"
	case s.track2 != "":
		dirRel = "Book"
	}
	relName := filepath.ToSlash(filepath.Join(dirRel, name))
	torrentPath := filepath.Join(save, dirRel, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(torrentPath), 0o755))
	if s.srcData != nil {
		require.NoError(t, os.WriteFile(torrentPath, s.srcData, 0o644))
	}
	copyPath := filepath.Join(l.dir, fmt.Sprintf("lib%d", l.n)+".mp3")
	if !s.noCopyFile {
		require.NoError(t, os.WriteFile(copyPath, s.copyData, 0o644))
	}
	torrentPath2 := filepath.Join(save, dirRel, "02.mp3")
	if s.track2 != "" && s.srcData != nil {
		require.NoError(t, os.WriteFile(torrentPath2, s.srcData, 0o644))
	}

	src := mk(torrentPath, "organized_source", func(x *database.Book) {
		if importRoot != "" {
			x.SourceImportPath = strp(importRoot)
		}
	})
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
	if s.area || s.areaPath || s.pathOnly {
		storedHash = ""
	}
	origPath, srcFilePath, fileName := torrentPath, torrentPath, name
	if s.noMatch {
		origPath, srcFilePath, fileName = "/nowhere/x.mp3", "/nowhere/y.mp3", "zzz.mp3"
	}
	if s.pathOnly || s.area || s.areaPath {
		origPath = ""
	}
	origHash, kind := "", ""
	if s.origHash {
		origHash, kind = "orig-hash", database.FileHashKindSampled
	}
	if s.hashStays {
		l.hashes[srcFilePath] = "orig-hash"
	}
	srcRow := &database.BookFile{BookID: src.ID, FilePath: srcFilePath, OriginalFilename: fileName, FileSize: s.expected,
		DelugeHash: storedHash, OriginalFileHash: origHash, OriginalFileHashKind: kind}
	cpRow := &database.BookFile{BookID: cp.ID, FilePath: copyPath, OriginalFilename: fileName, FileSize: int64(len(s.copyData)),
		DelugeHash: storedHash, DelugeOriginalPath: origPath, OriginalFileHash: origHash, OriginalFileHashKind: kind,
		Missing: s.copyMissing}
	if s.onSourceOnly {
		cpRow.DelugeHash, cpRow.DelugeOriginalPath = "", ""
	}
	if s.srcSec > 0 {
		require.NoError(t, srcRow.SetMeasuredDuration(s.srcSec))
	}
	if s.copySec > 0 {
		require.NoError(t, cpRow.SetMeasuredDuration(s.copySec))
	}
	require.NoError(t, l.st.CreateBookFile(srcRow))
	require.NoError(t, l.st.CreateBookFile(cpRow))
	if s.track2 == "both" {
		require.NoError(t, l.st.CreateBookFile(&database.BookFile{BookID: src.ID, FilePath: torrentPath2, OriginalFilename: "02.mp3",
			FileSize: s.expected, DelugeHash: storedHash}))
	}
	switch s.foldIn {
	case "missingTwin":
		require.NoError(t, l.st.CreateBookFile(&database.BookFile{BookID: cp.ID, FilePath: filepath.Join(l.dir, fmt.Sprintf("gone%d.mp3", l.n)),
			OriginalFilename: fileName, DelugeHash: storedHash, Missing: true}))
	case "twoDownloads":
		other := fmt.Sprintf("%040x", 9000+l.n)
		second := filepath.Join(l.dir, fmt.Sprintf("lib%db.mp3", l.n))
		require.NoError(t, os.WriteFile(second, s.copyData, 0o644))
		require.NoError(t, l.st.CreateBookFile(&database.BookFile{BookID: cp.ID, FilePath: second, OriginalFilename: fileName,
			DelugeHash: other, DelugeOriginalPath: "/other/download/" + name}))
	}

	if !s.unknown && s.hash == "" {
		created, err := l.st.GetBookByID(cp.ID)
		require.NoError(t, err)
		require.NotNil(t, created.CreatedAt)
		state := s.state
		if state == "" {
			state = "Seeding"
		}
		d := deluge.TorrentDetail{
			TorrentStatus: deluge.TorrentStatus{Hash: hash, SavePath: save, Progress: s.progress, State: state},
			IsFinished:    s.finished,
			Files:         []deluge.TorrentFile{{Index: 0, Path: relName, Size: s.expected}},
			PieceLength:   s.pieceLength,
		}
		if s.pathOnly {
			d.Name = relName
		}
		if s.fileProg >= 0 {
			d.FileProgress = []float64{s.fileProg}
		}
		switch {
		case s.pack:
			d.Files = append(d.Files, deluge.TorrentFile{Index: 1, Path: "BookB/01.mp3", Size: s.expected})
			d.FileProgress = []float64{s.fileProg, 0}
			d.FilePriorities = []int{1, 0}
		case s.track2 != "":
			d.Files = append(d.Files, deluge.TorrentFile{Index: 1, Path: "Book/02.mp3", Size: s.expected})
			if s.fileProg >= 0 {
				d.FileProgress = []float64{s.fileProg, s.fileProg}
			}
			d.FilePriorities = []int{1, 1}
			if s.track2 == "deselected" {
				d.FilePriorities = []int{1, 0}
			}
		}
		// A torrent that never finished has no completion time (Deluge reports 0);
		// one that finished and then regressed is the scenario with a (negative)
		// offset and finished false.
		if !s.noCompleted && (s.finished || s.completed != 0) {
			d.CompletedTime = float64(created.CreatedAt.Add(s.completed).UnixNano()) / 1e9
		}
		l.torrent.details = append(l.torrent.details, d)
	}
	l.copies[key] = cp.ID
	l.sources[key] = src.ID
	return cp.ID
}

func (l *pcLibrary) fixer(rd pcTorrentReader) *partialCopiesFixer {
	f := newPartialCopiesFixer(&Plugin{deps: fakeDeps{store: l.st}})
	f.torrents = func() pcTorrentReader { return rd }
	f.hash = func(p string) (string, error) {
		if h, ok := l.hashes[p]; ok {
			return h, nil
		}
		return "changed-hash", nil
	}
	return f
}

func (l *pcLibrary) plan(ctx context.Context, f *partialCopiesFixer) (*repairs.PlanResult, map[string]repairs.Row) {
	l.t.Helper()
	series, err := l.st.GetAllSeries()
	require.NoError(l.t, err)
	res, err := repairrun.Plan(ctx, f, nil, repairrun.Deps{Guard: l.st, Series: repairs.SeriesNamesFrom(series)})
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
	// nothing proves it short. It was copied from an unfinished file, which is
	// the time leg alone: held, never offered to an apply.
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
	// Deluge has no completion time: the copy cannot be dated against it, so it
	// is unknown, not clean and not partial.
	l.add("noCompletion", "Batman: Endgame", pcScenario{expected: full, copyData: short, srcData: whole, finished: true, progress: 100, fileProg: 1, noCompleted: true})
	return l
}

func TestPartialCopies_PlanVerdicts(t *testing.T) {
	l := pcKitchenSink(t)
	f := l.fixer(l.torrent)
	res, rows := l.plan(context.Background(), f)
	assert.Equal(t, int32(1), l.torrent.listCalls.Load(), "one listing read per plan")
	assert.Equal(t, int32(1), l.torrent.rootsCalls.Load(), "one settings read per plan")
	assert.Equal(t, int32(1), l.torrent.detailCalls.Load(), "16 torrents are one detail chunk")

	type want struct {
		class   string
		skipped string
	}
	cases := map[string]want{
		"recopy":         {pcClassRecopy, ""},
		"holdProven":     {pcClassHold, ""},
		"holdSuspected":  {pcClassUnproven, pcClassUnproven},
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
		"noCompletion":   {pcClassUnverifiable, pcClassUnverifiable},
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
	// Only a PROVEN copy is ever offered to a hold: a copy that merely came from
	// an unfinished file is held, with no proposal.
	assert.Empty(t, rows[l.copies["holdSuspected"]].Proposed)
}

// A copy made from an unfinished file whose bytes look right is the time leg
// alone: held, whatever the torrent's progress.
func TestPartialCopies_SuspectedIsHeldNotApplicable(t *testing.T) {
	l := newPCLibrary(t)
	id := l.add("suspected", "Batman: Hush", pcScenario{expected: 4096, copyData: pcFill(4096), srcData: pcFill(2000), progress: 40, fileProg: 0.4})
	_, rows := l.plan(context.Background(), l.fixer(l.torrent))
	r := rows[id]
	assert.Equal(t, pcClassUnproven, r.Class)
	assert.False(t, r.Applicable())
	assert.Empty(t, r.Proposed)
}

// The plan reads only: no book or book_file row changes.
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

// A detail read that fails means nothing of that chunk is judged: every linked
// copy is listed held, none is called partial and none is applicable.
func TestPartialCopies_FailsClosedWhenDelugeIsDown(t *testing.T) {
	cases := map[string]struct {
		rd      func() pcTorrentReader
		timeout time.Duration
	}{
		// The listing and settings reads are not here: when they fail the plan
		// itself fails (TestPartialCopies_PlanFailsWhenTheIndexCannotBeRead).
		// What is left is a detail read that failed, per chunk; a malformed hash
		// is still its own class.
		"detail error": {rd: func() pcTorrentReader { return &pcFakeTorrents{err: errors.New("connection refused")} }},
		"timed out":    {rd: func() pcTorrentReader { return &pcFakeTorrents{hang: true} }, timeout: 80 * time.Millisecond},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			l := pcKitchenSink(t)
			rd := c.rd()
			if fk, ok := rd.(*pcFakeTorrents); ok {
				fk.details, fk.incomplete = l.torrent.details, l.torrent.incomplete
			}
			f := l.fixer(rd)
			f.delugeTimeout = c.timeout
			series, err := l.st.GetAllSeries()
			require.NoError(t, err)
			rep := &fakeReporter{}
			res, err := repairrun.Plan(context.Background(), f, nil, repairrun.Deps{Guard: l.st, Series: repairs.SeriesNamesFrom(series), Log: logTo(rep)})
			require.NoError(t, err)
			rows := map[string]repairs.Row{}
			for _, r := range res.Rows {
				rows[r.RowID] = r
			}

			require.NotEmpty(t, rows)
			for id, r := range rows {
				if r.Class == pcClassBadHash {
					continue
				}
				assert.Equal(t, pcClassUnreachable, r.Class, "%s", id)
				assert.Equal(t, pcClassUnreachable, r.Skipped, "%s", id)
				assert.False(t, r.Applicable(), "%s", id)
			}
			// Every verdict that needs Deluge is absent, the clean copy included:
			// it is not judged either, so it is listed too.
			_, ok := rows[l.copies["clean"]]
			assert.True(t, ok, "a copy that cannot be judged is listed, never assumed clean")
			rep.mu.Lock()
			defer rep.mu.Unlock()
			found := false
			for _, m := range rep.logs {
				found = found || strings.Contains(m, "Deluge cannot be read") || strings.Contains(m, "details could not be read")
			}
			assert.True(t, found, "the plan must say Deluge could not be read: %v", rep.logs)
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
		if !ok {
			// A clean copy has no planned row; the engine would hold only its id.
			planned = repairs.Row{RowID: id}
		}
		re, err := f.Replan(context.Background(), nil, planned, &fakeReporter{})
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
	down := l.fixer(&pcFakeTorrents{listErr: errors.New("down")})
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
	f.stat = func(path string) (pcStatInfo, error) {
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
		return pcStat(path)
	}

	res, rows := l.plan(context.Background(), f)
	select {
	case <-pair:
	default:
		t.Fatal("no two copies were ever in the evidence read together: the plan ran sequentially")
	}
	assert.LessOrEqual(t, int(peak.Load()), partialCopiesWorkers, "the pool is bounded: a worker's copy stat and source stat are one after the other")
	require.Len(t, res.Rows, copies)
	for key, id := range l.copies {
		assert.Equal(t, pcClassRecopy, rows[id].Class, key)
	}
	assert.Equal(t, int32(1), l.torrent.listCalls.Load())
}

// pcHardeningSink is one library with the cases of the review's blockers in it.
func pcHardeningSink(t *testing.T) *pcLibrary {
	l := newPCLibrary(t)
	const full = 4096
	short := pcFill(1024)
	whole := pcFill(full)
	hour := time.Hour
	done := pcScenario{expected: full, copyData: short, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: hour}
	with := func(mut func(*pcScenario)) pcScenario {
		s := done
		mut(&s)
		return s
	}

	// A copy file that is not on disk is unknown, never clean.
	l.add("absentCopy", "Batman: Year One", with(func(s *pcScenario) { s.noCopyFile = true }))
	// A row marked missing is unknown, never clean.
	l.add("missingRow", "Batman: Hush", with(func(s *pcScenario) { s.copyMissing = true }))
	// Deluge has no completion time (completed_time 0).
	l.add("completedZero", "Batman: Knightfall", with(func(s *pcScenario) { s.noCompleted = true; s.copyData = whole }))
	// Deluge reports the torrent in an Error state; progress is not trustworthy.
	l.add("stateError", "Batman: The Cult", with(func(s *pcScenario) { s.state = "Error" }))
	for i, st := range []string{"Checking", "Moving", "Allocating"} {
		l.add("state"+st, fmt.Sprintf("Batman: Issue %d", i), with(func(s *pcScenario) { s.state = strings.ToLower(st) }))
	}
	// The ~420 shape: a copy from the download folder with no hash on any row and
	// no torrent. Found by the import folder, and by the file path alone.
	l.add("areaImport", "Batman: Arkham Knight", pcScenario{expected: full, copyData: short, srcData: whole, area: true})
	l.add("areaPath", "Batman: Arkham City", pcScenario{expected: full, copyData: short, srcData: whole, areaPath: true})
	// No row names a torrent but the source's file is a torrent's content path:
	// the hash is learned from the path, and the copy is judged like any other.
	l.add("pathOnly", "Batman: Gothic", with(func(s *pcScenario) { s.pathOnly = true }))
	// A two-book pack: the other book is deselected, the torrent is not at 100%,
	// but every file of THIS book is complete: nothing to wait for.
	l.add("pack", "Batman: Venom", pcScenario{expected: full, copyData: short, srcData: whole, finished: true, progress: 60, fileProg: 1, completed: hour, pack: true})
	// The same pack with this book's file still downloading: wait.
	l.add("packWaiting", "Batman: Noel", pcScenario{expected: full, copyData: short, srcData: pcFill(2000), finished: false, progress: 30, fileProg: 0.5, pack: true})
	// Fold-ins.
	l.add("foldMissing", "Batman: Endgame", with(func(s *pcScenario) { s.foldIn = "missingTwin" }))
	l.add("foldTwoDownloads", "Batman: Zero Year", with(func(s *pcScenario) { s.foldIn = "twoDownloads" }))
	// Coverage is evidence, never a byte leg: the copy holds one of the two files
	// its source holds, was made before the torrent finished and shows nothing
	// wrong in its bytes: the time leg alone, held.
	l.add("coverageShort", "Batman: Earth One", pcScenario{expected: full, copyData: whole, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: hour, track2: "both"})
	// The torrent lists a second audio file the source never had a row for. It
	// may be another book's (a chapter-per-book folder, a pack), so it is noted
	// and not counted: the time leg alone, held.
	l.add("coverageTorrent", "Batman: Year Two", pcScenario{expected: full, copyData: whole, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: hour, track2: "torrentOnly"})
	// The second file is deselected: not wanted, so the copy is complete.
	l.add("coverageDeselected", "Batman: Dark Victory", pcScenario{expected: full, copyData: whole, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: -hour, track2: "deselected"})
	// The copy lacks a file its source holds but was made after the torrent
	// finished and its bytes are whole: a missing file is not a sign of a partial
	// copy, so it is clean and has no row.
	l.add("coverageLate", "Batman: The Killing Joke", pcScenario{expected: full, copyData: whole, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: -hour, track2: "both"})
	// The duration leg: the copy was made before the torrent finished, is the
	// full size and has no holes, but its measured length is far below the
	// source's: proven, through the recorded lengths alone.
	l.add("durationShort", "Batman: Hush Returns", with(func(s *pcScenario) { s.copyData = whole; s.copySec, s.srcSec = 2, 8; s.completed = hour }))
	// Lengths that agree, or one side not measured, prove nothing: one leg only.
	l.add("durationEqual", "Batman: Contagion", with(func(s *pcScenario) { s.copyData = whole; s.copySec, s.srcSec = 8, 8 }))
	l.add("durationUnmeasured", "Batman: Legacy", with(func(s *pcScenario) { s.copyData = whole; s.srcSec = 8 }))
	// A gap inside max(5 s, 2%) is rounding, not truncation. (The lengths are small because the store reads a duration implausible for a 4 KiB file as milliseconds.)
	l.add("durationWithinTolerance", "Batman: Cataclysm", with(func(s *pcScenario) { s.copyData = whole; s.copySec, s.srcSec = 4, 8 }))
	// A hole shorter than 1 MiB but as long as a piece, in a file longer than
	// the size Deluge expects.
	holey := pcFill(8192)
	for i := 4096; i < 8192; i++ {
		holey[i] = 0
	}
	l.add("pieceHole", "Batman: The Court of Owls", pcScenario{expected: 4096, copyData: holey, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: hour, pieceLength: 4096})
	// The same file with no piece length reported: 1 MiB is the threshold, so the
	// hole is not seen: one leg alone.
	// A regressed source: the torrent finished before the copy was made, but the
	// file is incomplete now. The hash fake says "changed", which an incomplete
	// file always does: nothing is learned about the copy.
	l.add("regressed", "Batman: Detective Comics", pcScenario{expected: 4096, copyData: whole, srcData: whole, finished: false, progress: 50, fileProg: 0.5, completed: -hour, origHash: true, state: "Downloading"})
	// The source is complete and hashes to what the organize recorded: the
	// lineage leg is false, the time leg is alone.
	l.add("lineageSame", "Batman: Gotham Central", pcScenario{expected: 4096, copyData: whole, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: hour, origHash: true, hashStays: true})
	// The copy file is not on disk, but both rows carry lengths that differ by
	// far more than the gap: the unreadable copy outranks that leg.
	l.add("absent", "Batman: Strange Apparitions", pcScenario{expected: 4096, copyData: whole, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: hour, noCopyFile: true, copySec: 2, srcSec: 8})
	l.add("noPieceLength", "Batman: Earth Two", pcScenario{expected: 4096, copyData: holey, srcData: whole, finished: true, progress: 100, fileProg: 1, completed: hour})
	return l
}

func TestPartialCopies_HardeningVerdicts(t *testing.T) {
	l := pcHardeningSink(t)
	f := l.fixer(l.torrent)
	_, rows := l.plan(context.Background(), f)
	type want struct{ class, skipped string }
	cases := map[string]want{
		"absentCopy":              {pcClassUnverifiable, pcClassUnverifiable},
		"missingRow":              {pcClassUnverifiable, pcClassUnverifiable},
		"completedZero":           {pcClassUnverifiable, pcClassUnverifiable},
		"stateError":              {pcClassUnverifiable, pcClassUnverifiable},
		"stateChecking":           {pcClassUnverifiable, pcClassUnverifiable},
		"stateMoving":             {pcClassUnverifiable, pcClassUnverifiable},
		"stateAllocating":         {pcClassUnverifiable, pcClassUnverifiable},
		"areaImport":              {pcClassUnlinked, pcClassUnlinked},
		"areaPath":                {pcClassUnlinked, pcClassUnlinked},
		"pathOnly":                {pcClassRecopy, ""},
		"pack":                    {pcClassRecopy, ""},
		"packWaiting":             {pcClassHold, ""},
		"foldMissing":             {pcClassSuperseded, pcClassSuperseded},
		"foldTwoDownloads":        {pcClassSuperseded, pcClassSuperseded},
		"coverageShort":           {pcClassUnproven, pcClassUnproven},
		"coverageTorrent":         {pcClassUnproven, pcClassUnproven},
		"durationShort":           {pcClassRecopy, ""},
		"durationEqual":           {pcClassUnproven, pcClassUnproven},
		"durationUnmeasured":      {pcClassUnproven, pcClassUnproven},
		"durationWithinTolerance": {pcClassUnproven, pcClassUnproven},
		"pieceHole":               {pcClassRecopy, ""},
		"noPieceLength":           {pcClassUnproven, pcClassUnproven},
		"regressed":               {pcClassUnverifiable, pcClassUnverifiable},
		"lineageSame":             {pcClassUnproven, pcClassUnproven},
		"absent":                  {pcClassUnverifiable, pcClassUnverifiable},
	}
	for key, w := range cases {
		r, ok := rows[l.copies[key]]
		require.True(t, ok, "%s: no row", key)
		assert.Equal(t, w.class, r.Class, "%s: class (%s)", key, r.Reason)
		assert.Equal(t, w.skipped, r.Skipped, "%s: skipped (%s)", key, r.SkipReason)
		assert.NotEmpty(t, r.Evidence, "%s: evidence", key)
		assert.False(t, w.skipped != "" && r.Applicable(), "%s must not be applicable", key)
	}
	// The deselected second file is not wanted, and the copy was made after the
	// torrent finished and holds its one file in full: clean, so no row.
	_, ok := rows[l.copies["coverageDeselected"]]
	assert.False(t, ok, "a copy of every WANTED file is complete")
	_, ok = rows[l.copies["coverageLate"]]
	assert.False(t, ok, "a missing file of the source is evidence only, never a leg")

	// What the owner reads names the reason.
	assert.Contains(t, strings.Join(rows[l.copies["coverageShort"]].Evidence, "\n"), "holds 1 of the 2 file(s) its source holds")
	assert.Contains(t, strings.Join(rows[l.copies["coverageTorrent"]].Evidence, "\n"), "lists 1 more audio file(s)")
	assert.Contains(t, strings.Join(rows[l.copies["durationShort"]].Evidence, "\n"), "recorded length is 2 s")
	assert.Contains(t, strings.Join(rows[l.copies["absentCopy"]].Evidence, "\n"), "cannot be read")
	assert.Contains(t, strings.Join(rows[l.copies["stateError"]].Evidence, "\n"), "state Error")
	assert.Contains(t, strings.Join(rows[l.copies["completedZero"]].Evidence, "\n"), "no completion time")
	assert.Contains(t, strings.Join(rows[l.copies["pathOnly"]].Evidence, "\n"), "content path")
	// A missing record is never read as a clean file.
	assert.Contains(t, strings.Join(rows[l.copies["missingRow"]].Evidence, "\n"), "marked missing")
}

// Plan and Replan run the same discovery, so every hardened row re-plans to the
// verdict the plan reached, fingerprint included.
func TestPartialCopies_HardeningReplanAgrees(t *testing.T) {
	l := pcHardeningSink(t)
	f := l.fixer(l.torrent)
	_, rows := l.plan(context.Background(), f)
	for key, id := range l.copies {
		planned, ok := rows[id]
		if !ok {
			planned = repairs.Row{RowID: id}
		}
		re, err := f.Replan(context.Background(), nil, planned, &fakeReporter{})
		require.NoError(t, err, key)
		if !ok {
			assert.Equal(t, pcSkipNotPartial, re.Skipped, key)
			continue
		}
		assert.Equal(t, planned.Class, re.Class, key)
		assert.Equal(t, planned.Skipped, re.Skipped, key)
		assert.Equal(t, planned.Fingerprint, re.Fingerprint, key)
	}
}

// Discovery is the union of the three legs; a copy found by only the download
// folder is listed even though nothing names a torrent.
func TestPartialCopies_DiscoveryIsTheUnion(t *testing.T) {
	l := pcHardeningSink(t)
	// A copy nothing ties to a torrent or the download folder is not found.
	l.add("unrelated", "Batman: Hush", pcScenario{expected: 4096, copyData: pcFill(1024), srcData: pcFill(4096), unknown: true, hash: "", onSourceOnly: false})
	// Strip the hash from its rows so no leg finds it.
	for _, id := range []string{l.copies["unrelated"], l.sources["unrelated"]} {
		files, err := l.st.GetBookFiles(id)
		require.NoError(t, err)
		for i := range files {
			files[i].DelugeHash, files[i].DelugeOriginalPath = "", ""
			require.NoError(t, l.st.UpdateBookFile(files[i].ID, &files[i]))
		}
	}
	f := l.fixer(l.torrent)
	_, rows := l.plan(context.Background(), f)
	_, found := rows[l.copies["unrelated"]]
	assert.False(t, found, "no leg ties this copy to Deluge")
	for _, k := range []string{"areaImport", "areaPath", "pathOnly", "recopy"} {
		if id, ok := l.copies[k]; ok {
			_, listed := rows[id]
			assert.True(t, listed, k)
		}
	}
}

// One failed detail chunk holds only its own torrents; the chunk that answered
// is judged.
func TestPartialCopies_FailedChunkHoldsOnlyItsTorrents(t *testing.T) {
	l := newPCLibrary(t)
	const copies = 60
	whole := pcFill(4096)
	for i := 1; i <= copies; i++ {
		l.add(fmt.Sprintf("c%02d", i), fmt.Sprintf("Batman: Issue %d", i), pcScenario{expected: 4096, copyData: pcFill(1024), srcData: whole,
			finished: true, progress: 100, fileProg: 1, completed: time.Hour})
	}
	// Hashes sort numerically (fixed width): the first chunk is torrents 1-50.
	l.torrent.failHash = l.hashOf(1)
	f := l.fixer(l.torrent)
	_, rows := l.plan(context.Background(), f)
	require.Len(t, rows, copies)
	assert.Equal(t, int32(2), l.torrent.detailCalls.Load(), "60 torrents are two chunks of 50 and 10")
	for i := 1; i <= copies; i++ {
		r := rows[l.copies[fmt.Sprintf("c%02d", i)]]
		if i <= pcDetailChunk {
			assert.Equal(t, pcClassUnreachable, r.Class, "torrent %d was in the failed chunk", i)
			assert.False(t, r.Applicable())
		} else {
			assert.Equal(t, pcClassRecopy, r.Class, "torrent %d was in the chunk that answered", i)
		}
	}
	require.Len(t, l.torrent.chunks, 2)
	assert.Len(t, l.torrent.chunks[0], pcDetailChunk)
}

// Each chunk has its own deadline: a hung chunk times out and the plan still ends.
func TestPartialCopies_EachChunkHasItsOwnDeadline(t *testing.T) {
	l := newPCLibrary(t)
	for i := 1; i <= 3; i++ {
		l.add(fmt.Sprintf("c%d", i), fmt.Sprintf("Batman: Issue %d", i), pcScenario{expected: 4096, copyData: pcFill(1024), srcData: pcFill(4096),
			finished: true, progress: 100, fileProg: 1, completed: time.Hour})
	}
	l.torrent.hang = true
	f := l.fixer(l.torrent)
	f.delugeTimeout = 60 * time.Millisecond
	start := time.Now()
	_, rows := l.plan(context.Background(), f)
	assert.Less(t, time.Since(start), 10*time.Second)
	for _, r := range rows {
		assert.Equal(t, pcClassUnreachable, r.Class)
	}
}

// A re-plan does not scan a file whose size and modification time are what the
// plan saw; a file that changed is scanned again.
func TestPartialCopies_ReplanSkipsUnchangedScans(t *testing.T) {
	l := newPCLibrary(t)
	// The copy predates the torrent's finish and is full size: the zero-run scan
	// of the copy is the evidence.
	id := l.add("timeOnly", "Batman: Knightfall", pcScenario{expected: 4096, copyData: pcFill(4096), srcData: pcFill(4096),
		finished: true, progress: 100, fileProg: 1, completed: time.Hour})
	f := l.fixer(l.torrent)
	var scans atomic.Int32
	f.zeroRun = func(ctx context.Context, p string, minRun int64) (bool, error) {
		scans.Add(1)
		return pcHasZeroRun(ctx, p, minRun)
	}
	rows, err := f.Plan(context.Background(), nil, &fakeReporter{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NotEmpty(t, rows[0].State, "the plan keeps what it scanned")
	assert.NotContains(t, string(rows[0].State), string(filepath.Separator)+"lib", "no path is stored in the state")
	planScans := scans.Load()
	require.Positive(t, planScans)

	re, err := f.Replan(context.Background(), nil, rows[0], &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, planScans, scans.Load(), "an unchanged file is not scanned again")
	assert.Equal(t, rows[0].Fingerprint, re.Fingerprint)
	assert.Equal(t, rows[0].Class, re.Class)

	// A changed modification time is scanned again.
	files, err := l.st.GetBookFiles(id)
	require.NoError(t, err)
	require.Len(t, files, 1)
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(files[0].FilePath, later, later))
	_, err = f.Replan(context.Background(), nil, rows[0], &fakeReporter{})
	require.NoError(t, err)
	assert.Greater(t, scans.Load(), planScans, "a file that changed is scanned again")
}

func TestPartialCopies_FilePriorityIsIndexedByFileIndex(t *testing.T) {
	// The files are listed out of index order: the entry for file index 1 is
	// first. Priorities, like progress, are indexed by the file's own index.
	d := &deluge.TorrentDetail{
		Files:          []deluge.TorrentFile{{Index: 1, Path: "b.mp3"}, {Index: 0, Path: "a.mp3"}},
		FileProgress:   []float64{1, 0},
		FilePriorities: []int{0, 7},
	}
	p, ok := pcFilePriority(d, d.Files[0])
	assert.True(t, ok)
	assert.Equal(t, 7, p, "file index 1 has priority 7")
	p, ok = pcFilePriority(d, d.Files[1])
	assert.True(t, ok)
	assert.Equal(t, 0, p)
	pr, ok := pcFileProgress(d, d.Files[0])
	assert.True(t, ok)
	assert.Equal(t, 0.0, pr)

	// A priority list of the wrong length, or an index outside it, is unknown.
	d.FilePriorities = []int{1}
	_, ok = pcFilePriority(d, d.Files[0])
	assert.False(t, ok)
	d.FilePriorities = []int{1, 1}
	_, ok = pcFilePriority(d, deluge.TorrentFile{Index: 5})
	assert.False(t, ok)
	_, ok = pcFilePriority(d, deluge.TorrentFile{Index: -1})
	assert.False(t, ok)
}

func TestPartialCopies_CopyTimeIgnoresATimeCarriedFromTheSource(t *testing.T) {
	src := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	later := src.Add(48 * time.Hour)
	book := src.Add(24 * time.Hour)
	mk := func(created time.Time) database.BookFileCore { return database.BookFileCore{CreatedAt: created} }
	sf := mk(src)

	// An organize copies the source's row: the file's time equals the source's, so
	// it is the SOURCE's time and the book's is used.
	got, basis, ok := pcCopyTime(mk(src), &sf, &book)
	require.True(t, ok)
	assert.Equal(t, book, got)
	assert.Contains(t, basis, "book record")

	// A file time of its own is used when it is the earlier.
	own := src.Add(time.Hour)
	got, basis, ok = pcCopyTime(mk(own), &sf, &book)
	require.True(t, ok)
	assert.Equal(t, own, got)
	assert.Equal(t, "the file record", basis)

	// A later file time never hides the earlier book time.
	got, _, ok = pcCopyTime(mk(later), &sf, &book)
	require.True(t, ok)
	assert.Equal(t, book, got)

	// No book time and only a carried file time: unknown.
	_, _, ok = pcCopyTime(mk(src), &sf, nil)
	assert.False(t, ok)
	// Nothing recorded: unknown.
	_, _, ok = pcCopyTime(database.BookFileCore{}, nil, nil)
	assert.False(t, ok)
}

func TestPartialCopies_MinRunIsTheShorterOfAMiBAndAPiece(t *testing.T) {
	assert.EqualValues(t, pcZeroRunMin, pcMinRun(nil))
	assert.EqualValues(t, pcZeroRunMin, pcMinRun(&deluge.TorrentDetail{}))
	assert.EqualValues(t, 16384, pcMinRun(&deluge.TorrentDetail{PieceLength: 16384}))
	assert.EqualValues(t, pcZeroRunMin, pcMinRun(&deluge.TorrentDetail{PieceLength: 4 << 20}))
}

func TestPartialCopies_IndexMatchesPathsByDirectoryChain(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "bt", "incomplete")
	ix := &pcIndex{
		content: map[string]string{
			filepath.Join(string(filepath.Separator), "bt", "complete", "Knightfall"): "aaa",
			filepath.Join(string(filepath.Separator), "bt", "complete", "Contested"):  pcAmbiguous,
			filepath.Join(string(filepath.Separator), "bt", "complete", "single.mp3"): "bbb",
		},
		roots: map[string]bool{root: true},
	}
	sep := string(filepath.Separator)
	assert.Equal(t, "aaa", ix.hashUnder(sep+filepath.Join("bt", "complete", "Knightfall", "Disc1", "01.mp3")))
	assert.Equal(t, "bbb", ix.hashUnder(sep+filepath.Join("bt", "complete", "single.mp3")), "a single-file torrent's content path is the file")
	assert.Empty(t, ix.hashUnder(sep+filepath.Join("bt", "complete", "Contested", "01.mp3")), "two torrents claim it: nobody does")
	assert.Empty(t, ix.hashUnder(sep+filepath.Join("bt", "complete", "Other", "01.mp3")))
	assert.Empty(t, ix.hashUnder(filepath.Join("bt", "complete", "Knightfall", "01.mp3")), "a relative path names nothing certain")
	// The import folder equal to the root counts, as does anything under it.
	assert.True(t, ix.inArea(root))
	assert.True(t, ix.inArea(filepath.Join(root, "Hush", "01.mp3")))
	assert.False(t, ix.inArea(sep+filepath.Join("bt", "incomplete2", "x.mp3")))
	assert.False(t, ix.inArea(sep+"bt"))
	var nilIx *pcIndex
	assert.Empty(t, nilIx.hashUnder(root))
	assert.False(t, nilIx.inArea(root))
}

func TestPartialCopies_CommonDir(t *testing.T) {
	assert.Equal(t, "Book", pcCommonDir([]string{"Book/01.mp3", "Book/02.mp3"}))
	assert.Equal(t, "Pack", pcCommonDir([]string{"Pack/A/01.mp3", "Pack/B/01.mp3"}))
	assert.Equal(t, ".", pcCommonDir([]string{"A/01.mp3", "B/01.mp3"}))
	assert.Equal(t, ".", pcCommonDir([]string{"01.mp3"}))
	assert.Equal(t, "A/B", pcCommonDir([]string{"A/B/01.mp3"}))
}

// A flat pack (several books at the top level of one torrent) and a
// chapter-per-book folder both list audio files this book does not own. They
// are noted, never a byte leg: a re-copy cannot add them, and the other books'
// files are not this book's. The copy was made before the torrent finished and
// its bytes show nothing wrong, so it is the time leg alone: held.
func TestPartialCopies_SiblingFilesOfATorrentAreNotALeg(t *testing.T) {
	l := newPCLibrary(t)
	id := l.add("flat", "Batman: Hush", pcScenario{expected: 4096, copyData: pcFill(4096), srcData: pcFill(4096), finished: true, progress: 100,
		fileProg: 1, completed: time.Hour, track2: "torrentOnly"})
	f := l.fixer(l.torrent)
	_, rows := l.plan(context.Background(), f)
	r, ok := rows[id]
	require.True(t, ok)
	assert.Equal(t, pcClassUnproven, r.Class, r.Reason)
	assert.False(t, r.Applicable())
	assert.Contains(t, strings.Join(r.Evidence, "\n"), "lists 1 more audio file(s)")

	// The other book's file is still downloading: nothing to wait for, because
	// it is not this book's, and still not applicable.
	d := &l.torrent.details[len(l.torrent.details)-1]
	d.FileProgress = []float64{1, 0.5}
	d.IsFinished, d.Progress, d.State = false, 75, "Downloading"
	_, rows = l.plan(context.Background(), f)
	r, ok = rows[id]
	require.True(t, ok)
	assert.False(t, r.Applicable(), "a copy is never offered a re-copy on a sibling's progress (class %s)", r.Class)
	assert.Equal(t, pcClassUnproven, r.Class, r.Reason)
}

// pcLengthLeg is the harness of the length leg: whether the leg holds for a copy
// and a source with the given measured lengths (seconds) and recorded sizes.
func pcLengthLeg(t *testing.T) func(copySec, srcSec int, copySize, srcSize int64) bool {
	t.Helper()
	dir := t.TempDir()
	write := func(name string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, pcFill(4096), 0o644))
		return p
	}
	srcPath, copyPath := write("src.mp3"), write("copy.mp3")
	hash := fmt.Sprintf("%040x", 1)
	now := time.Now()
	d := deluge.TorrentDetail{
		TorrentStatus: deluge.TorrentStatus{Hash: hash, SavePath: dir, Progress: 100},
		IsFinished:    true,
		Files:         []deluge.TorrentFile{{Index: 0, Path: "src.mp3", Size: 4096}},
		FileProgress:  []float64{1},
		CompletedTime: float64(now.Add(time.Hour).UnixNano()) / 1e9,
	}
	pt, refused := pcMapTorrent(d, deluge.PathMapper{})
	require.Zero(t, refused)
	env := &pcEnv{f: newPartialCopiesFixer(&Plugin{}), dl: pcDeluge{byHash: map[string]*pcTorrent{hash: pt}}}
	return func(copySec, srcSec int, copySize, srcSize int64) bool {
		cf := database.BookFileCore{ID: "c", BookID: "bc", FilePath: copyPath, FileSize: copySize, Duration: &copySec, CreatedAt: now, DelugeHash: hash}
		sf := database.BookFileCore{ID: "s", BookID: "bs", FilePath: srcPath, FileSize: srcSize, Duration: &srcSec, CreatedAt: now.Add(-time.Hour), DelugeHash: hash}
		r := env.pcFile(context.Background(), &pcRowCtx{fresh: map[string]pcMemo{}}, cf, &sf, pcRef{hash: hash}, &now)
		return r.byteLeg
	}
}

// The length leg compares seconds with seconds: a duration the store would read
// as milliseconds (an implausible bitrate for the file size) is not comparable
// and the leg is skipped, rather than comparing a repaired value with a raw one.
func TestPartialCopies_LengthLegSkipsMillisecondValues(t *testing.T) {
	leg := pcLengthLeg(t)
	require.True(t, leg(2, 8, 4096, 4096), "control: plausible lengths, a clear gap")
	assert.False(t, leg(2000, 8, 4096, 4096), "the copy's value looks like milliseconds")
	assert.False(t, leg(2, 8000, 4096, 4096), "the source's value looks like milliseconds")
}

// DurationLooksLikeMillis answers "no" when a file's size is not recorded, which
// is "cannot judge", not "seconds". A side with no size therefore cannot be told
// from milliseconds, and the leg is skipped: a source of size 0 with 8000 against
// a copy's 8 s must not read as a copy 7,992 s short.
func TestPartialCopies_LengthLegNeedsBothSizes(t *testing.T) {
	leg := pcLengthLeg(t)
	require.True(t, leg(2, 8, 4096, 4096), "control: both sizes recorded, a clear gap")
	assert.False(t, leg(8, 8000, 4096, 0), "the source has no recorded size: its 8000 may be milliseconds")
	assert.False(t, leg(2, 8, 0, 4096), "the copy has no recorded size: its length cannot be judged")
	assert.False(t, leg(2, 8, 0, 0), "neither size is recorded")
	assert.False(t, leg(2, 8, -1, 4096), "a negative size is no size")
}

// The listing and settings reads feed two of the three discovery legs (the
// torrent content path and the download folder). When either cannot be read,
// the plan fails: a plan that went on would list only the copies found through
// their file records and drop the others without a word.
func TestPartialCopies_PlanFailsWhenTheIndexCannotBeRead(t *testing.T) {
	cases := map[string]func(l *pcLibrary) pcTorrentReader{
		"listing error": func(*pcLibrary) pcTorrentReader {
			return &pcFakeTorrents{listErr: errors.New("connection refused")}
		},
		"settings error": func(l *pcLibrary) pcTorrentReader {
			return &pcFakeTorrents{details: l.torrent.details, rootsErr: errors.New("method failure")}
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			l := pcHardeningSink(t)
			f := l.fixer(mk(l))
			series, err := l.st.GetAllSeries()
			require.NoError(t, err)
			_, err = repairrun.Plan(context.Background(), f, nil, repairrun.Deps{Guard: l.st, Series: repairs.SeriesNamesFrom(series)})
			require.Error(t, err, "the plan must not succeed with its discovery blind")
			assert.Contains(t, err.Error(), "Deluge cannot be read")
			// The copies only the path and folder legs find are the ones that would
			// have vanished.
			for _, k := range []string{"areaImport", "pathOnly"} {
				require.Contains(t, l.copies, k)
			}
		})
	}
}

// Deluge may spell its paths as its container does. The save paths of the
// listing, download_location and the unfinished torrents' save paths are mapped
// to this host (deluge_path_mappings) before any of them is compared with a
// path in the library.
func TestPartialCopies_DelugePathsAreMappedToThisHost(t *testing.T) {
	l := pcHardeningSink(t)
	f := l.fixer(l.torrent)
	_, want := l.plan(context.Background(), f)
	require.NotEmpty(t, want)

	// Respell every Deluge path the way a container would.
	respell := func(p string) string {
		if p == "" {
			return p
		}
		rel, err := filepath.Rel(l.dir, p)
		require.NoError(t, err)
		return "/container/" + filepath.ToSlash(rel)
	}
	for i := range l.torrent.details {
		l.torrent.details[i].SavePath = respell(l.torrent.details[i].SavePath)
	}
	l.torrent.incomplete = respell(l.torrent.incomplete)
	classes := func(rows map[string]repairs.Row) map[string]string {
		out := map[string]string{}
		for key, id := range l.copies {
			if r, ok := rows[id]; ok {
				out[key] = r.Class + "/" + r.Skipped
			} else {
				out[key] = "clean"
			}
		}
		return out
	}
	wantClasses := classes(want)

	// Control: with no mapping the spelling names nothing on this host.
	_, unmapped := l.plan(context.Background(), f)
	assert.NotEqual(t, wantClasses, classes(unmapped), "the respelled paths must matter, or this test proves nothing")

	prev := deluge.ConfiguredPathMapperRowsForTest()
	config.SetForTest(func(c *config.Config) {
		deluge.SetPathMappingsForTest([]config.DelugePathMap{{From: "/container", To: l.dir}})
	})
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { deluge.SetPathMappingsForTest(prev) }) })
	_, mapped := l.plan(context.Background(), f)
	assert.Equal(t, wantClasses, classes(mapped))
}

// A hung Deluge costs one deadline, not one per chunk: after the first chunk
// times out the rest are marked unreachable without being asked.
func TestPartialCopies_ATimedOutChunkStopsTheRest(t *testing.T) {
	l := newPCLibrary(t)
	const copies = 3*pcDetailChunk + 1
	for i := 1; i <= copies; i++ {
		l.add(fmt.Sprintf("c%03d", i), fmt.Sprintf("Batman: Issue %d", i), pcScenario{expected: 4096, copyData: pcFill(1024), srcData: pcFill(4096),
			finished: true, progress: 100, fileProg: 1, completed: time.Hour})
	}
	l.torrent.hang = true
	// The client words its timeout error without %w: the chunk's own deadline is
	// what says it fired.
	l.torrent.wrapHang = true
	f := l.fixer(l.torrent)
	f.delugeTimeout = 60 * time.Millisecond
	start := time.Now()
	_, rows := l.plan(context.Background(), f)
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Equal(t, int32(1), l.torrent.detailCalls.Load(), "only the first chunk was asked for")
	require.Len(t, rows, copies)
	for key, id := range l.copies {
		assert.Equal(t, pcClassUnreachable, rows[id].Class, key)
		assert.False(t, rows[id].Applicable(), key)
	}
}

// One apply run reads the torrent listing and Deluge's settings once, however
// many rows it re-plans; outside a run each re-plan reads them itself.
func TestPartialCopies_ReplanReadsTheListingOncePerRun(t *testing.T) {
	l := newPCLibrary(t)
	const copies = 5
	for i := 1; i <= copies; i++ {
		l.add(fmt.Sprintf("c%d", i), fmt.Sprintf("Batman: Issue %d", i), pcScenario{expected: 4096, copyData: pcFill(1024), srcData: pcFill(4096),
			finished: true, progress: 100, fileProg: 1, completed: time.Hour})
	}
	f := l.fixer(l.torrent)
	var _ repairs.ApplyScoped = f

	replanAll := func(ctx context.Context) {
		for key, id := range l.copies {
			re, err := f.Replan(ctx, nil, repairs.Row{RowID: id}, &fakeReporter{})
			require.NoError(t, err, key)
			assert.Equal(t, pcClassRecopy, re.Class, key)
		}
	}
	replanAll(context.Background())
	assert.Equal(t, int32(copies), l.torrent.listCalls.Load(), "without a run, every re-plan reads the listing")
	assert.Equal(t, int32(copies), l.torrent.rootsCalls.Load())

	l.torrent.listCalls.Store(0)
	l.torrent.rootsCalls.Store(0)
	ctx, end := f.BeginApply(context.Background(), false)
	replanAll(ctx)
	end()
	assert.Equal(t, int32(1), l.torrent.listCalls.Load(), "one listing for the run")
	assert.Equal(t, int32(1), l.torrent.rootsCalls.Load())
	// Each row's own detail read is still its own: progress is read fresh.
	assert.GreaterOrEqual(t, int(l.torrent.detailCalls.Load()), 2*copies)
}

// A download folder that holds the library root is not a download area: every
// copy in the library would otherwise lie "in the download folder".
func TestPartialCopies_ADownloadFolderHoldingTheLibraryIsRefused(t *testing.T) {
	build := func(t *testing.T, libraryRoot func(l *pcLibrary) string) (*pcLibrary, *partialCopiesFixer, string) {
		l := newPCLibrary(t)
		// A copy and a source that name no torrent and are in no torrent: only the
		// download-folder leg could find it, by the copy's path.
		id := l.add("inLibrary", "Batman: Hush", pcScenario{expected: 4096, copyData: pcFill(1024), srcData: pcFill(4096), unknown: true})
		for _, bid := range []string{l.copies["inLibrary"], l.sources["inLibrary"]} {
			files, err := l.st.GetBookFiles(bid)
			require.NoError(t, err)
			for i := range files {
				files[i].DelugeHash, files[i].DelugeOriginalPath = "", ""
				require.NoError(t, l.st.UpdateBookFile(files[i].ID, &files[i]))
			}
		}
		// The torrent source file lives in the download folder, the copy in the
		// library; Deluge's download_location is the folder that holds the library.
		f := l.fixer(l.torrent)
		f.p = &Plugin{deps: fakeDeps{store: l.st, root: libraryRoot(l)}}
		return l, f, id
	}
	// The library root is l.dir's "library" folder inside the folder Deluge uses
	// as its download_location: a folder that holds the library.
	holds := func(l *pcLibrary) string { return filepath.Join(l.dir, "library") }
	l, f, id := build(t, holds)
	require.NoError(t, os.MkdirAll(holds(l), 0o755))
	// Put the copy under the library root and make l.dir Deluge's download folder.
	files, err := l.st.GetBookFiles(id)
	require.NoError(t, err)
	require.Len(t, files, 1)
	moved := filepath.Join(holds(l), "copy.mp3")
	require.NoError(t, os.Rename(files[0].FilePath, moved))
	files[0].FilePath = moved
	require.NoError(t, l.st.UpdateBookFile(files[0].ID, &files[0]))
	l.torrent.incomplete = l.dir
	_, rows := l.plan(context.Background(), f)
	_, found := rows[id]
	assert.False(t, found, "the library is not a download area, so nothing ties this copy to one")

	// Control: the same folder with a library root elsewhere is a download area,
	// and the copy under it is found.
	f.p = &Plugin{deps: fakeDeps{store: l.st, root: "/elsewhere/library"}}
	_, rows = l.plan(context.Background(), f)
	r, found := rows[id]
	require.True(t, found, "the control must find the copy, or the refusal proves nothing")
	assert.Equal(t, pcClassUnlinked, r.Class)
}

// The source an organize recorded may lie outside the copy's version group. Its
// torrent must still be discovered and asked for, or the copy is silently
// missed (named only by the source's row) or read as torrent_gone.
func TestPartialCopies_ASourceOutsideTheGroupIsStillDiscovered(t *testing.T) {
	l := newPCLibrary(t)
	id := l.add("outOfGroup", "Batman: Hush", pcScenario{expected: 4096, copyData: pcFill(1024), srcData: pcFill(4096), finished: true,
		progress: 100, fileProg: 1, completed: time.Hour, onSourceOnly: true})
	other := "g-elsewhere"
	_, err := l.st.ModifyBook(l.sources["outOfGroup"], func(b *database.Book) error {
		b.VersionGroupID = &other
		return nil
	})
	require.NoError(t, err)
	f := l.fixer(l.torrent)
	_, rows := l.plan(context.Background(), f)
	r, ok := rows[id]
	require.True(t, ok, "the journal's source holds the torrent hash, so the copy is found")
	assert.Equal(t, pcClassRecopy, r.Class, "the source's torrent was asked for, not read as gone (%s)", r.Reason)
}

// A listing read that failed for one row of an apply run is not held against the
// rows after it: the run keeps an index only when Deluge answered.
func TestPartialCopies_ARunDoesNotCacheAFailedListing(t *testing.T) {
	l := newPCLibrary(t)
	for i := 1; i <= 2; i++ {
		l.add(fmt.Sprintf("c%d", i), fmt.Sprintf("Batman: Issue %d", i), pcScenario{expected: 4096, copyData: pcFill(1024), srcData: pcFill(4096),
			finished: true, progress: 100, fileProg: 1, completed: time.Hour})
	}
	l.torrent.listFailOnce.Store(true)
	f := l.fixer(l.torrent)
	ctx, end := f.BeginApply(context.Background(), false)
	defer end()
	first, err := f.Replan(ctx, nil, repairs.Row{RowID: l.copies["c1"]}, &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, pcClassUnreachable, first.Skipped, "the row whose read failed is held")
	second, err := f.Replan(ctx, nil, repairs.Row{RowID: l.copies["c2"]}, &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, pcClassRecopy, second.Class, "the next row reads Deluge again and is judged")
	assert.Equal(t, int32(2), l.torrent.listCalls.Load())
}

// pcAttrReporter records the attributes of each log line as well as its message
// (the shared fakeReporter keeps only the message).
type pcAttrReporter struct {
	*fakeReporter
	amu   sync.Mutex
	lines []pcLogLine
}

type pcLogLine struct {
	level slog.Level
	msg   string
	attrs map[string]int64
}

func (r *pcAttrReporter) Log(level slog.Level, msg string, attrs ...slog.Attr) error {
	m := map[string]int64{}
	for _, a := range attrs {
		if a.Value.Kind() == slog.KindInt64 {
			m[a.Key] = a.Value.Int64()
		}
	}
	r.amu.Lock()
	r.lines = append(r.lines, pcLogLine{level, msg, m})
	r.amu.Unlock()
	return r.fakeReporter.Log(level, msg, attrs...)
}

// find is the first line whose message holds sub.
func (r *pcAttrReporter) find(sub string) (pcLogLine, bool) {
	r.amu.Lock()
	defer r.amu.Unlock()
	for _, l := range r.lines {
		if strings.Contains(l.msg, sub) {
			return l, true
		}
	}
	return pcLogLine{}, false
}

func (l *pcLibrary) planWith(ctx context.Context, f *partialCopiesFixer, rep *pcAttrReporter) (*repairs.PlanResult, error) {
	l.t.Helper()
	series, err := l.st.GetAllSeries()
	require.NoError(l.t, err)
	return repairrun.Plan(ctx, f, nil, repairrun.Deps{Guard: l.st, Series: repairs.SeriesNamesFrom(series), Log: logTo(rep)})
}

func newPCAttrReporter() *pcAttrReporter { return &pcAttrReporter{fakeReporter: &fakeReporter{}} }

// A torrent that finished once (Deluge has a completion time) and has a wanted
// file that is incomplete now has regressed (rechecked, moved, partly deleted).
// A copy that predates the recorded completion is not thereby proven to have come
// from an unfinished file, and "wait for the torrent to finish" is not the answer
// for a torrent that already did: held as unverifiable (the copy's own file) or
// source_unverified (another wanted file of the book), never hold_incomplete, and
// never with a primary version proposed.
func TestPartialCopies_ARegressedWantedFileIsNeverAWait(t *testing.T) {
	l := newPCLibrary(t)
	short, whole := pcFill(1024), pcFill(4096)
	// The copy's own file is incomplete now, the copy predates the completion.
	own := l.add("own", "Batman: Year One", pcScenario{expected: 4096, copyData: short, srcData: pcFill(2000), finished: false, progress: 50,
		fileProg: 0.5, completed: time.Hour, state: "Downloading"})
	// The copy's file is complete; the book's other wanted file is not.
	other := l.add("other", "Batman: Hush", pcScenario{expected: 4096, copyData: short, srcData: whole, finished: false, progress: 75,
		fileProg: 1, completed: time.Hour, track2: "both"})
	l.torrent.details[len(l.torrent.details)-1].FileProgress = []float64{1, 0.5}
	// Control: the same shape of a torrent that never finished (no completion
	// time) is a wait, as before.
	ctl := l.add("ctl", "Batman: Dark Victory", pcScenario{expected: 4096, copyData: short, srcData: pcFill(2000), finished: false, progress: 40,
		fileProg: 0.4})

	f := l.fixer(l.torrent)
	_, rows := l.plan(context.Background(), f)
	r := rows[own]
	assert.Equal(t, pcClassUnverifiable, r.Class, "own file regressed: %s", r.Reason)
	assert.False(t, r.Applicable())
	assert.NotContains(t, r.Proposed, "primary_version")
	assert.Contains(t, strings.Join(r.Evidence, "\n"), "completion time")

	r = rows[other]
	assert.Equal(t, pcClassSourceUnverified, r.Class, "another wanted file regressed: %s", r.Reason)
	assert.False(t, r.Applicable())
	assert.NotContains(t, r.Proposed, "primary_version")
	assert.Contains(t, strings.Join(r.Evidence, "\n"), "finished once")

	r = rows[ctl]
	assert.Equal(t, pcClassHold, r.Class, "a torrent that never finished is a wait: %s", r.Reason)
	assert.Equal(t, l.sources["ctl"], r.Proposed["primary_version"])

	// Replan agrees, fingerprint included.
	for _, id := range []string{own, other, ctl} {
		re, err := f.Replan(context.Background(), nil, rows[id], &fakeReporter{})
		require.NoError(t, err)
		assert.Equal(t, rows[id].Class, re.Class)
		assert.Equal(t, rows[id].Fingerprint, re.Fingerprint)
	}
}

// The lineage leg compares the source as it is now with the hash the organize
// recorded. A source that is still being written (incomplete by Deluge's account)
// hashes differently from the file the copy came from whatever happened to the
// copy: the leg must not run on it. A preallocated file is the full size on disk
// while incomplete, so the size guard does not hide this one.
func TestPartialCopies_LineageNeedsASourceDelugeCallsComplete(t *testing.T) {
	l := newPCLibrary(t)
	whole := pcFill(4096)
	id := l.add("writing", "Batman: Venom", pcScenario{expected: 4096, copyData: whole, srcData: whole, finished: false, progress: 40,
		fileProg: 0.4, origHash: true, state: "Downloading"})
	f := l.fixer(l.torrent)
	_, rows := l.plan(context.Background(), f)
	r := rows[id]
	assert.Equal(t, pcClassUnproven, r.Class, "the time leg alone: %s", r.Reason)
	assert.False(t, r.Applicable())
	assert.NotContains(t, strings.Join(r.Evidence, "\n"), "has changed since")
	assert.NotContains(t, r.Proposed, "primary_version")
}

// ... and a source that is not the size Deluge expects is not whole on disk, so
// its hash says nothing about the copy either. (Mutated, this row is proven and
// then held as source_unverified, a different class.)
func TestPartialCopies_LineageNeedsASourceOfTheExpectedSize(t *testing.T) {
	l := newPCLibrary(t)
	id := l.add("odd", "Batman: Gotham Central", pcScenario{expected: 4096, copyData: pcFill(4096), srcData: pcFill(5000), finished: true,
		progress: 100, fileProg: 1, completed: time.Hour, origHash: true})
	f := l.fixer(l.torrent)
	_, rows := l.plan(context.Background(), f)
	r := rows[id]
	assert.Equal(t, pcClassUnproven, r.Class, "the time leg alone: %s", r.Reason)
	assert.NotContains(t, strings.Join(r.Evidence, "\n"), "has changed since")

	// Control: the same row with a source of the expected size and a hash that
	// differs is proven (and, the source being whole and clean, re-copyable).
	ctl := l.add("whole", "Batman: Gotham Central II", pcScenario{expected: 4096, copyData: pcFill(4096), srcData: pcFill(4096), finished: true,
		progress: 100, fileProg: 1, completed: time.Hour, origHash: true})
	_, rows = l.plan(context.Background(), f)
	assert.Equal(t, pcClassRecopy, rows[ctl].Class, rows[ctl].Reason)
	assert.Contains(t, strings.Join(rows[ctl].Evidence, "\n"), "has changed since")
}

// A re-plan with Deluge's index unreadable cannot find a copy by its path or the
// download folder, so "no linked file" is not "not a partial copy": the row is
// held as unreachable.
func TestPartialCopies_ReplanWithTheIndexDownIsHeldNotNotPartial(t *testing.T) {
	l := newPCLibrary(t)
	whole := pcFill(4096)
	byPath := l.add("byPath", "Batman: Gothic", pcScenario{expected: 4096, copyData: pcFill(1024), srcData: whole, finished: true, progress: 100,
		fileProg: 1, completed: time.Hour, pathOnly: true})
	byArea := l.add("byArea", "Batman: Arkham City", pcScenario{expected: 4096, copyData: pcFill(1024), srcData: whole, areaPath: true})

	// Control: with the index readable both are found and judged.
	f := l.fixer(l.torrent)
	re, err := f.Replan(context.Background(), nil, repairs.Row{RowID: byPath}, &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, pcClassRecopy, re.Class, re.Reason)
	re, err = f.Replan(context.Background(), nil, repairs.Row{RowID: byArea}, &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, pcClassUnlinked, re.Class, re.Reason)

	for name, rd := range map[string]pcTorrentReader{
		"listing error":  &pcFakeTorrents{details: l.torrent.details, incomplete: l.torrent.incomplete, listErr: errors.New("connection refused")},
		"settings error": &pcFakeTorrents{details: l.torrent.details, rootsErr: errors.New("method failure")},
		"not configured": nil,
	} {
		t.Run(name, func(t *testing.T) {
			down := l.fixer(rd)
			for _, id := range []string{byPath, byArea} {
				re, err := down.Replan(context.Background(), nil, repairs.Row{RowID: id}, &fakeReporter{})
				require.NoError(t, err)
				assert.Equal(t, pcClassUnreachable, re.Class, "%s: %s", id, re.Reason)
				assert.Equal(t, pcClassUnreachable, re.Skipped, id)
				assert.NotEqual(t, pcSkipNotPartial, re.Skipped, id)
				assert.False(t, re.Applicable(), id)
			}
		})
	}
}

// With no Deluge configured there is nothing to ask and nothing to rerun, so a
// trial of the preview must not fail on it. With no file record naming a torrent
// the plan is empty; with some, those copies are held as unreachable and the log
// warns that the copies found only by path or folder cannot be found. A Deluge
// that is configured but cannot be read still fails the plan
// (TestPartialCopies_PlanFailsWhenTheIndexCannotBeRead).
func TestPartialCopies_NoDelugeConfiguredDoesNotFailThePlan(t *testing.T) {
	t.Run("no row names a torrent", func(t *testing.T) {
		l := newPCLibrary(t)
		l.add("pathOnly", "Batman: Gothic", pcScenario{expected: 4096, copyData: pcFill(1024), srcData: pcFill(4096), finished: true, progress: 100,
			fileProg: 1, completed: time.Hour, pathOnly: true})
		l.add("area", "Batman: Arkham City", pcScenario{expected: 4096, copyData: pcFill(1024), srcData: pcFill(4096), areaPath: true})
		rep := newPCAttrReporter()
		res, err := l.planWith(context.Background(), l.fixer(nil), rep)
		require.NoError(t, err, "no Deluge configured is not a failed plan")
		assert.Empty(t, res.Rows)
		line, ok := rep.find("not configured and no file record names a torrent")
		require.True(t, ok, "the plan says why it is empty: %v", rep.fakeReporter.logs)
		assert.Equal(t, slog.LevelInfo, line.level)
	})
	t.Run("some rows name a torrent", func(t *testing.T) {
		l := pcHardeningSink(t)
		rep := newPCAttrReporter()
		res, err := l.planWith(context.Background(), l.fixer(nil), rep)
		require.NoError(t, err)
		require.NotEmpty(t, res.Rows)
		for _, r := range res.Rows {
			// A fold-in is decided from the rows alone; everything else needs Deluge.
			if r.Class == pcClassSuperseded {
				continue
			}
			assert.Equal(t, pcClassUnreachable, r.Class, "%s: %s", r.RowID, r.Reason)
			assert.Equal(t, pcClassUnreachable, r.Skipped, r.RowID)
			assert.False(t, r.Applicable(), r.RowID)
		}
		rows := map[string]repairs.Row{}
		for _, r := range res.Rows {
			rows[r.RowID] = r
		}
		for _, k := range []string{"areaImport", "areaPath", "pathOnly"} {
			_, found := rows[l.copies[k]]
			assert.False(t, found, "%s is found only by a path or the download folder, which needs Deluge's listing", k)
		}
		_, found := rows[l.copies["stateError"]]
		assert.True(t, found, "a copy whose file record names a torrent is listed, held")
		line, ok := rep.find("Deluge is not configured, so the copies whose file records name a torrent")
		require.True(t, ok, "the plan warns: %v", rep.fakeReporter.logs)
		assert.Equal(t, slog.LevelWarn, line.level)
		assert.Equal(t, int64(len(res.Rows)), line.attrs["copies"], "every candidate is listed, held")
	})
	t.Run("a configured Deluge that cannot be read still fails", func(t *testing.T) {
		l := pcHardeningSink(t)
		f := l.fixer(&pcFakeTorrents{listErr: errors.New("connection refused")})
		_, err := l.planWith(context.Background(), f, newPCAttrReporter())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Deluge cannot be read")
	})
}

// The Deluge file list is data from a remote service and its paths are stat'ed and
// read. Each path is mapped once, when the detail is read, and one that is empty,
// absolute, holds a NUL or a ".." segment (either separator), or does not lie
// strictly below the save path is refused.
func TestPartialCopies_TorrentFilePathsAreGuarded(t *testing.T) {
	save := filepath.Join(string(filepath.Separator), "bt", "complete", "dl1")
	cases := map[string]struct {
		save, rel string
		ok        bool
	}{
		"plain":                {save, "Book/01.mp3", true},
		"single file":          {save, "01.mp3", true},
		"dots in a name":       {save, "Book/..Extras/01.mp3", true},
		"parent":               {save, "../01.mp3", false},
		"parent in the middle": {save, "Book/../../01.mp3", false},
		"parent backslash":     {save, `Book\..\..\01.mp3`, false},
		"absolute":             {save, "/etc/passwd", false},
		"leading backslash":    {save, `\etc\passwd`, false},
		"NUL":                  {save, "Book/01\x00.mp3", false},
		"empty":                {save, "", false},
		"dot":                  {save, ".", false},
		"no save path":         {"", "01.mp3", false},
		"relative save path":   {"bt/complete", "01.mp3", false},
		// Built by hand: filepath.Join would clean the ".." away before the guard sees it.
		"save path climbs": {string(filepath.Separator) + "bt" + string(filepath.Separator) + ".." + string(filepath.Separator) + "etc", "01.mp3", false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got, ok := pcSafeJoin(c.save, c.rel)
			assert.Equal(t, c.ok, ok, got)
			if ok {
				assert.Equal(t, filepath.Join(c.save, c.rel), got)
			}
		})
	}

	d := deluge.TorrentDetail{
		TorrentStatus: deluge.TorrentStatus{Hash: fmt.Sprintf("%040x", 1), SavePath: "/container/dl1"},
		Files: []deluge.TorrentFile{{Index: 0, Path: "Book/01.mp3"}, {Index: 1, Path: "../../etc/passwd"},
			{Index: 2, Path: "/etc/passwd"}, {Index: 3, Path: "Book/02.mp3"}},
	}
	mapper := deluge.NewPathMapper([]config.DelugePathMap{{From: "/container", To: "/host/bt"}})
	pt, refused := pcMapTorrent(d, mapper)
	assert.Equal(t, 2, refused)
	p, ok := pt.abs(d.Files[0])
	assert.True(t, ok)
	assert.Equal(t, filepath.Join("/host/bt", "dl1", "Book", "01.mp3"), p, "mapped through deluge_path_mappings")
	_, ok = pt.abs(d.Files[1])
	assert.False(t, ok, "a path that climbs out of the torrent's folder is refused")
	_, ok = pt.abs(d.Files[2])
	assert.False(t, ok)
	_, ok = pt.abs(d.Files[3])
	assert.True(t, ok)

	// A save path no mapping covers, spelled for another system, places nothing.
	pt, refused = pcMapTorrent(deluge.TorrentDetail{TorrentStatus: deluge.TorrentStatus{SavePath: `C:\Downloads\Batman`},
		Files: []deluge.TorrentFile{{Index: 0, Path: "01.mp3"}}}, mapper)
	assert.Equal(t, 1, refused)
	assert.Empty(t, pt.local)
}

// A file the torrent lists at a path outside its folder is never looked for on
// disk: its finished file is not stat'ed, and the row cannot be offered a re-copy
// from it. (Without the guard the escaped path is stat'ed and read, and the row
// is re-copyable.)
func TestPartialCopies_AnEscapingTorrentFileIsNeverStatted(t *testing.T) {
	l := newPCLibrary(t)
	id := l.add("escape", "Batman: Year One", pcScenario{expected: 4096, copyData: pcFill(1024), srcData: pcFill(4096), finished: true, progress: 100,
		fileProg: 1, completed: time.Hour})
	d := &l.torrent.details[len(l.torrent.details)-1]
	d.Files[0].Path = "../outside/01.mp3"
	escaped := filepath.Join(d.SavePath, "../outside/01.mp3")
	require.NoError(t, os.MkdirAll(filepath.Dir(escaped), 0o755))
	require.NoError(t, os.WriteFile(escaped, pcFill(4096), 0o644))

	f := l.fixer(l.torrent)
	var mu sync.Mutex
	var statted []string
	f.stat = func(p string) (pcStatInfo, error) {
		mu.Lock()
		statted = append(statted, filepath.Clean(p))
		mu.Unlock()
		return pcStat(p)
	}
	rep := newPCAttrReporter()
	res, err := l.planWith(context.Background(), f, rep)
	require.NoError(t, err)
	var r repairs.Row
	for _, x := range res.Rows {
		if x.RowID == id {
			r = x
		}
	}
	require.Equal(t, id, r.RowID)
	assert.Equal(t, pcClassSourceUnverified, r.Class, r.Reason)
	assert.False(t, r.Applicable())
	assert.Contains(t, strings.Join(r.Evidence, "\n"), "not inside its own folder")
	mu.Lock()
	defer mu.Unlock()
	assert.NotContains(t, statted, filepath.Clean(escaped), "the escaping path must not be stat'ed")
	line, ok := rep.find("outside their torrent's folder")
	require.True(t, ok, "the plan counts the refused files: %v", rep.fakeReporter.logs)
	assert.Equal(t, int64(1), line.attrs["files"])
}

// The path mapper is built once for a plan, however many copies and torrent files
// the plan has: it is a config snapshot plus a sort, and used to be rebuilt for
// every file of every torrent inside the per-file loops.
func TestPartialCopies_ThePathMapperIsBuiltOncePerPlan(t *testing.T) {
	calls := func(copies int) int32 {
		l := newPCLibrary(t)
		for i := 1; i <= copies; i++ {
			l.add(fmt.Sprintf("c%d", i), fmt.Sprintf("Batman: Issue %d", i), pcScenario{expected: 4096, copyData: pcFill(1024), srcData: pcFill(4096),
				finished: true, progress: 100, fileProg: 1, completed: time.Hour, track2: "both"})
		}
		f := l.fixer(l.torrent)
		var n atomic.Int32
		f.pathMapper = func() deluge.PathMapper { n.Add(1); return deluge.PathMapper{} }
		_, rows := l.plan(context.Background(), f)
		require.Len(t, rows, copies)
		return n.Load()
	}
	assert.Equal(t, int32(1), calls(2))
	assert.Equal(t, int32(1), calls(12), "the count does not grow with the number of copies or files")

	// An apply run builds it once for all its re-plans.
	l := newPCLibrary(t)
	for i := 1; i <= 4; i++ {
		l.add(fmt.Sprintf("c%d", i), fmt.Sprintf("Batman: Issue %d", i), pcScenario{expected: 4096, copyData: pcFill(1024), srcData: pcFill(4096),
			finished: true, progress: 100, fileProg: 1, completed: time.Hour})
	}
	f := l.fixer(l.torrent)
	var n atomic.Int32
	f.pathMapper = func() deluge.PathMapper { n.Add(1); return deluge.PathMapper{} }
	ctx, end := f.BeginApply(context.Background(), false)
	defer end()
	for key, id := range l.copies {
		re, err := f.Replan(ctx, nil, repairs.Row{RowID: id}, &fakeReporter{})
		require.NoError(t, err, key)
		assert.Equal(t, pcClassRecopy, re.Class, key)
	}
	assert.Equal(t, int32(1), n.Load())
}

// A Deluge save path that is not an absolute path on this host (spelled for
// another operating system and covered by no mapping) is dropped from the
// download area and the content index. The plan counts them, never names them.
func TestPartialCopies_UnplacedSavePathsAreCounted(t *testing.T) {
	l := pcHardeningSink(t)
	for i, sp := range []string{`C:\Downloads\Batman`, `D:\More\Robin`} {
		l.torrent.details = append(l.torrent.details, deluge.TorrentDetail{
			TorrentStatus: deluge.TorrentStatus{Hash: fmt.Sprintf("%040x", 8000+i), SavePath: sp, Progress: 40, State: "Downloading"},
		})
	}
	rep := newPCAttrReporter()
	_, err := l.planWith(context.Background(), l.fixer(l.torrent), rep)
	require.NoError(t, err)
	line, ok := rep.find("not absolute paths on this host")
	require.True(t, ok, "the plan says some save paths were dropped: %v", rep.fakeReporter.logs)
	assert.Equal(t, slog.LevelWarn, line.level)
	assert.Equal(t, int64(2), line.attrs["paths"])
	for _, m := range rep.fakeReporter.logs {
		assert.NotContains(t, m, "Downloads", "a count, not the path")
	}

	// Control: nothing is counted when every save path is absolute.
	l2 := pcHardeningSink(t)
	rep2 := newPCAttrReporter()
	_, err = l2.planWith(context.Background(), l2.fixer(l2.torrent), rep2)
	require.NoError(t, err)
	_, ok = rep2.find("not absolute paths on this host")
	assert.False(t, ok)
}

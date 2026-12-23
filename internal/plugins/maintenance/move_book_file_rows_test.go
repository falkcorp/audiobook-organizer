// file: internal/plugins/maintenance/move_book_file_rows_test.go
// guid: ec59dece-f7b5-45f6-83e1-f69b95f45340

package maintenance

import (
	"context"
	"encoding/json"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/durtest"
	"github.com/stretchr/testify/require"
)

// t6g5MbfRunHead runs the op's HEAD shell (the v2 def's Run) over the fixture
// store, as the registry does: strict params decode, mode resolution, the
// shared core, the persisted result. The result is read back from the reporter.
func t6g5MbfRunHead(t *testing.T, s database.Store, params mbfParams) (*mbfReport, error) {
	t.Helper()
	raw, err := json.Marshal(params)
	require.NoError(t, err)
	rr := &resultReporter{}
	runErr := New(fakeDeps{store: s}).moveBookFileRowsDef().Run(context.Background(), raw, rr)
	rep, _ := rr.result.(*mbfReport)
	return rep, runErr
}

// mbfFixture mirrors the Warforged Sorcerer case: the target owns chapters
// 02-03 in dirA; the source owns chapter 01 from dirA plus its own files in
// dirB.
type mbfFixture struct {
	s                          *database.PebbleStore
	src, dst                   string
	ch01, srcOwn, slantNoTrack string
}

const (
	mbfDirA = "/lib/Kyle Johnson/Singularity Online/Warforged Sorcerer"
	mbfDirB = "/lib/Unknown Author/Warforged Sorcerer"
)

func newMBFFixture(t *testing.T) mbfFixture {
	t.Helper()
	s := newRepairPebble(t)
	f := mbfFixture{s: s, src: "01SRC0000000000000000000AA", dst: "01DST0000000000000000000BB"}
	for _, b := range []*database.Book{
		{ID: f.src, Title: "Warforged Sorcerer", FilePath: mbfDirA},
		{ID: f.dst, Title: "Warforged Sorcerer", FilePath: mbfDirA},
	} {
		_, err := s.CreateBook(b)
		require.NoError(t, err)
	}
	mk := func(id, book, path string, track, dur int, hash string) {
		require.NoError(t, s.CreateBookFile(&database.BookFile{ID: id, BookID: book, FilePath: path,
			TrackNumber: track, Duration: database.Secs(dur), FileSize: int64(dur) * 1000, FileHash: hash}))
	}
	f.ch01 = "01ROW01000000000000000000A"
	f.srcOwn = "01ROWSRC00000000000000000B"
	f.slantNoTrack = "01ROWNOTRK000000000000000C"
	// Chapter 01 sits under the source with track 5 (wrong), in the target's folder.
	mk(f.ch01, f.src, mbfDirA+"/Warforged Sorcerer - 01.mp3", 5, 854, "hash01")
	mk(f.srcOwn, f.src, mbfDirB+"/10 10 - Warforged Sorcerer.mp3", 10, 2330, "hashsrc")
	mk(f.slantNoTrack, f.src, mbfDirA+"/Slant.mp3", 3, 1000, "hashslant")
	mk("01ROWDST02000000000000000D", f.dst, mbfDirA+"/Warforged Sorcerer - 02.mp3", 2, 1684, "hash02")
	mk("01ROWDST03000000000000000E", f.dst, mbfDirA+"/Warforged Sorcerer - 03.mp3", 3, 2069, "hash03")
	return f
}

func mbfDuration(t *testing.T, s *database.PebbleStore, id string) int {
	t.Helper()
	b, err := s.GetBookByID(id)
	require.NoError(t, err)
	require.NotNil(t, b)
	if b.Duration == nil {
		return 0
	}
	return *b.Duration
}

func TestMoveBookFileRows_OmittedDryRunPreviews(t *testing.T) {
	f := newMBFFixture(t)
	before := mbfDuration(t, f.s, f.dst)

	rep, err := t6g5MbfRunHead(t, f.s, mbfParams{Moves: []mbfMove{{RowID: f.ch01, ToBookID: f.dst}}})
	require.NoError(t, err)
	require.True(t, rep.DryRun)
	require.Equal(t, 1, rep.Planned)
	require.Equal(t, 0, rep.Moved)
	r := rep.Moves[0]
	require.Equal(t, mbfStatusPlanned, r.Status)
	require.Equal(t, f.src, r.FromBookID)
	require.Equal(t, 5, r.OldTrack)
	require.Equal(t, 1, r.NewTrack)
	require.True(t, r.SameFolderAsTarget)
	// The fixture's two books share one folder as file_path, as on prod.
	require.Len(t, r.Warnings, 1)
	require.Contains(t, r.Warnings[0], "source book's file_path is this row's folder")

	row, err := f.s.GetBookFileByID(f.src, f.ch01)
	require.NoError(t, err)
	require.NotNil(t, row, "a preview must not move the row")
	require.Equal(t, before, mbfDuration(t, f.s, f.dst))
}

func TestMoveBookFileRows_LiveMovesKeepsHashSetsTrackRecomputesBoth(t *testing.T) {
	f := newMBFFixture(t)
	srcBefore, dstBefore := mbfDuration(t, f.s, f.src), mbfDuration(t, f.s, f.dst)
	require.Equal(t, 854+2330+1000, srcBefore)
	require.Equal(t, 1684+2069, dstBefore)

	live := false
	rep, err := t6g5MbfRunHead(t, f.s, mbfParams{Moves: []mbfMove{{RowID: f.ch01, ToBookID: f.dst}}, DryRunSnake: &live})
	require.NoError(t, err)
	require.False(t, rep.DryRun)
	require.Equal(t, 1, rep.Moved)
	require.Equal(t, 0, rep.Failed)
	require.Equal(t, mbfStatusMoved, rep.Moves[0].Status)

	gone, err := f.s.GetBookFileByID(f.src, f.ch01)
	require.NoError(t, err)
	require.Nil(t, gone, "row must no longer be under the source")
	row, err := f.s.GetBookFileByID(f.dst, f.ch01)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.Equal(t, "hash01", row.FileHash, "the move must keep the row's hash")
	require.Equal(t, 1, row.TrackNumber, "track number comes from the filename")
	require.Equal(t, 854, durtest.Sec(row.Duration))

	require.Equal(t, srcBefore-854, mbfDuration(t, f.s, f.src))
	require.Equal(t, dstBefore+854, mbfDuration(t, f.s, f.dst))
	require.Len(t, rep.After, 2)

	// Nothing was deleted: the source still has its other two rows.
	srcRows, err := f.s.GetBookFiles(f.src)
	require.NoError(t, err)
	require.Len(t, srcRows, 2)
}

func TestMoveBookFileRows_Refusals(t *testing.T) {
	f := newMBFFixture(t)
	// Each case gets its own row: a row named twice is refused as a duplicate
	// before any other check.
	mkSrc := func(id, name string, track int, pid string) {
		require.NoError(t, f.s.CreateBookFile(&database.BookFile{ID: id, BookID: f.src,
			FilePath: mbfDirA + "/" + name, TrackNumber: track, Duration: database.Secs(10), ITunesPersistentID: pid}))
	}
	itunesRow := "01ROWITUNES00000000000000F"
	mkSrc(itunesRow, "Warforged Sorcerer - 04.mp3", 4, "ABCDEF0123456789")
	collide := "01ROWCOLLIDE0000000000000J"
	mkSrc(collide, "03 - Warforged Sorcerer.mp3", 9, "")
	toGone := "01ROWTOGONE00000000000000K"
	mkSrc(toGone, "Warforged Sorcerer - 05.mp3", 5, "")
	pinnedWrong := "01ROWPINNED00000000000000M"
	mkSrc(pinnedWrong, "Warforged Sorcerer - 06.mp3", 6, "")
	gone := "01GONE00000000000000000GGG"
	yes := true
	_, err := f.s.CreateBook(&database.Book{ID: gone, Title: "Gone", FilePath: "/lib/gone", MarkedForDeletion: &yes})
	require.NoError(t, err)

	live := false
	rep, err := t6g5MbfRunHead(t, f.s, mbfParams{Moves: []mbfMove{
		{RowID: f.slantNoTrack, ToBookID: f.dst},
		{RowID: collide, ToBookID: f.dst},
		{RowID: itunesRow, ToBookID: f.dst},
		{RowID: toGone, ToBookID: gone},
		{RowID: f.srcOwn, ToBookID: f.src},
		{RowID: "01NOPE00000000000000000000", ToBookID: f.dst},
		{RowID: pinnedWrong, ToBookID: f.dst, FromBookID: f.dst},
		{RowID: f.ch01, ToBookID: f.dst},
		{RowID: f.ch01, ToBookID: f.dst},
	}, DryRunSnake: &live})
	require.NoError(t, err)

	want := []struct{ status, reasonPrefix string }{
		{mbfStatusRefused, "no track number in filename"},
		{mbfStatusRefused, "target already has track 3"},
		{mbfStatusRefused, "row carries an iTunes link"},
		{mbfStatusRefused, "target book is soft-deleted"},
		{mbfStatusRefused, "row already belongs to the target book"},
		{mbfStatusRefused, "row not found"},
		{mbfStatusRefused, "row not found under book"},
		{mbfStatusMoved, ""},
		{mbfStatusRefused, "row named more than once"},
	}
	require.Len(t, rep.Moves, len(want))
	for i, w := range want {
		require.Equal(t, w.status, rep.Moves[i].Status, "move %d: %+v", i, rep.Moves[i])
		require.Contains(t, rep.Moves[i].Reason, w.reasonPrefix, "move %d", i)
	}
	require.Equal(t, 1, rep.Moved)
	require.Equal(t, 8, rep.Refused)

	// Refused rows stayed where they were.
	for _, id := range []string{f.slantNoTrack, collide, itunesRow, toGone, f.srcOwn, pinnedWrong} {
		row, err := f.s.GetBookFileByID(f.src, id)
		require.NoError(t, err)
		require.NotNil(t, row, "refused row %s must not move", id)
	}
}

// TestMoveBookFileRows_OwnFileWithoutTrackNumber mirrors the two prod rows of
// 2026-12-22 (Swordfish, Little Witches): a single-file book whose only row is
// dead, while a multi-book row holds the record of the file at its own path.
func TestMoveBookFileRows_OwnFileWithoutTrackNumber(t *testing.T) {
	const (
		own     = "/lib/Nuttall/Little Witches/Little Witches.m4b"
		rowID   = "01ROWOWN00000000000000000A"
		otherID = "01ROWOTHER000000000000000B"
		deadID  = "01ROWDEAD0000000000000000C"
		src     = "01SRC0000000000000000000AA"
		dst     = "01DST0000000000000000000BB"
	)
	run := func(t *testing.T, dstPath string, rowMissing, dstRowMissing bool, moves ...mbfMove) (*database.PebbleStore, *mbfReport) {
		t.Helper()
		s := newRepairPebble(t)
		for id, path := range map[string]string{src: "/lib/Nuttall", dst: dstPath} {
			_, err := s.CreateBook(&database.Book{ID: id, Title: id, FilePath: path})
			require.NoError(t, err)
		}
		for _, f := range []database.BookFile{
			{ID: rowID, BookID: src, FilePath: own, TrackNumber: 21, Duration: database.Secs(44074), FileHash: "hashown", Missing: rowMissing},
			{ID: otherID, BookID: src, FilePath: "/lib/Nuttall/The Princess Exile.m4b", TrackNumber: 20, Duration: database.Secs(30000)},
			{ID: deadID, BookID: dst, FilePath: "/lib/Unknown/Little Witches.m4b", TrackNumber: 1, Missing: dstRowMissing},
		} {
			require.NoError(t, s.CreateBookFile(&f))
		}
		live := false
		rep, err := t6g5MbfRunHead(t, s, mbfParams{Moves: moves, DryRunSnake: &live})
		require.NoError(t, err)
		return s, rep
	}
	move := mbfMove{RowID: rowID, ToBookID: dst, FromBookID: src}

	t.Run("moves as track 1 and leaves the dead row", func(t *testing.T) {
		s, rep := run(t, own, false, true, move)
		require.Equal(t, mbfStatusMoved, rep.Moves[0].Status, "%+v", rep.Moves[0])
		require.Contains(t, rep.Moves[0].Warnings[0], deadID)
		row, err := s.GetBookFileByID(dst, rowID)
		require.NoError(t, err)
		require.NotNil(t, row)
		require.Equal(t, 1, row.TrackNumber)
		require.Equal(t, "hashown", row.FileHash)
		dead, err := s.GetBookFileByID(dst, deadID)
		require.NoError(t, err)
		require.NotNil(t, dead)
		require.True(t, dead.Missing)
		require.Equal(t, 44074, mbfDuration(t, s, dst))
		require.Equal(t, 30000, mbfDuration(t, s, src))
	})

	for name, c := range map[string]struct {
		dstPath                   string
		rowMissing, dstRowMissing bool
		reason                    string
	}{
		"target path is another file": {"/lib/Nuttall/Little Witches", false, true, "file_path is not this file"},
		"target has a present row":    {own, false, false, "already has a present row"},
		"the row itself is dead":      {own, true, true, "own file is missing"},
	} {
		t.Run(name, func(t *testing.T) {
			s, rep := run(t, c.dstPath, c.rowMissing, c.dstRowMissing, move)
			require.Equal(t, mbfStatusRefused, rep.Moves[0].Status)
			require.Contains(t, rep.Moves[0].Reason, "no track number in filename")
			require.Contains(t, rep.Moves[0].Reason, c.reason)
			row, err := s.GetBookFileByID(src, rowID)
			require.NoError(t, err)
			require.NotNil(t, row, "a refused row must not move")
		})
	}
}

func TestMoveBookFileRows_EmptyMovesAndBadMode(t *testing.T) {
	f := newMBFFixture(t)
	_, err := t6g5MbfRunHead(t, f.s, mbfParams{})
	require.Error(t, err)

	tr, fa := true, false
	_, err = t6g5MbfRunHead(t, f.s, mbfParams{Moves: []mbfMove{{RowID: f.ch01, ToBookID: f.dst}}, DryRunSnake: &fa, DryRun: &tr})
	require.ErrorContains(t, err, "disagree")
	row, err := f.s.GetBookFileByID(f.src, f.ch01)
	require.NoError(t, err)
	require.NotNil(t, row)
}

func TestMoveBookFileRows_DryRunResolver(t *testing.T) {
	f := false
	got, err := (mbfParams{}).dryRun()
	require.NoError(t, err)
	require.True(t, got, "{} must preview")
	got, err = (mbfParams{DryRunSnake: &f}).dryRun()
	require.NoError(t, err)
	require.False(t, got)
}

func TestTrackFromFilename(t *testing.T) {
	cases := []struct {
		path string
		want int
		ok   bool
	}{
		{"/a/Warforged Sorcerer - 01.mp3", 1, true},
		{"/a/Slant - 87.mp3", 87, true},
		{"/a/01 - Warforged Sorcerer - Kyle Johnson.mp3", 1, true},
		{"/a/1-00-First Search Result.mp3", 0, false},
		{"/a/12.mp3", 12, true},
		{"/a/Slant.mp3", 0, false},
		{"/a/Chapter 00.mp3", 0, false},
		{"/a/Book Two.m4b", 0, false},
	}
	for _, c := range cases {
		got, ok := trackFromFilename(c.path)
		require.Equal(t, c.ok, ok, c.path)
		require.Equal(t, c.want, got, c.path)
	}
}

// A live book whose own file is recorded only on a trashed copy gets the record,
// and put_back_track returns it. The file name ends in a number on purpose: the
// book's only file is track 1 whatever its name says.
func TestMoveBookFileRows_FromTrashedCopyAndBack(t *testing.T) {
	const (
		own     = "/lib/A/Title 2/Title 2.m4b"
		rowID   = "01ROWOWN00000000000000000A"
		deadID  = "01ROWDEAD0000000000000000C"
		trashed = "01SRC0000000000000000000AA"
		live    = "01DST0000000000000000000BB"
	)
	setup := func(t *testing.T, livePath string) *database.PebbleStore {
		t.Helper()
		s := newRepairPebble(t)
		yes := true
		_, err := s.CreateBook(&database.Book{ID: trashed, Title: "Title 2", FilePath: own, MarkedForDeletion: &yes})
		require.NoError(t, err)
		_, err = s.CreateBook(&database.Book{ID: live, Title: "Title 2", FilePath: livePath})
		require.NoError(t, err)
		for _, f := range []database.BookFile{
			{ID: rowID, BookID: trashed, FilePath: own, TrackNumber: 7, Duration: database.Secs(44074), FileHash: "hashown"},
			{ID: deadID, BookID: live, FilePath: "/lib/old/Title 2.m4b", TrackNumber: 1, Missing: true},
		} {
			require.NoError(t, s.CreateBookFile(&f))
		}
		return s
	}
	run := func(t *testing.T, s *database.PebbleStore, mv mbfMove) mbfResult {
		t.Helper()
		dry := false
		rep, err := t6g5MbfRunHead(t, s, mbfParams{Moves: []mbfMove{mv}, DryRunSnake: &dry})
		require.NoError(t, err)
		return rep.Moves[0]
	}
	take := mbfMove{RowID: rowID, ToBookID: live, FromBookID: trashed, TrashedSource: true}

	t.Run("there and back", func(t *testing.T) {
		s := setup(t, own)
		res := run(t, s, take)
		require.Equal(t, mbfStatusMoved, res.Status, "%+v", res)
		require.Equal(t, 7, res.OldTrack)
		row, err := s.GetBookFileByID(live, rowID)
		require.NoError(t, err)
		require.NotNil(t, row)
		require.Equal(t, 1, row.TrackNumber)
		require.Equal(t, 44074, mbfDuration(t, s, live))
		b, err := s.GetBookByID(trashed)
		require.NoError(t, err)
		require.True(t, isSoftDeleted(b), "the copy stays in the trash")

		res = run(t, s, mbfMove{RowID: rowID, ToBookID: trashed, FromBookID: live, PutBackTrack: &res.OldTrack})
		require.Equal(t, mbfStatusMoved, res.Status, "%+v", res)
		row, err = s.GetBookFileByID(trashed, rowID)
		require.NoError(t, err)
		require.NotNil(t, row)
		require.Equal(t, 7, row.TrackNumber)
		require.Equal(t, "hashown", row.FileHash)
	})

	seven := 7
	for name, c := range map[string]struct {
		livePath string
		mv       mbfMove
		reason   string
	}{
		"not asked for":             {own, mbfMove{RowID: rowID, ToBookID: live, FromBookID: trashed}, "source book is soft-deleted"},
		"source not named":          {own, mbfMove{RowID: rowID, ToBookID: live, TrashedSource: true}, "needs from_book_id"},
		"not the target's own file": {"/lib/A/Other.m4b", take, "file_path is not this file"},
		"put back out of the trash": {own, mbfMove{RowID: rowID, ToBookID: live, FromBookID: trashed, PutBackTrack: &seven}, "from a live book back"},
		"both at once": {own, mbfMove{RowID: rowID, ToBookID: live, FromBookID: trashed, TrashedSource: true, PutBackTrack: &seven},
			"do not go together"},
	} {
		t.Run(name, func(t *testing.T) {
			s := setup(t, c.livePath)
			res := run(t, s, c.mv)
			require.Equal(t, mbfStatusRefused, res.Status)
			require.Contains(t, res.Reason, c.reason)
			row, err := s.GetBookFileByID(trashed, rowID)
			require.NoError(t, err)
			require.NotNil(t, row, "a refused row must not move")
		})
	}
}

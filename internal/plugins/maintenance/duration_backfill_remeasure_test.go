// file: internal/plugins/maintenance/duration_backfill_remeasure_test.go
// guid: 4a42f6d2-6471-4de7-ac4a-48fbadc4732a

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
)

// remeasureBook is a non-iTunes book whose one present file stores 100 s and
// measures 200 s.
func remeasureBook(t *testing.T, fingerprintSec float64) (*database.MockStore, database.Book, *int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "01.mp3")
	require.NoError(t, os.WriteFile(path, []byte("audio"), 0o600))
	probes := 0
	orig := durationProbe
	durationProbe = func(context.Context, string) (*mediainfo.MediaInfo, error) {
		probes++
		return &mediainfo.MediaInfo{Duration: 200}, nil
	}
	t.Cleanup(func() { durationProbe = orig })
	return &database.MockStore{GetBookFilesFunc: func(string) ([]database.BookFile, error) {
		return []database.BookFile{{ID: "s1", BookID: "b1", FilePath: path, FileSize: 5_000_000,
			Duration: database.Secs(100), AcoustIDFingerprintDurationSec: fingerprintSec}}, nil
	}}, database.Book{ID: "b1", Duration: new(100)}, &probes
}

func TestDurationRemeasure_ReadsAFileWithAStoredLength(t *testing.T) {
	store, book, probes := remeasureBook(t, 0)

	res := processBookForReextractOpts(t.Context(), store, book, durationBookOpts{}, &readWarnLimiter{})
	require.Zero(t, *probes, "an ordinary run trusts the stored length")
	require.False(t, res.wouldChange)

	res = processBookForReextractOpts(t.Context(), store, book, durationBookOpts{remeasure: true}, &readWarnLimiter{})
	require.Equal(t, 1, *probes)
	require.True(t, res.wouldChange)
	require.Equal(t, 200, res.newDur)
	require.Len(t, res.changedBFs, 1)
	sec, known := res.changedBFs[0].DurationSec()
	require.True(t, known)
	require.Equal(t, 200, sec)
}

// A stored length 1 to 2% off is under the ordinary run's relative floor.
func TestDurationRemeasure_CorrectsASmallRelativeError(t *testing.T) {
	require.False(t, durationBookOpts{}.worthWriting(54_000, 54_800))
	remeasure := durationBookOpts{remeasure: true}
	require.True(t, remeasure.worthWriting(54_000, 54_800))
	require.True(t, remeasure.worthWriting(54_800, 54_000))
	require.False(t, remeasure.worthWriting(54_000, 54_005), "rounding noise is still left alone")
	require.False(t, remeasure.worthWriting(0, 0))

	store, book, _ := remeasureBook(t, 0)
	files, err := store.GetBookFiles("b1")
	require.NoError(t, err)
	files[0].FileSize = 400_000_000 // a plausible size for 15 hours
	files[0].Duration = database.Secs(54_800)
	store.GetBookFilesFunc = func(string) ([]database.BookFile, error) { return files, nil }
	book.Duration = new(54_800)
	durationProbe = func(context.Context, string) (*mediainfo.MediaInfo, error) {
		return &mediainfo.MediaInfo{Duration: 54_000}, nil
	}
	res := processBookForReextractOpts(t.Context(), store, book, durationBookOpts{}, &readWarnLimiter{})
	require.False(t, res.wouldChange)
	res = processBookForReextractOpts(t.Context(), store, book, remeasure, &readWarnLimiter{})
	require.True(t, res.wouldChange)
	require.Equal(t, 54_000, res.newDur)
	require.Len(t, res.changedBFs, 1)
}

func TestDurationRemeasure_AnAgreeingFingerprintDoesNotBlock(t *testing.T) {
	store, book, _ := remeasureBook(t, 201)
	res := processBookForReextractOpts(t.Context(), store, book, durationBookOpts{remeasure: true}, &readWarnLimiter{})
	require.Equal(t, 200, res.newDur)
	require.Zero(t, res.fingerprintDisagrees)
}

func TestDurationRemeasure_ADisagreeingFingerprintLeavesTheRow(t *testing.T) {
	store, book, _ := remeasureBook(t, 100)
	res := processBookForReextractOpts(t.Context(), store, book, durationBookOpts{remeasure: true}, &readWarnLimiter{})
	require.Equal(t, 1, res.fingerprintDisagrees)
	require.Equal(t, 1, res.unresolved, "the book's total must be withheld")
	require.Empty(t, res.changedBFs)
	require.False(t, res.wouldChange)
}

// When the file's own length header is wrong, the fingerprint's length is that
// header's: the frame count wins and corrects both.
func TestDurationRemeasure_AFrameCountCorrectsTheFingerprintsLength(t *testing.T) {
	orig := countMP3
	t.Cleanup(func() { countMP3 = orig })
	countMP3 = func(context.Context, string) (float64, bool, error) { return 200.2, true, nil }

	for _, stored := range []int{100, 200} { // 200: only the fingerprint's length is wrong
		store, book, _ := remeasureBook(t, 2000)
		files, err := store.GetBookFiles("b1")
		require.NoError(t, err)
		files[0].Duration = database.Secs(stored)
		store.GetBookFilesFunc = func(string) ([]database.BookFile, error) { return files, nil }

		res := processBookForReextractOpts(t.Context(), store, book, durationBookOpts{remeasure: true}, &readWarnLimiter{})
		require.Zero(t, res.fingerprintDisagrees)
		require.Zero(t, res.unresolved)
		require.Equal(t, 200, res.newDur)
		rows, fresh := durationRowsUnderLock(store, "b1", res.changedBFs, res.countedBFs)
		require.True(t, fresh)
		require.Len(t, rows, 1)
		sec, _ := rows[0].DurationSec()
		require.Equal(t, 200, sec)
		require.InDelta(t, 200, rows[0].AcoustIDFingerprintDurationSec, 0.01)
	}

	// A count that failed proves nothing about the header.
	countMP3 = func(context.Context, string) (float64, bool, error) { return 0, true, errors.New("read") }
	store, book, _ := remeasureBook(t, 2000)
	res := processBookForReextractOpts(t.Context(), store, book, durationBookOpts{remeasure: true}, &readWarnLimiter{})
	require.Equal(t, 1, res.fingerprintDisagrees)
}

// A row storing another file's size must not turn a right length into
// "milliseconds": 497,356 bytes for a 178,899,819-byte, 23,768 s file.
func TestDurationRemeasure_JudgesTheLengthByTheFilesOwnSize(t *testing.T) {
	store, book, _ := remeasureBook(t, 0)
	files, err := store.GetBookFiles("b1")
	require.NoError(t, err)
	require.NoError(t, os.Truncate(files[0].FilePath, 178_899_819)) // sparse
	files[0].FileSize = 497_356
	files[0].Duration = database.Secs(13)
	book.Duration = new(13)
	store.GetBookFilesFunc = func(string) ([]database.BookFile, error) { return files, nil }
	durationProbe = func(context.Context, string) (*mediainfo.MediaInfo, error) {
		return &mediainfo.MediaInfo{Duration: 23_768}, nil
	}
	res := processBookForReextractOpts(t.Context(), store, book, durationBookOpts{remeasure: true}, &readWarnLimiter{})
	require.Zero(t, res.msFixed)
	require.Equal(t, 23_768, res.newDur)
}

func TestDurationRemeasure_NeedsNamedBooksAndNoOtherScope(t *testing.T) {
	for name, p := range map[string]durationReextractParams{
		"no books":     {Remeasure: true},
		"no remeasure": {OnlyDisagreeing: true},
		"zero rows":    {Remeasure: true, BookIDs: []string{"b1"}, ZeroRowsOnly: true},
		"only missing": {Remeasure: true, BookIDs: []string{"b1"}, OnlyMissingDuration: true},
		"row grain":    {Remeasure: true, BookIDs: []string{"b1"}, Mode: durationModeUnknownRows},
	} {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(p)
			require.NoError(t, err)
			err = New(fakeDeps{store: &database.MockStore{}}).runDurationBackfill(t.Context(), raw, &fakeReporter{})
			require.ErrorContains(t, err, "remeasure")
		})
	}
	require.NoError(t, validateRemeasureParams(durationReextractParams{Remeasure: true, BookIDsSnake: []string{"b1"}}, false))
}

func TestDurationRemeasure_OnlyDisagreeing(t *testing.T) {
	store, book, probes := remeasureBook(t, 0)
	opts := durationBookOpts{remeasure: true, onlyDisagreeing: true}
	book.Duration = new(103) // the record says 100
	res := processBookForReextractOpts(t.Context(), store, book, opts, &readWarnLimiter{})
	require.Zero(t, *probes)
	require.Empty(t, res.changedBFs)

	book.Duration = new(200)
	res = processBookForReextractOpts(t.Context(), store, book, opts, &readWarnLimiter{})
	require.Equal(t, 1, *probes)
	require.Len(t, res.changedBFs, 1)
	require.NoError(t, validateRemeasureParams(durationReextractParams{Remeasure: true, OnlyDisagreeing: true}, false))
}

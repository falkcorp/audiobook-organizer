// file: internal/plugins/maintenance/series_preview_apply_test.go
// guid: c3aed507-8c13-4727-8c37-ee0e8a341035

package maintenance

// series-denumber and series-phantom-repair previews return their report in the
// run's result; only the apply writes it as a file. These run the native
// definitions over one real store, Preview then Live with the same params.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	sdn "github.com/falkcorp/audiobook-organizer/internal/seriesdenumber"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
	"github.com/stretchr/testify/require"
)

// seedDenumberRun seeds three consecutive numbered series, each one book with
// its own title, which is what corroborates a position well enough to apply it.
func seedDenumberRun(t *testing.T, s *database.PebbleStore) {
	t.Helper()
	a := repairAuthor(t, s, "Bruce Wayne")
	for i, title := range []string{"Year One", "The Long Halloween", "Dark Victory"} {
		ser, err := s.CreateSeries(fmt.Sprintf("Dark Knight %d", i+3), &a.ID)
		require.NoError(t, err)
		previewCreateBook(t, s, &database.Book{ID: title, Title: title, FilePath: "/lib/" + title + ".m4b", AuthorID: &a.ID, SeriesID: &ser.ID})
	}
}

func TestSeriesDenumber_PreviewThenApply(t *testing.T) {
	s := newRepairPebble(t)
	root := t.TempDir()
	seedDenumberRun(t, s)
	f := previewFixture{st: s, def: previewG7(t, s, seriesDenumberKind, root, nil)}
	const params = `{"reportPath":"denumber.tsv"}`
	report := filepath.Join(root, ".reports", "denumber.tsv")

	run, err := tryMaintenancePreviewDef(t, f, tasks.ModePreview, params)
	require.NoError(t, err, run.text)
	var preview seriesDenumberResult
	require.NoError(t, json.Unmarshal(run.res, &preview))
	require.NoFileExists(t, report)

	run, err = tryMaintenancePreviewDef(t, f, tasks.ModeLive, params)
	require.NoError(t, err, run.text)
	var applied seriesDenumberResult
	require.NoError(t, json.Unmarshal(run.res, &applied))
	require.False(t, applied.DryRun)
	require.Empty(t, applied.ReportRows, "an apply's report is its files")
	require.Equal(t, report, applied.ReportPath)

	// The apply wrote, before it touched anything, the report the preview showed.
	written, err := os.ReadFile(report)
	require.NoError(t, err)
	require.Equal(t, sdn.RenderReport(preview.ReportRows), string(written))
	require.FileExists(t, report+".applied")

	for i, id := range []string{"Year One", "The Long Halloween", "Dark Victory"} {
		b, err := s.GetBookByID(id)
		require.NoError(t, err)
		require.NotNil(t, b.SeriesID, id)
		ser, err := s.GetSeriesByID(*b.SeriesID)
		require.NoError(t, err)
		require.Equal(t, "Dark Knight", ser.Name, id)
		require.NotNil(t, b.SeriesSequence, id)
		require.Equal(t, i+3, *b.SeriesSequence, id)
	}
}

func TestSeriesPhantomRepair_PreviewThenApply(t *testing.T) {
	s := newRepairPebble(t)
	root := t.TempDir()
	fx := seedSeriesPhantomFixture(t, s)
	f := previewFixture{st: s, def: previewG7(t, s, seriesPhantomRepairKind, root, nil)}
	const params = `{"mode":"null","report_path":"phantom.tsv"}`
	report := filepath.Join(root, ".reports", "phantom.tsv")

	run, err := tryMaintenancePreviewDef(t, f, tasks.ModePreview, params)
	require.NoError(t, err, run.text)
	var preview seriesPhantomRepairResult
	require.NoError(t, json.Unmarshal(run.res, &preview))
	require.NoFileExists(t, report)

	run, err = tryMaintenancePreviewDef(t, f, tasks.ModeLive, params)
	require.NoError(t, err, run.text)
	var applied seriesPhantomRepairResult
	require.NoError(t, json.Unmarshal(run.res, &applied))
	require.Empty(t, applied.ReportRows, "a live repair's report is its file")
	require.Equal(t, report, applied.ReportPath)
	require.Equal(t, preview.Nulled, applied.Nulled)

	written, err := os.ReadFile(report)
	require.NoError(t, err)
	require.Equal(t, renderSeriesPhantomReport(preview.ReportRows), string(written))
	require.Nil(t, seriesIDOf(t, s, fx.live888))
}

// cappedHost is a run host whose store holds n bytes of result.
type cappedHost struct {
	*previewHost
	n int
}

func (h cappedHost) ResultLimit() (int, bool) { return h.n, true }

// A preview's result is the only copy of its report, so one too large to store
// fails the run and says so; core would otherwise drop it.
func TestSeriesPreviews_RefuseAReportTheResultCannotHold(t *testing.T) {
	for kind, seed := range map[tasks.Kind]func(*testing.T, *database.PebbleStore){
		seriesDenumberKind:      seedDenumberRun,
		seriesPhantomRepairKind: func(t *testing.T, s *database.PebbleStore) { seedSeriesPhantomFixture(t, s) },
	} {
		t.Run(string(kind), func(t *testing.T) {
			s := newRepairPebble(t)
			seed(t, s)
			_, task := t6g1Runner(t, previewG7(t, s, kind, t.TempDir(), nil))
			host := &previewHost{
				t6g1Host: &t6g1Host{FakeRun: taskstest.NewFakeRun(context.Background(), kind), mode: tasks.ModePreview, w: &previewGateWriter{mode: tasks.ModePreview}},
				text:     &previewText{},
			}
			_, err := task.Run(tasks.NewRC(cappedHost{previewHost: host, n: 64}), json.RawMessage(nil))
			require.ErrorContains(t, err, "core.storage.max_batch_bytes")
		})
	}
}

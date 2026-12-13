// file: internal/books/claims_test.go
// guid: 7b2e4c96-1f3a-4d85-9c60-5e8a2d7f1b34

package books

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metrics"
	"github.com/falkcorp/mediacore/storage"
)

// TestBooksWritesEveryFamily (05-storage §5S.10, §5S.3.4; COR5-1): on ABO's
// boot, under the strict claims in force, books writes a key of every
// registered family through its store (the family's own key for a bare-key
// family, a key under the prefix otherwise) and deletes it, and writes a
// scan's import-root statistics, with no write refused: no family books
// writes is outside its claims. A family left unclaimed would fail here with
// storage.ErrOutsideKeyspace, and the fix is to claim it, never to widen a
// claim over a foreign range. The families M3, M4 and M5 drain are retired
// claims under the flips (identity since B10g, tasks since the F5-18 switch): a write there is refused with the
// claim's mode, which is what retiring them is for, and the test holds that
// too.
func TestBooksWritesEveryFamily(t *testing.T) {
	c := bootComposed(t, false, nil, nil)
	db := c.store.DB()

	exactKey := map[string]bool{}
	for _, cl := range database.BooksClaims() {
		if cl.Key != "" {
			exactKey[cl.Key] = true
		}
	}
	// A family is retired when a retired claim of the flipped spec covers it:
	// M3's identity families, and with the tasks flip (on for good since the
	// F5-18 switch) M4's operation families and M5's syslog: family. The shared
	// setting: family stays read-write; only its moved rows are retired
	// sub-claims, which do not cover the family.
	retired := map[string]bool{}
	for _, f := range database.KeyFamilies() {
		for _, cl := range flipOn().Manifest().Storage.Claims {
			if cl.Mode == storage.ClaimRetired && cl.Prefix != "" && strings.HasPrefix(f.Prefix, cl.Prefix) {
				retired[f.Prefix] = true
			}
		}
	}
	written, refused := 0, 0
	for _, f := range database.KeyFamilies() {
		if f.Prefix == "c/" || f.Prefix == "m/" {
			continue // core's reserved roots, never books'
		}
		if retired[f.Prefix] {
			assert.ErrorIs(t, db.Set([]byte(f.Prefix+"batman-probe"), []byte("{}"), pebble.Sync), storage.ErrClaimMode,
				"family %q: a cutover step drained it, so the flip retires its claim and a write must be refused", f.Prefix)
			refused++
			continue
		}
		key := f.Prefix + "batman-probe"
		if exactKey[f.Prefix] {
			key = f.Prefix
		}
		prior, closer, err := db.Get([]byte(key))
		var keep []byte
		if err == nil {
			keep = append([]byte(nil), prior...)
			require.NoError(t, closer.Close())
		}
		if !assert.NoError(t, db.Set([]byte(key), []byte("{}"), pebble.Sync), "family %q: write of %q refused", f.Prefix, key) {
			continue
		}
		written++
		if keep != nil {
			require.NoError(t, db.Set([]byte(key), keep, pebble.Sync))
		} else {
			require.NoError(t, db.Delete([]byte(key), pebble.Sync), "family %q: delete of %q refused", f.Prefix, key)
		}
	}
	assert.Positive(t, refused, "no registered family is retired: the identity flip's claims are gone")
	for p := range retired {
		assert.True(t, slices.ContainsFunc(database.KeyFamilies(), func(f database.KeyFamily) bool { return strings.HasPrefix(p, f.Prefix) }),
			"M3 drains %q, which no registered key family covers", p)
	}
	assert.Greater(t, written, 200, "the family registry is far smaller than 05-storage §5S.9.1's table: the test proves little")

	// A scan's import-root statistics write: the import root is books' root
	// in core.library.roots and its statistics its rootscan:<root ID> row
	// (R19), written through the roots service the module installed at boot.
	svc := roots.Installed()
	require.NotNil(t, svc, "the booted module installs books' import-root service")
	ctx := context.Background()
	batcave := t.TempDir()
	_, err := svc.AllowedPath(filepath.Join(batcave, "book.m4b"))
	require.ErrorIs(t, err, roots.ErrPathNotAllowed, "the directory is outside every root before it is added")
	ip, err := svc.Add(ctx, roots.TestActor, batcave, "Batcave", true)
	require.NoError(t, err, "adding an import root outside every root was refused (R23: the root being added defines scope)")
	_, err = svc.AllowedPath(filepath.Join(batcave, "book.m4b"))
	require.NoError(t, err, "a path under the added import root is in books' scope on the booted module")
	now := time.Now().UTC()
	require.NoError(t, svc.RecordScan(ctx, ip.ID, 42, now), "a scan's import-root statistics write was refused")
	got, err := svc.ByID(ctx, ip.ID)
	require.NoError(t, err)
	assert.Equal(t, 42, got.BookCount)
	require.NoError(t, svc.Remove(ctx, roots.TestActor, ip.ID))
}

// pebbleMetricNames is every pebble_* family internal/metrics exports for a
// store (05-metrics), a snapshot of the names: a rename fails here.
var pebbleMetricNames = []string{
	"block_cache_bytes", "block_cache_blocks", "read_amplification", "l0_files", "l0_sublevels",
	"compaction_debt_bytes", "compactions_in_progress", "compaction_in_progress_bytes", "memtable_bytes",
	"memtables", "wal_bytes", "wal_physical_bytes", "wal_files", "disk_usage_bytes",
	"block_cache_hits_total", "block_cache_misses_total", "filter_hits_total", "filter_misses_total", "compactions_total",
	"level_bytes", "level_files", "level_write_amplification",
	"level_bytes_in_total", "level_bytes_flushed_total", "level_bytes_compacted_total",
}

// TestPebbleMetricNamesKeptOnABOsBoot (R1-23 STOP condition: a Pebble metric
// family changes name): on the store core opened, the main store's pebble_*
// families keep their names and their store="main" series, sampled from
// core's engine through the admin surface Attach hands books.
func TestPebbleMetricNamesKeptOnABOsBoot(t *testing.T) {
	bootComposed(t, false, nil, nil)
	reg := prometheus.NewRegistry()
	require.NoError(t, metrics.Register(reg))
	fams, err := reg.Gather()
	require.NoError(t, err)
	mainSeries := map[string]int{}
	for _, f := range fams {
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "store" && l.GetValue() == metrics.PebbleStoreMain {
					mainSeries[f.GetName()]++
				}
			}
		}
	}
	for _, n := range pebbleMetricNames {
		assert.Positive(t, mainSeries["audiobook_organizer_pebble_"+n], "no store=main series of audiobook_organizer_pebble_%s", n)
	}
}

// TestTaskSideRecordsWriteOnTheFlippedStore: the per-run results, state blobs
// and summaries the jobs still keep (op_result:, opstate:, opsummary: before
// the tasks flip retired those claims) are written and read back on the
// flipped store. On prod fa4c6451 every metadata candidate-fetch result row,
// the backfill-file-hashes chunk journal and the metadata-upgrade sweep cursor
// were refused with the retired claim's mode.
func TestTaskSideRecordsWriteOnTheFlippedStore(t *testing.T) {
	c := bootComposed(t, false, nil, nil)
	s := c.store

	const run = "01M9DJNG830Q8WT25PSZKAETGN"
	require.NoError(t, s.SaveOperationState(run, []byte(`{"phase":"hash"}`)), "run state")
	require.NoError(t, s.SaveOperationState(run+":params", []byte(`{"version":1}`)), "chunk journal")
	require.NoError(t, s.SaveOperationState("metabatch:metadata-upgrade-cursor", []byte(`"b42"`)), "upgrade sweep cursor")
	got, err := s.GetOperationState(run + ":params")
	require.NoError(t, err)
	assert.JSONEq(t, `{"version":1}`, string(got))
	require.NoError(t, s.DeleteOperationState(run))
	for _, id := range []string{run, run + ":params"} {
		got, err = s.GetOperationState(id)
		require.NoError(t, err)
		assert.Nil(t, got, "DeleteOperationState left %q", id)
	}

	for _, book := range []string{"b1", "b2"} {
		require.NoError(t, s.CreateOperationResult(&database.OperationResult{OperationID: run, BookID: book, Status: "matched", ResultJSON: `{}`}), "result row for %s", book)
	}
	results, err := s.GetOperationResults(run)
	require.NoError(t, err)
	assert.Len(t, results, 2)
	page, total, err := s.GetOperationResultsPage(run, 1, 1)
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	assert.Len(t, page, 1)

	require.NoError(t, s.SaveOperationSummaryLog(&database.OperationSummaryLog{ID: run, Type: "backfill-file-hashes", Status: "completed", CreatedAt: time.Now()}))
	sum, err := s.GetOperationSummaryLog(run)
	require.NoError(t, err)
	require.NotNil(t, sum)
	assert.Equal(t, "completed", sum.Status)
	all, err := s.ListOperationSummaryLogs(10, 0)
	require.NoError(t, err)
	assert.True(t, slices.ContainsFunc(all, func(l database.OperationSummaryLog) bool { return l.ID == run }))
}

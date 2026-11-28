// file: internal/maintenance/jobs/bulk_deluge_import_result_test.go
// version: 0.1.0
// guid: 91c4e0b7-3a58-4f2d-9d6e-0b8a75c3d1f4
// last-edited: 2026-11-28

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
)

// bdiSeededRun is what bdiSeedLibraryScale built: the pending files by kind.
type bdiSeededRun struct {
	importable, collisions, protected int
}

// bdiSeedLibraryScale seeds a pending list larger than the Result's per-status
// cap in every direction the cap matters: importable files (more than the cap),
// files whose destination already holds other bytes (they FAIL, more than the
// cap), and two files under a protected prefix. Names are Batman fixtures.
func bdiSeedLibraryScale(t *testing.T, root string, ps *database.PebbleStore) bdiSeededRun {
	t.Helper()
	seeded := bdiSeededRun{importable: resultItemCap + 20, collisions: resultItemCap + 10, protected: 2}
	srcDir, protDir := t.TempDir(), t.TempDir()
	config.SetForTest(func(c *config.Config) { c.ProtectedPaths = []string{protDir} })
	book, err := ps.CreateBook(&database.Book{Title: "The Long Halloween", FilePath: srcDir})
	require.NoError(t, err)
	n := 0
	add := func(dir, name string) {
		n++
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("audio-"+name), 0o644))
		require.NoError(t, ps.CreateBookFile(&database.BookFile{BookID: book.ID, FilePath: path, DelugeHash: fmt.Sprintf("%040d", n)}))
	}
	for i := range seeded.importable {
		add(srcDir, fmt.Sprintf("holly-%03d.mp3", i))
	}
	for i := range seeded.collisions {
		name := fmt.Sprintf("falcone-%03d.mp3", i)
		// The library already holds other bytes at the destination: the live
		// run refuses the file with an error.
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("someone else's bytes"), 0o644))
		add(srcDir, name)
	}
	for i := range seeded.protected {
		add(protDir, fmt.Sprintf("itunes-%03d.mp3", i))
	}
	return seeded
}

// bdiRunResult runs the job and returns its saved Result decoded.
func bdiRunResult(t *testing.T, store maintenance.JobStore, dryRun bool) (res bdiResult, runErr error) {
	t.Helper()
	var saved any
	ctx := maintenance.WithOperationID(context.Background(), bdiOpID)
	ctx = maintenance.WithResultSetter(ctx, func(v any) error { saved = v; return nil })
	runErr = (&bulkDelugeImportJob{}).Run(ctx, store, &bdiReporter{}, dryRun)
	require.NotNil(t, saved, "the job saved no Result")
	raw, err := json.Marshal(saved)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &res))
	return res, runErr
}

// TestBulkDelugeImportJob_ResultCountsAreExactAndFailuresSurviveTheCap: the
// live run at library scale. Totals are exact per status whatever the cap cut;
// the Result states the cap and how many items each status omitted; and the
// failures (more of them than the cap) and the protected files are listed in
// full and FIRST, with the capped imports after them. No op_result row exists.
func TestBulkDelugeImportJob_ResultCountsAreExactAndFailuresSurviveTheCap(t *testing.T) {
	root, ps, store := bdiPebbleWorld(t)
	seeded := bdiSeedLibraryScale(t, root, ps)
	pending := seeded.importable + seeded.collisions + seeded.protected

	res, err := bdiRunResult(t, store, false)
	require.NoError(t, err)
	require.Empty(t, store.results, "the job wrote op_result rows")

	d := res.Detail
	require.Equal(t, pending, res.Pending)
	require.Equal(t, 250, d.ItemCapPerStatus, "the Result states the cap")
	require.Equal(t, []string{bdiStatusError, bdiStatusProtected}, d.ListedInFull)
	require.Equal(t, seeded.importable, d.Totals[bdiStatusImported], "totals are counted, not read off the capped list")
	require.Equal(t, seeded.collisions, d.Totals[bdiStatusError])
	require.Equal(t, seeded.protected, d.Totals[bdiStatusProtected])
	require.Equal(t, 0, d.Totals[bdiStatusInPlace])
	require.Equal(t, seeded.importable-resultItemCap, d.Omitted[bdiStatusImported], "omission is stated per status")
	require.Equal(t, 0, d.Omitted[bdiStatusError], "failures are never cut")
	require.Equal(t, 0, d.Omitted[bdiStatusProtected], "protected files are never cut")

	// Failures first (all of them, though they outnumber the cap), then
	// protected, then the capped imports.
	want := seeded.collisions + seeded.protected + resultItemCap
	require.Len(t, d.Items, want)
	for i, it := range d.Items {
		switch {
		case i < seeded.collisions:
			require.Equal(t, bdiStatusError, it.Status, "item %d: a failure must come before every success", i)
			require.Contains(t, it.Error, "already exists with different content")
		case i < seeded.collisions+seeded.protected:
			require.Equal(t, bdiStatusProtected, it.Status, "item %d", i)
			require.NotEmpty(t, it.Reason, "a protected file names why it was left pending")
		default:
			require.Equal(t, bdiStatusImported, it.Status, "item %d", i)
		}
		require.NotEmpty(t, it.Path)
		require.NotEmpty(t, it.FileID)
	}
}

// TestBulkDelugeImportJob_PreviewResultKeepsProtectedFirstAndStatesTheOmission:
// the dry run's plan at the same scale. Every file the live run would copy is
// one would_import total; the list is cut at the cap with the omission stated;
// the protected files are listed first.
func TestBulkDelugeImportJob_PreviewResultKeepsProtectedFirstAndStatesTheOmission(t *testing.T) {
	root, ps, store := bdiPebbleWorld(t)
	seeded := bdiSeedLibraryScale(t, root, ps)
	copies := seeded.importable + seeded.collisions // a preview does not see the collisions

	res, err := bdiRunResult(t, store, true)
	require.NoError(t, err)
	require.Empty(t, store.results, "the job wrote op_result rows")
	d := res.Detail
	require.True(t, res.DryRun)
	require.Equal(t, copies, d.Totals[bdiStatusWouldImport])
	require.Equal(t, seeded.protected, d.Totals[bdiStatusProtected])
	require.Equal(t, copies-resultItemCap, d.Omitted[bdiStatusWouldImport])
	require.Equal(t, 0, d.Omitted[bdiStatusProtected])
	require.Len(t, d.Items, seeded.protected+resultItemCap)
	for i := range seeded.protected {
		require.Equal(t, bdiStatusProtected, d.Items[i].Status, "item %d", i)
		require.Equal(t, bdiStatusProtected, d.Items[i].Action)
	}
	for _, it := range d.Items[seeded.protected:] {
		require.Equal(t, bdiStatusWouldImport, it.Status)
	}
}

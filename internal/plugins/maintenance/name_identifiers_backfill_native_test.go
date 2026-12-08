// file: internal/plugins/maintenance/name_identifiers_backfill_native_test.go
// version: 1.0.0
// guid: 6c1f0d2a-8b47-4e39-a5d1-3f92e07b6c18
// last-edited: 2026-12-07

package maintenance

import (
	"encoding/json"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
)

func nidNativeDef(t *testing.T, s *database.PebbleStore) tasks.Definition {
	t.Helper()
	return g7DefByKind(t, newT6G7Deps(G7Inputs{Reads: s, Writes: s}), nameIdentifiersBackfillKind)
}

func runNidNative(t *testing.T, def tasks.Definition, mode tasks.Mode, w tasks.Writer, params string) (nameIdentifiersBackfillResult, error) {
	t.Helper()
	h, err := runT6G7Kind(t, def, mode, w, params)
	var res nameIdentifiersBackfillResult
	if h != nil && len(h.result) > 0 {
		require.NoError(t, json.Unmarshal(h.result, &res))
	}
	return res, err
}

func TestNameIdentifiersBackfillNative_PreviewWritesNothing(t *testing.T) {
	s := newRepairPebble(t)
	b := nidMake(t, s, nidBook{title: "Batman: Hush", folder: "Hush", files: []string{"Hush " + nidASIN1 + ".m4b"}})
	nidMake(t, s, nidBook{title: "No Ids", folder: "NoIds", files: []string{"plain.m4b"}})
	def := nidNativeDef(t, s)
	w := writertest.New(def, tasks.ModePreview)
	res, err := runNidNative(t, def, tasks.ModePreview, w, "")
	require.NoError(t, err)
	require.True(t, res.DryRun)
	require.EqualValues(t, 2, res.Scanned)
	require.EqualValues(t, 1, res.WouldWrite)
	require.EqualValues(t, 1, res.NoIdentifiers)
	require.Equal(t, []string{b.ID}, res.SampleBookIDs)
	require.Empty(t, w.Writes(), "a Preview run reached the writer")
	require.True(t, nameIdentUnset(nidBookOf(t, s, b.ID).NameIdentifiers), "a Preview run stored identifiers")
}

func TestNameIdentifiersBackfillNative_LiveWritesThroughTheGateAndRepeatsAsANoop(t *testing.T) {
	s := newRepairPebble(t)
	b := nidMake(t, s, nidBook{title: "Batman: Hush", folder: "Hush", files: []string{"Hush " + nidASIN1 + ".m4b"}})
	def := nidNativeDef(t, s)
	w := writertest.New(def, tasks.ModeLive)
	params := `{"book_ids":["` + b.ID + `"]}`
	res, err := runNidNative(t, def, tasks.ModeLive, w, params)
	require.NoError(t, err)
	require.False(t, res.DryRun)
	require.EqualValues(t, 1, res.Written)
	require.Empty(t, w.Refusals(), "a write outside the declared Effects")
	require.Len(t, w.Writes(), 1, "one gated write per book written")
	got := nidBookOf(t, s, b.ID).NameIdentifiers
	require.NotNil(t, got)
	require.Equal(t, nidASIN1, got.ASIN)

	again, err := runNidNative(t, def, tasks.ModeLive, writertest.New(def, tasks.ModeLive), params)
	require.NoError(t, err)
	require.Zero(t, again.Written, "a repeat run rewrote a filled book")
	require.EqualValues(t, 1, again.AlreadyEqual)
}

func TestNameIdentifiersBackfillNative_LiveNeedsBookIDs(t *testing.T) {
	s := newRepairPebble(t)
	nidMake(t, s, nidBook{title: "Batman: Hush", folder: "Hush", files: []string{"Hush " + nidASIN1 + ".m4b"}})
	def := nidNativeDef(t, s)
	w := writertest.New(def, tasks.ModeLive)
	_, err := runNidNative(t, def, tasks.ModeLive, w, "")
	require.ErrorContains(t, err, "explicit book_ids")
	require.Empty(t, w.Writes())
}

func TestNameIdentifiersBackfillNative_RefusesAModeKey(t *testing.T) {
	s := newRepairPebble(t)
	def := nidNativeDef(t, s)
	w := writertest.New(def, tasks.ModeLive)
	_, err := runNidNative(t, def, tasks.ModeLive, w, `{"dry_run":false,"book_ids":["x"]}`)
	require.ErrorContains(t, err, "dry_run")
	require.Empty(t, w.Writes())
}

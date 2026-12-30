// file: internal/server/job_summaries_test.go
// guid: 8bf16639-7792-4188-a409-66922ad41a71

package server

import (
	"context"
	"log/slog"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/aiscan"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	metadatahandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/metadata"
)

func TestJobSummaryPhrases(t *testing.T) {
	for _, tc := range []struct{ got, want string }{
		{reclassifiedAuthorSummary(3), "3 books updated after moving an author to narrators"},
		{metadataFetchRunSummary(4, 3, 2, 0), "4 matches found, 3 without matches, 2 skipped, 0 errors"},
		{metadataRefreshRunSummary(2, 84), "2 of 84 books have incomplete metadata"},
		{metadataRefreshRunSummary(0, 3), "3 books checked, none missing metadata"},
		{writeBackRunSummary(84, 0, 0), "84 books written, 0 failed, 0 skipped"},
		{catalogHarvestOpRunSummary(2, 3), "2 of 3 author catalogs processed"},
		{collectionRefreshOpRunSummary(2, 3, 4, 5), "2 collections refreshed, 3 unchanged, 4 skipped, 5 failed"},
		{identificationAdvanceOpRunSummary(2), "2 books processed for identification"},
		{identificationAdvanceOpRunSummary(0), "no books waiting for identification"},
		{librarySizeRefreshOpRunSummary(2, 3), "2 bytes in the library, 3 in import folders"},
		{pendingWriteSummary(pendingCheckpoint{Written: 3, Failed: 1, Unfinished: 2}, 1, "a library scan is on"), "3 books written, 2 left alone or only partly written, 1 failed, 1 being listened to; stopped because a library scan is on"},
		{pendingWriteSummary(pendingCheckpoint{}, 0, ""), "no pending metadata writes"},
		{folderAutoscanOpRunSummary(2, 1), "2 audio files found in the folder, 1 new or changed queued for processing"},
		{folderAutoscanOpRunSummary(0, 0), "no audio files found in the folder"},
		{metadataCandidateOpRunSummary(2, 3), "2 of 3 books checked for metadata matches"},
		{aiOpsRunSummary(2, 3), "2 review actions applied, 3 errors"},
		{batchSaveOpRunSummary(2, 3, 4, 5), "2 books written, 3 organized, 4 skipped, 5 failed"},
		{bulkApplyPreviewRunSummary(2, 3, 4, 5), "2 would apply, 3 blocked, 4 skipped, 5 without a match"},
		{duplicatesOpsRunSummary(2, 3), "2 of 3 series merged"},
		{authorMergeRunSummary(2, 3), "2 of 3 authors merged"},
		{resolveAuthorRunSummary(2, 3, 4), "2 of 3 books resolved, 4 unresolved"},
		{libraryAiParseOpRunSummary(scanner.AIPhaseSummary{BooksParsed: 2, BooksDiscarded: 3}), "2 books parsed, 3 discarded"},
		{libraryAiParseOpRunSummary(scanner.AIPhaseSummary{BooksOwed: 4, BooksDropped: 1}), "0 books parsed, 0 discarded, 4 still waiting for an answer, 1 given up"},
		{openlibraryOpsRunSummary(2), "2 Open Library files downloaded"},
		{openlibraryOpsRunSummary(0), "no files selected for download"},
	} {
		if tc.got != tc.want {
			t.Errorf("summary = %q, want %q", tc.got, tc.want)
		}
	}
}

type summaryScanWriter struct{}

func (summaryScanWriter) RunAIAuthorScan(context.Context, int, aiscan.ProgressSink) error { return nil }

type summarySeriesStore struct{}

func (summarySeriesStore) GetSeriesByID(int) (*database.Series, error) {
	return &database.Series{Name: "Dune"}, nil
}

type summaryRefusalStore struct{ batchApplyRefusalsResetStore }

func (summaryRefusalStore) GetRaw(string) ([]byte, error) { return nil, nil }

type summaryPruner struct{ t7ActivityWriter }

func (summaryPruner) PruneSeries(context.Context, string, operations.ProgressReporter) error {
	return nil
}

type summaryImporter struct{}

func (summaryImporter) EnsureOLStore(string) error { return nil }
func (summaryImporter) ImportOLDumps(context.Context, operations.ProgressReporter, string, []string) error {
	return nil
}

// summaryAIParser is an AI parse with no book waiting for an answer.
type summaryAIParser struct{}

func (summaryAIParser) ParseBooks(context.Context, []scanner.AIParseCandidate, logger.Logger) (scanner.AIPhaseSummary, error) {
	return scanner.AIPhaseSummary{Owed: true}, nil
}

func TestServerSummaryPaths(t *testing.T) {
	var got string
	env := t7Env{Summary: func(msg string) { got = msg }, Log: func(slog.Level, string, ...slog.Attr) {}}
	check := func(err error, want string) {
		t.Helper()
		if err != nil || got != want {
			t.Errorf("summary = %q, want %q, err = %v", got, want, err)
		}
		got = ""
	}
	check(seriesPruneCore(t.Context(), seriesPruneEnv{t7Env: env, Writer: summaryPruner{}}), "checked series for unused entries")
	check(olImportCore(t.Context(), olImportOpParams{}, olImportEnv{t7Env: env, Writer: summaryImporter{}}), "imported Open Library data")
	check(aiAuthorScanCore(t.Context(), aiAuthorScanParams{ScanID: 1}, aiAuthorScanEnv{t7Env: env, Writer: summaryScanWriter{}}), "checked author names for possible duplicates")
	check(seriesRenameCore(seriesRenameOpParams{SeriesID: 1, Name: "Dune"}, seriesRenameEnv{t7Env: env, Store: summarySeriesStore{}}), "series already has that name, nothing to do")
	check(whenScannedCore(t.Context(), applyWhenScannedOpID, metadatahandler.QueuedApply{BookID: "b"}, acceptsApplyKind, whenScannedEnv{t7Env: env, Live: func() (bool, error) { return false, nil }}), "preview only, queued change would apply after the scan")
	check(batchApplyRefusalsResetCore(t.Context(), batchApplyRefusalsResetNativeParams{BookIDs: []string{"b"}}, batchApplyRefusalsResetEnv{t7Env: env, Store: summaryRefusalStore{}}), "no remembered refusals to clear")
	check(libraryAIParseCore(t.Context(), libraryAIParseParams{}, libraryAIParseEnv{t7Env: env, Writer: summaryAIParser{}}), "no books to parse")
	if err := aiAuthorScanCore(t.Context(), aiAuthorScanParams{}, aiAuthorScanEnv{t7Env: env}); err == nil || got != "" {
		t.Errorf("failed scan summary %q, err %v", got, err)
	}
}

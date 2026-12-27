// file: internal/scanner/ai_parse_enqueue_scan_test.go
// guid: 003dfb63-62eb-4147-8fbe-d3580d984034

package scanner

import (
	"context"
	"errors"
	"sync"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/stretchr/testify/require"
)

// TestProcessBooksParallelQueuesAICandidatesInsteadOfParsingInline is the test
// that covers the actual behaviour change, and it exists because its absence was
// measured rather than guessed.
//
// The unit tests around enqueueAIParse and library.ai-parse all pass against a
// ProcessBooksParallel that ignores the queue entirely: a mutant replacing the
// call site's enqueue with a hard-coded ErrAIParseEnqueueUnavailable -- i.e. the
// whole feature reverted to inline parsing -- survived the FULL scanner suite on
// 2026-08-24. Every one of those tests calls enqueueAIParse directly. Nothing
// asserted the scan calls it at all.
//
// The base URL points at a closed port on purpose. If the scan regresses to
// inline parsing the batch phase reaches for the LLM and gets nothing, which is
// the production symptom; the assertion below is what turns that into a failure
// rather than a slow no-op.
func TestProcessBooksParallelQueuesAICandidatesInsteadOfParsingInline(t *testing.T) {

	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	origStore := database.GetGlobalStore()
	database.SetGlobalStore(store)
	SetStore(store)
	t.Cleanup(func() { database.SetGlobalStore(origStore); SetStore(nil) })

	oldExts := config.Get().SupportedExtensions
	oldAI := config.Get().EnableAIParsing
	oldBackend := config.Get().AIBackend
	t.Cleanup(func() {
		config.SetForTest(func(c *config.Config) {
			c.SupportedExtensions = oldExts
			c.EnableAIParsing = oldAI
			c.AIBackend = oldBackend
		})
	})
	config.SetForTest(func(c *config.Config) {
		c.SupportedExtensions = []string{".mp3"}
		c.EnableAIParsing = true
		c.AIBackend.LLMMode = config.AIBackendModeLocal
		c.AIBackend.LocalBaseURL = "http://127.0.0.1:1"
		c.AIBackend.LocalLLMModel = "test-model"
	})
	installUnreachableAIParser(t)

	dir := t.TempDir()
	segs := writeReadableSegments(t, dir, "part01.mp3", "already-known.mp3")

	oldSaver := saveBook
	t.Cleanup(func() { saveBook = oldSaver })
	// The fake saver gives every book its one book_file row, because the scan
	// cache is keyed on book_file rows rather than book rows: a book with no file
	// row has no cache entry at all, so BOTH assertions below would pass
	// vacuously -- the candidate would read as "not stamped" simply because
	// nothing could ever stamp it. Both books must be STAMPABLE for the
	// withheld-stamp assertion to mean anything.
	//
	// This is also the production shape. A genuinely single-file book gets its row
	// from ensureSingleFileBookFile (or, for rows predating that, the scan-cache
	// backfill); createBookFilesForBook is never called for one.
	saveBook = func(_ context.Context, book *Book) (*ownershipSkip, error) {
		if existing, err := store.GetBookByFilePath(book.FilePath); err == nil && existing != nil {
			return nil, nil
		}
		created, err := store.CreateBook(&database.Book{FilePath: book.FilePath, Title: book.Title})
		if err != nil {
			return nil, err
		}
		book.createdRowID = created.ID // as the real save does for a new book
		return nil, store.CreateBookFile(&database.BookFile{
			BookID: created.ID, FilePath: created.FilePath, TrackNumber: 1,
		})
	}

	var queued []AIParseCandidate
	withEnqueueHook(t, func(_ context.Context, batch []AIParseCandidate) error {
		queued = append(queued, batch...)
		return nil
	})

	// The KNOWN-GOOD TWIN. This row already carries a title and an author, which
	// closes the AI nomination gate, so this book is NOT a candidate and the scan
	// must stamp it normally. Without it the cache assertion below cannot tell
	// "the stamp was correctly withheld" from "the query never finds anything" --
	// which is exactly how the first version of this test passed against a mutant
	// that stamped every book.
	authorID, err := resolveAuthorID("A Known Author")
	require.NoError(t, err)
	require.NotNil(t, authorID)
	twin, err := store.CreateBook(&database.Book{
		FilePath: segs[1],
		Title:    "Already Known",
		AuthorID: authorID,
	})
	require.NoError(t, err)
	// The twin needs its file row for the same reason as above: it is the control
	// that proves the cache query can see a stamp at all.
	require.NoError(t, store.CreateBookFile(&database.BookFile{
		BookID: twin.ID, FilePath: segs[1], TrackNumber: 1,
	}))

	// Series is empty and the store has no prior row carrying title+author, so
	// the FIRST book is nominated as an AI candidate.
	books := []Book{
		{FilePath: segs[0], Format: ".mp3", Title: "A Book Without A Series"},
		{FilePath: segs[1], Format: ".mp3", Title: "Already Known", Author: "A Known Author"},
	}
	require.NoError(t, ProcessBooksParallel(t.Context(), books, 1, nil, nil))

	require.Lenf(t, queued, 1,
		"the scan did not hand its AI candidate to the queue; it parsed inline and blocked on the LLM")
	require.Equal(t, segs[0], queued[0].FilePath)
	require.NotEmpty(t, queued[0].ID,
		"the candidate must carry its row ID; the path does not survive organize's in-place rename")

	// And the scan must NOT have stamped the scan cache for it.
	//
	// This is the mechanism the op's ResumeDrop policy rests on. The stamp means
	// "fully processed, skip next time", and classifySkipFile returns BEFORE the
	// AI nomination check -- so a book stamped here is never re-nominated no
	// matter how empty its fields are. Stamping a book whose parse has only been
	// PROMISED turns every dropped, aborted or cancelled batch into permanent
	// silent loss. The AI phase writes this stamp instead, once a parse has
	// actually been attempted.
	// GetScanCacheMap is keyed by FILE PATH, not by row ID -- see
	// database/pebble_store_scancache.go. Keying this lookup on the ID is how the
	// first version of this assertion passed against the mutant it was written to
	// kill: the lookup found nothing whatever the code did.
	cache, err := store.GetScanCacheMap()
	require.NoError(t, err)

	_, twinStamped := cache[segs[1]]
	require.Truef(t, twinStamped,
		"the known-good twin was not stamped either, so the assertion below proves "+
			"nothing about the candidate -- this query cannot see a stamp at all. cache=%v", cache)

	_, stamped := cache[segs[0]]
	require.False(t, stamped,
		"the scan stamped the scan cache for a book whose AI parse has only been queued; "+
			"a dropped batch would now be unrecoverable and the next scan would skip the file")
}

// TestProcessBooksParallelReportsFailedInlineAIPhase is the SF-02 regression
// test: an inline AI-parse phase (the queue unavailable, so
// ErrAIParseEnqueueUnavailable drives scanner.go's runAIBatchPhase call at
// its first call site) that aborts against a dead backend must reach the
// caller through onAIPhaseWarning, not disappear the way the queued AIPhaseSummary
// used to before AIPhaseSummary.ReportTo existed.
//
// It must ALSO keep returning a nil error: the whole point of SF-02 is that a
// dead LLM does not get to fail an otherwise-good scan chunk (service.go:455
// and folder_autoscan_op.go both treat a non-nil error here as the chunk/op
// having failed outright), so the callback is the only acceptable channel.
func TestProcessBooksParallelReportsFailedInlineAIPhase(t *testing.T) {

	store, cleanup := setupPebbleStore(t)
	defer cleanup()
	origStore := database.GetGlobalStore()
	database.SetGlobalStore(store)
	SetStore(store)
	t.Cleanup(func() { database.SetGlobalStore(origStore); SetStore(nil) })

	oldExts := config.Get().SupportedExtensions
	oldAI := config.Get().EnableAIParsing
	oldBackend := config.Get().AIBackend
	t.Cleanup(func() {
		config.SetForTest(func(c *config.Config) {
			c.SupportedExtensions = oldExts
			c.EnableAIParsing = oldAI
			c.AIBackend = oldBackend
		})
	})
	config.SetForTest(func(c *config.Config) {
		c.SupportedExtensions = []string{".mp3"}
		c.EnableAIParsing = true
		c.AIBackend.LLMMode = config.AIBackendModeLocal
	})
	// Closed port: the batch call fails fast (connection refused) rather than
	// timing out, the same fixture TestProcessBooksParallelQueuesAICandidatesInsteadOfParsingInline
	// above uses to force a real failure without a fake parser.
	config.SetForTest(func(c *config.Config) {
		c.AIBackend.LocalBaseURL = "http://127.0.0.1:1"
		c.AIBackend.LocalLLMModel = "test-model"
	})
	installUnreachableAIParser(t)

	// No enqueue hook wired: enqueueAIParse returns ErrAIParseEnqueueUnavailable
	// (the "no queue has been wired" default), which is what drives the inline
	// runAIBatchPhase call this test targets rather than the queued path.
	withEnqueueHook(t, nil)

	dir := t.TempDir()
	segs := writeReadableSegments(t, dir, "part01.mp3")

	oldSaver := saveBook
	t.Cleanup(func() { saveBook = oldSaver })
	saveBook = func(_ context.Context, book *Book) (*ownershipSkip, error) {
		if existing, err := store.GetBookByFilePath(book.FilePath); err == nil && existing != nil {
			return nil, nil
		}
		created, err := store.CreateBook(&database.Book{FilePath: book.FilePath, Title: book.Title})
		if err != nil {
			return nil, err
		}
		book.createdRowID = created.ID // as the real save does for a new book
		return nil, store.CreateBookFile(&database.BookFile{
			BookID: created.ID, FilePath: created.FilePath, TrackNumber: 1,
		})
	}

	// Author and Series both empty: same nomination shape as the KNOWN-GOOD
	// candidate in the test above, so this book is an AI candidate.
	books := []Book{
		{FilePath: segs[0], Format: ".mp3", Title: "A Book Without A Series"},
	}

	var mu sync.Mutex
	var warnings []string
	onWarn := func(msg string) {
		mu.Lock()
		defer mu.Unlock()
		warnings = append(warnings, msg)
	}

	err := ProcessBooksParallel(t.Context(), books, 1, nil, nil, onWarn)
	require.NoError(t, err, "a fully-aborted inline AI-parse phase must not fail the scan chunk")

	mu.Lock()
	defer mu.Unlock()
	require.NotEmptyf(t, warnings,
		"SF-02: a fully-aborted inline AI-parse phase produced no warning at all -- "+
			"the scan chunk reports success with no trace the AI phase ever ran, let alone failed")
	require.Contains(t, warnings[0], "ai parse summary:",
		"the first warning line must be the AIPhaseSummary verdict (see AIPhaseSummary.String)")
}

// installUnreachableAIParser installs an enabled AI layer whose every call
// fails as a closed port does: a scan that regresses to inline parsing reaches
// for it and gets nothing, which is the production symptom.
func installUnreachableAIParser(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { SetAIParser(nil) })
	SetAIParser(&enabledParser{on: true, journalCountingParser: journalCountingParser{
		err: &integrations.Error{Op: "generate", Class: integrations.ClassTransient, Err: errors.New("dial tcp 127.0.0.1:1: connection refused")},
	}})
}

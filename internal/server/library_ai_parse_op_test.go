// file: internal/server/library_ai_parse_op_test.go
// version: 1.5.2
// guid: 32147e60-f02b-47a1-8b05-cf56ca320f50
// last-edited: 2026-12-07

package server

import (
	"context"
	"encoding/json"
	"github.com/falkcorp/audiobook-organizer/internal/opreport"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dbmocks "github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// aiParseTestReg builds a registry backed by a mock store. RegisterOp persists
// the definition row, so the store cannot be nil.
func aiParseTestReg(t *testing.T) *opsregistry.Registry {
	t.Helper()
	// Run the op with NO scanner store, whatever an earlier test left behind.
	// NewServer installs its store as the scanner package's global, and a
	// test that builds a server and closes its store without unsetting it
	// hands this op a closed PebbleStore: the AI phase reads the give-up
	// markers through it before the first batch, and panics "pebble: closed".
	// With no store, the phase's store reads are no-ops.
	scanner.SetStore(nil)
	t.Cleanup(func() { scanner.SetStore(nil) })
	m := dbmocks.NewMockStore(t)
	m.EXPECT().UpsertOpDefinitionV2(mock.Anything).Return(nil).Maybe()
	return opsregistry.New(m, slog.New(slog.DiscardHandler), 1, nil)
}

// restoreEnqueueHook guards the rest of the package's tests from the process
// global this registration writes.
func restoreEnqueueHook(t *testing.T) {
	t.Helper()
	prev := scanner.SetEnqueueAIParse(nil)
	t.Cleanup(func() { scanner.SetEnqueueAIParse(prev) })
}

// TestLibraryAIParseOpWiresTheScannerHookForTheServersOwnRegistry is the other
// half of the gate in RegisterLibraryAIParseOp.
//
// op_params_decode_test.go proves the hook is NOT written for a foreign
// registry. Without this test that gate could be inverted, or made
// unconditionally false, and the only symptom would be scans quietly going back
// to blocking on the LLM -- which no existing test observes.
func TestLibraryAIParseOpWiresTheScannerHookForTheServersOwnRegistry(t *testing.T) {
	restoreEnqueueHook(t)

	reg := aiParseTestReg(t)
	s := &Server{opRegistry: reg}
	require.NoError(t, s.RegisterLibraryAIParseOp(reg))

	require.True(t, scanner.EnqueueAIParseWired(),
		"the scan has no way to queue AI parsing and will block on the LLM inline")
}

func TestLibraryAIParseOpSkipsWiringForAForeignRegistry(t *testing.T) {
	restoreEnqueueHook(t)

	// A zero-value Server, as the params-decode contract table uses.
	require.NoError(t, (&Server{}).RegisterLibraryAIParseOp(aiParseTestReg(t)))

	require.False(t, scanner.EnqueueAIParseWired(),
		"registering against a throwaway registry left the live hook pointing at it")
}

// TestLibraryAIParseOpQueuesRatherThanSerializingWithTheScan pins the two
// scheduling properties the op exists for.
func TestLibraryAIParseOpQueuesRatherThanSerializingWithTheScan(t *testing.T) {
	restoreEnqueueHook(t)

	reg := aiParseTestReg(t)
	require.NoError(t, (&Server{opRegistry: reg}).RegisterLibraryAIParseOp(reg))

	def, ok := reg.Def("library.ai-parse")
	require.True(t, ok, "library.ai-parse was not registered")

	// Its own key: sharing "library.scan" would make AI parsing block the next
	// scan, which is the coupling this op removes.
	require.Equal(t, "library.ai-parse", def.ConcurrencyKey)

	// DedupeQueuedRuns must stay false. The registry reuses an active op's ID
	// instead of queueing when this is set, so a scan that enqueued several
	// batches would have every batch after the first collapse into the first
	// one -- silently dropping most of the candidates.
	require.False(t, def.DedupeQueuedRuns,
		"batches would collapse into the first active op instead of queueing behind it")

	// ResumeRequeue (ResumeDrop until 2026-12-07): an interrupted batch re-runs
	// from the start with the same candidates. Its writes only fill empty fields,
	// so the re-run is idempotent; the cost is repeat LLM requests for the books
	// the cut-off batch already finished. Dropping lost work: a book organize has
	// titled since closes the nomination gate and would not come back.
	require.Equal(t, opsregistry.ResumeRequeue, def.ResumePolicy)
}

// TestLibraryAIParseOpAcceptsAnEmptyBatchWithoutFailing covers the batch that
// arrives with nothing to do -- it must not fail the operation.
func TestLibraryAIParseOpAcceptsAnEmptyBatchWithoutFailing(t *testing.T) {
	restoreEnqueueHook(t)

	reg := aiParseTestReg(t)
	require.NoError(t, (&Server{opRegistry: reg}).RegisterLibraryAIParseOp(reg))
	def, ok := reg.Def("library.ai-parse")
	require.True(t, ok)

	require.NoError(t, def.Run(context.Background(), []byte(`{"books":[]}`), &aiParseStubReporter{}))
}

// aiParseStubReporter records the progress messages it is given.
type aiParseStubReporter struct {
	opreport.Reporter
	mu       sync.Mutex
	messages []string
	logs     []string
}

func (r *aiParseStubReporter) UpdateProgress(_, _ int, message string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.messages = append(r.messages, message)
	return nil
}

// Log records what the op writes into the OPERATION record, as opposed to the
// process log. The distinction is the whole point of the summary reporting: the
// AI phase's own failures are log.Warn + nil return, so without reporter.Log an
// aborted run finishes green with the evidence only in journalctl.
func (r *aiParseStubReporter) Log(_ slog.Level, message string, _ ...slog.Attr) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.logs = append(r.logs, message)
	return nil
}

func (r *aiParseStubReporter) logged() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.logs...)
}

func (r *aiParseStubReporter) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.messages...)
}

// TestLibraryAIParseOpReportsPerBatchProgressToTheReporter guards the op against
// the registry watchdog.
//
// runAIBatchPhase stamps progress per LLM batch through log.UpdateProgress. If
// the op hands it a bare logger.New instead of a reporter-backed one, those
// stamps go to stdout and the registry never sees them -- and the watchdog
// cancels an op that reports nothing for ProgressTimeout. A 200-book batch is
// ~10 LLM calls of up to 30s each, comfortably past it. This phase already
// caused exactly that failure once: it is why library.scan could finish its
// whole file walk and still be canceled for inactivity.
//
// The backend points at a closed port, so the batch fails fast. That is fine --
// the stamp under test is emitted BEFORE the call, deliberately, for this reason.
func TestLibraryAIParseOpReportsPerBatchProgressToTheReporter(t *testing.T) {
	restoreEnqueueHook(t)

	oldAI := config.Get().EnableAIParsing
	oldBackend := config.Get().AIBackend
	t.Cleanup(func() {
		config.SetForTest(func(c *config.Config) {
			c.EnableAIParsing = oldAI
			c.AIBackend = oldBackend
		})
	})
	config.SetForTest(func(c *config.Config) {
		c.EnableAIParsing = true
		c.AIBackend.LLMMode = config.AIBackendModeLocal
		c.AIBackend.LocalBaseURL = "http://127.0.0.1:1"
		c.AIBackend.LocalLLMModel = "test-model"
	})

	reg := aiParseTestReg(t)
	require.NoError(t, (&Server{opRegistry: reg}).RegisterLibraryAIParseOp(reg))
	def, ok := reg.Def("library.ai-parse")
	require.True(t, ok)

	rep := &aiParseStubReporter{}
	runErr := def.Run(context.Background(),
		[]byte(`{"books":[{"id":"bk1","file_path":"/lib/a.m4b"}]}`), rep)

	// The backend is a closed port, so the one batch failed and the run must be
	// recorded as FAILED. This assertion was require.NoError until 2026-09-08,
	// which is precisely the defect: a single-batch run whose only batch fails
	// sets neither AbortedPermanent nor AbortedThreshold, so the op returned nil
	// and the Activity page showed COMPLETED with a full green bar -- dozens of
	// rows in a row, all of them lying.
	require.Error(t, runErr,
		"a run whose only batch failed reported success; it will render as COMPLETED with a green bar")
	require.Contains(t, runErr.Error(), "batch failure",
		"the failure gives no indication of what went wrong: %v", runErr)

	var sawBatch bool
	for _, m := range rep.seen() {
		if strings.Contains(m, "AI parsing batch") {
			sawBatch = true
		}
	}
	require.True(t, sawBatch,
		"per-batch progress never reached the reporter; the watchdog will cancel long batches. seen=%v", rep.seen())

	// The same run must leave a truthful summary in the OPERATION record.
	//
	// The backend is a closed port, so every batch failed. Before this, the op
	// finished by stamping "Parsed 1 filename(s)" regardless -- because every
	// failure inside the AI phase is a log.Warn and a nil return, and
	// LoggerFromReporter only forwards UpdateProgress, so the warnings went to
	// the process log. A wedged LLM produced a green operation claiming it had
	// parsed everything.
	var sawSummary bool
	for _, m := range rep.logged() {
		if strings.Contains(m, "ai parse summary:") && strings.Contains(m, "batch failure") {
			sawSummary = true
		}
	}
	require.True(t, sawSummary,
		"the operation record has no summary of what actually happened; a failed run is indistinguishable from a clean one. logged=%v", rep.logged())

	// And it must say WHICH book was in the failed batch and WHAT the backend
	// said. Both facts exist at the failure site in ai_batch_phase.go and used
	// to be thrown away into log.Warn, which LoggerFromReporter does not
	// forward -- so the operation record carried a failure count and nothing
	// that could be acted on.
	logged := strings.Join(rep.logged(), "\n")
	require.Contains(t, logged, "a.m4b",
		"the operation record does not name the book(s) in the failed batch. logged=%v", rep.logged())
	require.Contains(t, logged, "connection refused",
		"the operation record does not say why the batch failed. logged=%v", rep.logged())

	// And nothing may claim a parse that did not happen.
	for _, m := range rep.seen() {
		require.NotContains(t, m, "Parsed 1 filename(s)",
			"the op reported a fabricated success count after every batch failed")
	}
}

// TestLibraryAIParseOpReportsDiscardedRowsNotAFullyGreenParse is the 2026-09-09
// prod probe: three book IDs that do not exist. The LLM parses all three, the
// saver finds no row for any of them and returns ("", nil), and the operation
// used to log "3/3 book(s) parsed ... 0 save failure(s)" with nothing written.
//
// The run is not a failure (a row deleted or merged under a queued batch is
// legitimate) so the op returns nil, but the operation record must say 0 parsed
// / 3 discarded at WARN level, name the books, and carry the confidence tally.
func TestLibraryAIParseOpReportsDiscardedRowsNotAFullyGreenParse(t *testing.T) {
	restoreEnqueueHook(t)

	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content := `{"results":[` +
			`{"title":"Year One","author":"Bruce Wayne","confidence":"high"},` +
			`{"title":"The Long Halloween","author":"Jeph Loeb","confidence":"medium"},` +
			`{"title":"Knightfall","author":"Doug Moench","confidence":"low"}]}`
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-test", "object": "chat.completion", "created": 1, "model": "test-model",
			"choices": []map[string]any{{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": content},
			}},
		})
	}))
	t.Cleanup(llm.Close)

	oldAI := config.Get().EnableAIParsing
	oldBackend := config.Get().AIBackend
	t.Cleanup(func() {
		config.SetForTest(func(c *config.Config) {
			c.EnableAIParsing = oldAI
			c.AIBackend = oldBackend
		})
	})
	config.SetForTest(func(c *config.Config) {
		c.EnableAIParsing = true
		c.AIBackend.LLMMode = config.AIBackendModeLocal
		c.AIBackend.LocalBaseURL = llm.URL
		c.AIBackend.LocalLLMModel = "test-model"
	})

	reg := aiParseTestReg(t)
	// After aiParseTestReg, which clears the scanner store: this test needs a
	// real one so the saver can look the (nonexistent) rows up.
	store, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { scanner.SetStore(nil); _ = store.Close() })
	scanner.SetStore(store)

	require.NoError(t, (&Server{opRegistry: reg}).RegisterLibraryAIParseOp(reg))
	def, ok := reg.Def("library.ai-parse")
	require.True(t, ok)

	rep := &aiParseStubReporter{}
	runErr := def.Run(context.Background(), []byte(`{"books":[`+
		`{"id":"no-such-book-1","file_path":"/lib/gotham-1.m4b"},`+
		`{"id":"no-such-book-2","file_path":"/lib/gotham-2.m4b"},`+
		`{"id":"no-such-book-3","file_path":"/lib/gotham-3.m4b"}]}`), rep)
	require.NoError(t, runErr, "discarded rows are a warning, not a failed operation")

	logged := strings.Join(rep.logged(), "\n")
	require.Contains(t, logged, "0/3 book(s) parsed")
	require.Contains(t, logged, "3 discarded")
	require.NotContains(t, logged, "3/3 book(s) parsed")
	require.Contains(t, logged, "gotham-2.m4b", "the discarded books must be named in the operation record")
}

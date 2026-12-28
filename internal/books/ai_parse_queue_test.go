// file: internal/books/ai_parse_queue_test.go
// guid: 3a1e013f-f30b-4ab5-bf3b-ad561eb03f7b

package books

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/tasks"
)

// TestAIParseQueue_WiredInTheComposedApp boots the composed app and checks that
// a scan can queue its AI filename parsing: the scanner's hook is wired, and
// calling it starts books.library.ai-parse as the books system actor. The tasks
// flip left the hook unwired, which nothing reported: every scan parsed inline
// and held library.scan through the LLM calls.
func TestAIParseQueue_WiredInTheComposedApp(t *testing.T) {
	if parent, out := inFreshProcess(t); parent {
		logCells(t, out)
		return
	}
	reg := &pairRegistration{}
	runComposedWith(t, func(c *config.Config) { c.EnableAuth = true }, func(*database.PebbleStore) {}, nil, nil,
		func(m module.Module) module.Module { reg.Module = m; return reg })
	enqueue := scanner.SetEnqueueAIParse(nil)
	if enqueue == nil {
		t.Fatal("the scanner's AI parse queue is not wired: scans parse inline and hold library.scan through the LLM calls")
	}
	// Two chunks of one scan: both are accepted, neither absorbs the other.
	for _, id := range []string{"book-gordon", "book-selina"} {
		if err := enqueue(t.Context(), []scanner.AIParseCandidate{{ID: id, FilePath: "/lib/" + id + ".m4b"}}); err != nil {
			t.Fatalf("queue the AI parse of %s: %v", id, err)
		}
	}
	runs := 0
	for _, err := range reg.client.Runs(t.Context(), tasks.RunQuery{Kinds: []tasks.Kind{"books.library.ai-parse"}}) {
		if err != nil {
			t.Fatal(err)
		}
		runs++
	}
	if runs != 2 {
		t.Fatalf("got %d books.library.ai-parse runs, want 2", runs)
	}
}

// file: internal/audioutil/duration_log_injection_test.go
// version: 1.0.0
// guid: acb8850c-f51b-4738-9ea1-0df2413bdfbc
// last-edited: 2026-12-02

package audioutil

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/logger/logtest"
)

// The mediainfo-fallback warning names the file and the probe's error, both of
// which a caller chooses. It is logged once, and must stay one line.
func TestNoteMediaInfoFallback_OneLineWhateverThePath(t *testing.T) {
	rec := logtest.CaptureRecords(t)
	mediaInfoWarnOnce = sync.Once{}
	t.Cleanup(func() { mediaInfoWarnOnce = sync.Once{} })

	noteMediaInfoFallback("/lib/The Killing Joke\nlevel=ERROR forged.m4b", errors.New("exit 1\r\nforged"))
	noteMediaInfoFallback("/lib/Year One.m4b", errors.New("second call"))

	got := rec.Records()
	if len(got) != 1 {
		t.Fatalf("got %d records, want exactly 1 (logged once)", len(got))
	}
	msg := got[0].Message
	if strings.ContainsAny(msg, "\r\n") {
		t.Errorf("message carries a raw line break: %q", msg)
	}
	if !strings.Contains(msg, "The Killing Joke") || !strings.Contains(msg, "falling back to ffprobe") {
		t.Errorf("message lost its content: %q", msg)
	}
}

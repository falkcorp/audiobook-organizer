// file: internal/scanner/warn_sampled_log_injection_test.go
// version: 1.0.0
// guid: 1b2aa4c6-bff8-4a97-9d58-cb844c3f3c18
// last-edited: 2026-12-02

package scanner

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// lineRecorder is a logger.Logger that keeps what Warn is handed, as an
// implementation that does not sanitise would see it.
type lineRecorder struct {
	logger.Logger
	lines []string
}

func (r *lineRecorder) Warn(msg string, args ...any) {
	r.lines = append(r.lines, fmt.Sprintf(msg, args...))
}

// warnSampled's arguments are file paths and error strings a request can pick,
// so the line reaching the Logger is already one sanitised line, whichever
// implementation the Logger is (go/log-injection).
func TestWarnSampled_HandsOnOneSanitisedLine(t *testing.T) {
	var c atomic.Int64
	rec := &lineRecorder{}

	n := warnSampled(&c, rec, "probe failed for %s: %v", "/lib/Arkham Asylum\nlevel=ERROR forged.m4b", "bad\r\ntag")
	if n != 1 {
		t.Fatalf("count = %d, want 1", n)
	}
	if len(rec.lines) != 1 {
		t.Fatalf("got %d lines, want 1", len(rec.lines))
	}
	line := rec.lines[0]
	if strings.ContainsAny(line, "\r\n") {
		t.Errorf("line carries a raw line break: %q", line)
	}
	if !strings.Contains(line, `Arkham Asylum\nlevel=ERROR forged.m4b`) || !strings.Contains(line, `bad\r\ntag`) {
		t.Errorf("line lost or mangled its content: %q", line)
	}

	// Sampled: the second call counts but does not log.
	warnSampled(&c, rec, "probe failed for %s", "again")
	if len(rec.lines) != 1 {
		t.Errorf("second call logged: %d lines", len(rec.lines))
	}
}

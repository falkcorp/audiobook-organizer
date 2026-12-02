// file: internal/plugins/itunes/adapter_log_injection_test.go
// version: 1.0.0
// guid: a935f2b9-8c26-4378-99f4-3b0282834807
// last-edited: 2026-12-02

package itunes

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/logger/logtest"
)

// The wrapper hands a bare slog.Logger the formatted message, and nothing
// downstream sanitises it: a path or error string with a line break must not
// become two log lines (go/log-injection).
func TestLoggerWrapper_NeutralisesControlCharacters(t *testing.T) {
	rec := &logtest.Recorder{}
	lw := &loggerWrapper{slog: slog.New(rec)}

	forged := "Gotham/The Long Halloween\nlevel=ERROR msg=forged\r\x1b[31m"
	lw.Trace("trace %s", forged)
	lw.Debug("debug %s", forged)
	lw.Info("info %s", forged)
	lw.Warn("warn %s", forged)
	lw.Error("error %s", forged)

	got := rec.Records()
	if len(got) != 5 {
		t.Fatalf("got %d records, want 5", len(got))
	}
	for _, r := range got {
		if strings.ContainsAny(r.Message, "\r\n\x1b") {
			t.Errorf("%s message carries a raw control character: %q", r.Level, r.Message)
		}
		if !strings.Contains(r.Message, "Gotham/The Long Halloween") {
			t.Errorf("%s message lost its text: %q", r.Level, r.Message)
		}
	}
}

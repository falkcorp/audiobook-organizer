// file: internal/metadata/folder_parser_log_injection_test.go
// version: 1.0.0
// guid: 291657dd-e98c-40f1-a25a-738e1b8c444c
// last-edited: 2026-12-02

package metadata_test

import (
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/logger/logtest"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// The folder parser logs the path it is given, and the folder import takes that
// path from a request. A path with a line break must not forge a log line.
func TestExtractMetadataFromFolder_LogsStayOneLine(t *testing.T) {
	rec := logtest.CaptureRecords(t)

	path := "/lib/Bruce Wayne/Gotham Central\nlevel=ERROR msg=forged/Gotham Central - Half a Life"
	if _, err := metadata.ExtractMetadataFromFolderWith(path, metadata.NameEvidence{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var parsed int
	for _, r := range rec.Records() {
		if strings.ContainsAny(r.Message, "\r\n") {
			t.Errorf("a log message carries a raw line break: %q", r.Message)
		}
		if strings.Contains(r.Message, "folder_parser parsing path segments") {
			parsed++
			if !strings.Contains(r.Message, "Gotham Central") {
				t.Errorf("the parse line lost the path: %q", r.Message)
			}
		}
	}
	if parsed != 1 {
		t.Errorf("got %d parse lines, want 1", parsed)
	}
}

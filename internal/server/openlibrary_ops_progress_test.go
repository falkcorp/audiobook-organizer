// file: internal/server/openlibrary_ops_progress_test.go
// version: 1.0.0
// guid: 8e2b4c71-5d39-4a06-b1f8-3c9e7a20d564
// last-edited: 2026-12-06

package server

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/openlibrary"
)

// fakeOLDownloader drives the progress callback the way the real downloader
// does, with a fixed byte trace per dump type.
type fakeOLDownloader struct{ calls int }

func (f *fakeOLDownloader) DownloadOLDump(dumpType, _ string, progress openlibrary.ProgressFunc) error {
	f.calls++
	progress("downloading", 1<<30, 4<<30)
	progress("downloading", 2<<30, 4<<30)
	progress("verifying", 4<<30, 4<<30)
	return nil
}

// The registry's watchdog cancels an op that reports no progress for 5 minutes.
// openlibrary.download used to report only between dump types, so a full
// download was always cancelled during editions (prod, 2026-12-06). The core
// must forward the downloader's byte progress to the op.
func TestOLDownloadCoreForwardsByteProgress(t *testing.T) {
	var msgs []string
	env := olDownloadEnv{
		t7Env: t7Env{
			Live:     true,
			Log:      func(slog.Level, string, ...slog.Attr) {},
			Progress: func(_, _ int, msg string) { msgs = append(msgs, msg) },
		},
		Writer: &fakeOLDownloader{},
	}

	require.NoError(t, olDownloadCore(olDownloadOpParams{Types: []string{"editions"}, TargetDir: t.TempDir()}, env))

	// Throttled to one report per olProgressEvery, so the first byte report gets
	// through and the rest within the same instant are dropped.
	var byteReports []string
	for _, m := range msgs {
		if strings.HasPrefix(m, "Downloading editions:") || strings.HasPrefix(m, "Verifying editions:") {
			byteReports = append(byteReports, m)
		}
	}
	assert.Equal(t, []string{"Downloading editions: 1.0 / 4.0 GB (25%)"}, byteReports)
}

func TestOLProgressMessage(t *testing.T) {
	assert.Equal(t, "Verifying works: 2.0 / 4.0 GB (50%)", olProgressMessage("works", "verifying", 2<<30, 4<<30))
	assert.Equal(t, "Downloading authors: 1.5 GB", olProgressMessage("authors", "downloading", 3<<29, -1))
}

// file: internal/server/covers_refusal_log_test.go
// guid: 1f6a9c52-3b8e-4d07-9a1c-5e2b7f40c6d3

package server

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/covers"
)

// A dead cover link logs at info and a failing host at warn, each naming the
// host and status only. Not parallel: it swaps the process default logger.
func TestLogCoverSourceRefusal(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	for status, level := range map[int]string{
		http.StatusNotFound:           "level=INFO",
		http.StatusGone:               "level=INFO",
		http.StatusTooManyRequests:    "level=WARN",
		http.StatusServiceUnavailable: "level=WARN",
	} {
		var buf bytes.Buffer
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		logCoverSourceRefusal(context.Background(), covers.SourceRefusal{Host: "covers.example.test", Status: status})
		require.Contains(t, buf.String(), level, "status %d", status)
		require.Contains(t, buf.String(), "host=covers.example.test", "status %d", status)
	}
}

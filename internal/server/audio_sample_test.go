// file: internal/server/audio_sample_test.go
// guid: 7a4f84ae-50fb-43ce-81b2-fbf64bb349ae

package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audio"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
)

// getSample asks a real HTTP server for a clip of path.
func getSample(t *testing.T, path string) (*http.Response, []byte) {
	t.Helper()
	s := &Server{store: &database.MockStore{GetBookByIDFunc: func(id string) (*database.Book, error) {
		return &database.Book{ID: id, Title: "Hush", FilePath: path}, nil
	}}}
	r := gin.New()
	r.GET("/audiobooks/:id/sample", s.handleAudioSample)
	srv := httptest.NewServer(r)
	defer srv.Close()
	resp, err := srv.Client().Get(srv.URL + "/audiobooks/b1/sample?start=1&duration=2")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, body
}

// The time limit was 120 nanoseconds, so every clip came back empty. With only
// that fixed, the clip was sent over and over until the limit ended it.
func TestAudioSample_SendsTheClipOnce(t *testing.T) {
	ffmpeg := tooltest.Require(t, "ffmpeg")
	path := filepath.Join(t.TempDir(), "hush.mp3")
	out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi",
		"-i", "sine=frequency=440:duration=5", "-c:a", "libmp3lame", path).CombinedOutput()
	require.NoError(t, err, string(out))
	var want bytes.Buffer
	require.NoError(t, audio.ExtractSample(context.Background(), &audio.SampleRequest{FilePath: path, Start: 1, Duration: 2}, want.Write))
	require.NotZero(t, want.Len())

	resp, body := getSample(t, path)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "audio/mpeg", resp.Header.Get("Content-Type"))
	require.True(t, bytes.Equal(want.Bytes(), body), "got %d bytes, want one clip of %d", len(body), want.Len())
}

func TestAudioSample_UnreadableFileIsAnError(t *testing.T) {
	tooltest.Require(t, "ffmpeg")
	resp, _ := getSample(t, filepath.Join(t.TempDir(), "gone.mp3"))
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Content-Type"), "application/json")
}

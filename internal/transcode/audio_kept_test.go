// file: internal/transcode/audio_kept_test.go
// guid: f77b9012-0532-4710-97f9-fe7fd4556c39

package transcode

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audioutil"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
)

// The merged M4B becomes the book's main version, so one that lost audio must
// not be published.
func TestTranscode_DoesNotPublishAnOutputThatLostAudio(t *testing.T) {
	tooltest.RequireAll(t, "ffmpeg", "ffprobe")
	real, err := exec.LookPath("ffmpeg")
	require.NoError(t, err)
	dir := t.TempDir()
	one, two := filepath.Join(dir, "1.mp3"), filepath.Join(dir, "2.mp3")
	tooltest.WriteSilentAudio(t, one, 8)
	tooltest.WriteSilentAudio(t, two, 8)

	out, err := runTranscode(t, "whole", one, one, two)
	require.NoError(t, err)
	require.FileExists(t, out)

	fakeFFmpegOnly(t, "exec "+real+" -t 9 \"$@\"")
	_, err = runTranscode(t, "short", one, one, two)
	require.ErrorIs(t, err, audioutil.ErrAudioLost)
	m4bs, err := filepath.Glob(filepath.Join(dir, "*.m4b"))
	require.NoError(t, err)
	require.Equal(t, []string{out}, m4bs, "only the whole output may be left")
}

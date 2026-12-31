// file: internal/metadata/taglib_concurrent_test.go
// guid: 57ff2f86-65cc-41f6-8627-ce1a430cee0f

//go:build native_taglib

package metadata

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

const firstReadEnv = "TAGLIB_FIRST_READ_FILE"

// TestFirstTagReadsAtOnce starts the process many times and has several workers
// make its first tag reads together. TagLib filled its MP4 name tables on that
// first read, and about one start in forty crashed with SIGSEGV.
func TestFirstTagReadsAtOnce(t *testing.T) {
	if path := os.Getenv(firstReadEnv); path != "" {
		readTogether(t, path)
		return
	}
	require.True(t, fillTagTables(), "TagLib refused the M4A that fills its tables")
	if testing.Short() {
		t.Skip("starts the test binary many times")
	}
	path := filepath.Join(t.TempDir(), "a.m4b")
	out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "anullsrc=r=22050:cl=mono",
		"-t", "1", "-metadata", "title=T", "-metadata", "artist=A", "-metadata", "genre=G", "-f", "mp4", path).CombinedOutput()
	if err != nil {
		t.Skipf("no ffmpeg to make a file with: %v %s", err, out)
	}
	for i := range 150 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFirstTagReadsAtOnce$")
		cmd.Env = append(os.Environ(), firstReadEnv+"="+path)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "start %d: %s", i, fmt.Sprintf("%.2000s", out))
	}
}

func readTogether(t *testing.T, path string) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 16)
	for i := range errs {
		wg.Go(func() {
			<-start
			_, errs[i] = readTagsWithTaglib(path)
		})
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
}

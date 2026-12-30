// file: internal/testutil/quickprobe/quickprobe.go
// guid: e395e383-1fe6-4323-8740-85a303a7c323

// Package quickprobe makes ffprobe answer at once for the placeholder audio
// files tests write.
//
// A scan probes every file it sees, and a scanner fixture is hundreds of files
// holding a few bytes of text. The real ffprobe takes about 45 ms to start and
// then rejects each one; internal/scanner's suite ran it about 4,400 times that
// way and spent most of its time there (2026-12-30).
package quickprobe

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// script answers for a placeholder the way ffprobe does (exit 1, its message
// on stderr) and hands every other call to the real binary unchanged. A file is
// a placeholder when its bytes cannot be sound in any container the app reads:
// no 0xFF (every MPEG and AAC frame starts with one) and none of the tags MP4,
// WAV, Ogg and FLAC files carry. Above about 64 KiB ffprobe takes any .mp3 on
// its name and reports no length, so bigger files are never judged here. Only the
// three extensions the fixtures use are judged; ffprobe accepts any text at all
// as .flac.
const script = `#!/bin/sh
for last; do :; done
case "$last" in
*.mp3 | *.m4a | *.m4b)
	if [ -f "$last" ] && [ -r "$last" ] && [ "$(wc -c <"$last")" -le 32768 ] &&
		! LC_ALL=C grep -aq -e "$(printf '\377')" -e moov -e RIFF -e OggS -e fLaC "$last"; then
		echo "$last: Invalid data found when processing input" >&2
		exit 1
	fi
	;;
esac
exec '%s' "$@"
`

// Install puts the stand-in ahead of ffprobe on PATH for the whole test binary
// and returns a function that removes it. Call it from TestMain. On a machine
// with no ffprobe it does nothing, so tests that skip without the tool still
// skip.
func Install() (restore func(), err error) {
	nothing := func() {}
	if runtime.GOOS == "windows" {
		return nothing, nil
	}
	found, err := exec.LookPath("ffprobe")
	if err != nil {
		return nothing, nil
	}
	target, err := filepath.Abs(found)
	if err != nil {
		return nothing, err
	}
	if strings.Contains(target, "'") {
		return nothing, nil
	}
	dir, err := os.MkdirTemp("", "quickprobe-")
	if err != nil {
		return nothing, err
	}
	body := fmt.Sprintf(script, target)
	if err := os.WriteFile(filepath.Join(dir, "ffprobe"), []byte(body), 0o755); err != nil {
		_ = os.RemoveAll(dir)
		return nothing, err
	}
	oldPath := os.Getenv("PATH")
	if err := os.Setenv("PATH", dir+string(os.PathListSeparator)+oldPath); err != nil {
		_ = os.RemoveAll(dir)
		return nothing, err
	}
	return func() {
		_ = os.Setenv("PATH", oldPath)
		_ = os.RemoveAll(dir)
	}, nil
}

// file: internal/transcribe/local_runner.go
// guid: 5bcbe1c0-1188-42b7-8728-e77d6a8f0ffc

package transcribe

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// LocalRunner is the Runner of books' whisper_local adapter
// (internal/books/adapters/whisper.Runner, F7-09): HEAD's local_process
// protocol, the uv/openai-whisper subprocess TranscribeBatchOpts falls back to
// when no remote endpoint is configured (runLocalUV). It is an OOM-prone last
// resort that loads the model for every call, which is why the adapter runs
// one clip at a time.
//
// The zero value is ready to use.
type LocalRunner struct {
	// run and lookUV are test seams; nil means runLocalUV and resolveUVBin.
	run    func(ctx context.Context, jobs map[string]string) (map[string]BatchResult, error)
	lookUV func() string
}

// Model is the model the subprocess loads (localWhisperModel).
func (LocalRunner) Model() string { return localWhisperModel }

// Check reports whether the uv launcher the subprocess needs is present,
// without starting it: resolveUVBin's choice must be an executable file.
func (r LocalRunner) Check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	look := r.lookUV
	if look == nil {
		look = resolveUVBin
	}
	bin := look()
	if !filepath.IsAbs(bin) {
		p, err := exec.LookPath(bin)
		if err != nil {
			return fmt.Errorf("the uv launcher is not installed: %w", err)
		}
		bin = p
	}
	fi, err := os.Stat(bin)
	if err != nil {
		return fmt.Errorf("the uv launcher %s: %w", bin, err)
	}
	if fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("the uv launcher %s is not an executable file", bin)
	}
	return nil
}

// localRunnerJob is the job key of the one clip a LocalRunner call decodes.
const localRunnerJob = "clip"

// errLocalNoText is a decode that returned neither text nor an error.
var errLocalNoText = errors.New("the local whisper run returned no result for the clip")

// Transcribe decodes the WAV at wavPath with the subprocess and returns its
// text. A per-clip error the script reports is returned as an error; an empty
// transcript is not one (silence is an answer).
func (r LocalRunner) Transcribe(ctx context.Context, wavPath string) (string, error) {
	run := r.run
	if run == nil {
		run = runLocalUV
	}
	res, err := run(ctx, map[string]string{localRunnerJob: wavPath})
	if err != nil {
		return "", err
	}
	got, ok := res[localRunnerJob]
	switch {
	case !ok:
		return "", errLocalNoText
	case got.Error != "":
		return "", fmt.Errorf("the local whisper run failed on the clip: %s", got.Error)
	}
	return strings.TrimSpace(got.Text), nil
}

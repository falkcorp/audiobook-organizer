// file: internal/transcribe/local_runner_test.go
// guid: d8460f72-5407-454f-ac6f-c491b8ab4f34

package transcribe

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/adapters/whisper"
)

// LocalRunner is the whisper_local adapter's Runner.
var _ whisper.Runner = LocalRunner{}

func TestLocalRunner_Transcribe(t *testing.T) {
	ctx := context.Background()
	var sent map[string]string
	r := LocalRunner{run: func(_ context.Context, jobs map[string]string) (map[string]BatchResult, error) {
		sent = jobs
		return map[string]BatchResult{localRunnerJob: {Text: "  This is Hush, by Jeph Loeb.  "}}, nil
	}}
	got, err := r.Transcribe(ctx, "/tmp/hush.wav")
	if err != nil || got != "This is Hush, by Jeph Loeb." {
		t.Fatalf("Transcribe = %q, %v", got, err)
	}
	if len(sent) != 1 || sent[localRunnerJob] != "/tmp/hush.wav" {
		t.Errorf("jobs sent to the subprocess = %v", sent)
	}
	if r.Model() != "base.en" {
		t.Errorf("Model = %q, want HEAD's base.en", r.Model())
	}

	for name, tc := range map[string]struct {
		res  map[string]BatchResult
		err  error
		want string
	}{
		"the run fails":          {err: errors.New("signal: killed"), want: "signal: killed"},
		"the clip fails":         {res: map[string]BatchResult{localRunnerJob: {Error: "bad wav"}}, want: "bad wav"},
		"no result for the clip": {res: map[string]BatchResult{}, want: "no result"},
	} {
		t.Run(name, func(t *testing.T) {
			r := LocalRunner{run: func(context.Context, map[string]string) (map[string]BatchResult, error) { return tc.res, tc.err }}
			if _, err := r.Transcribe(ctx, "/tmp/hush.wav"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want one naming %q", err, tc.want)
			}
		})
	}
}

func TestLocalRunner_Check(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "uv")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(dir, "uv-plain")
	if err := os.WriteFile(plain, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		bin string
		ok  bool
	}{
		"an executable launcher":        {exe, true},
		"a file that is not executable": {plain, false},
		"a missing launcher":            {filepath.Join(dir, "gone"), false},
		"a directory":                   {dir, false},
		"a name not on PATH":            {"uv-not-on-any-path-batcave", false},
	} {
		t.Run(name, func(t *testing.T) {
			err := LocalRunner{lookUV: func() string { return tc.bin }}.Check(context.Background())
			if (err == nil) != tc.ok {
				t.Errorf("Check = %v, want ok=%t", err, tc.ok)
			}
		})
	}
}

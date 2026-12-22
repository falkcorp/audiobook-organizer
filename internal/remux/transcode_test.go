// file: internal/remux/transcode_test.go
// guid: d4e5f6a7-b8c9-0d1e-2f3a-4b5c6d7e8f9a

package remux

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"os"
	"path/filepath"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
)

func TestTranscoderNew(t *testing.T) {
	store := &MockStore{}
	transcoder := NewTranscoder(store)
	if transcoder == nil {
		t.Errorf("NewTranscoder() returned nil")
		return
	}
	if transcoder.store != store {
		t.Errorf("NewTranscoder() store not set correctly")
	}
}

func TestTranscodeMalformedFilesWithoutStore(t *testing.T) {
	transcoder := &Transcoder{store: nil}
	if err := transcoder.TranscodeMalformedFiles(context.Background(), nil); err != nil {
		t.Errorf("TranscodeMalformedFiles() with nil store should return nil, got %v", err)
	}
}

func TestTranscodeMalformedFilesAlreadyCompleted(t *testing.T) {
	store := &MockStore{
		settings: map[string]*database.Setting{
			TranscodeKey: {
				Key:   TranscodeKey,
				Value: "true",
				Type:  "bool",
			},
		},
	}
	transcoder := NewTranscoder(store)
	if !transcoder.AlreadyDone() {
		t.Error("AlreadyDone() = false with the done flag set, want true")
	}
	if err := transcoder.TranscodeMalformedFiles(context.Background(), nil); err != nil {
		t.Errorf("TranscodeMalformedFiles() already-completed should return nil, got %v", err)
	}
	if NewTranscoder(&MockStore{}).AlreadyDone() {
		t.Error("AlreadyDone() = true with no done flag, want false")
	}
	if (&Transcoder{}).AlreadyDone() {
		t.Error("AlreadyDone() = true with no store, want false")
	}
}

// TestTranscodeMalformedFilesRootDirNotConfigured proves the C2 fix: a fatal
// setup failure (no RootDir configured) now returns an error instead of
// being swallowed as a Warn log, so the op can actually fail.
func TestTranscodeMalformedFilesRootDirNotConfigured(t *testing.T) {
	origRoot := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest("") })
	defer func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(origRoot) }) }()

	store := &MockStore{}
	transcoder := NewTranscoder(store)
	err := transcoder.TranscodeMalformedFiles(context.Background(), nil)
	if err == nil {
		t.Fatal("TranscodeMalformedFiles() expected error when RootDir is not configured, got nil")
	}
	if !strings.Contains(err.Error(), "RootDir") {
		t.Errorf("TranscodeMalformedFiles() error = %q, want it to mention RootDir", err.Error())
	}
}

// TestTranscodeMalformedFilesProgressCallback proves the C2 fix: progress is
// threaded through with an accurate total from the pre-count pass.
func TestTranscodeMalformedFilesProgressCallback(t *testing.T) {
	tooltest.Require(t, "ffmpeg")

	origRoot := libroot.Dir()
	tmpDir := t.TempDir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(tmpDir) })
	defer func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(origRoot) }) }()

	for i := range 3 {
		p := filepath.Join(tmpDir, fmt.Sprintf("test%d.m4b", i))
		if err := os.WriteFile(p, []byte("not a real m4b"), 0o644); err != nil {
			t.Fatalf("write test file: %v", err)
		}
	}

	store := &MockStore{}
	transcoder := NewTranscoder(store)

	var calls int
	var lastProcessed, lastTotal int
	err := transcoder.TranscodeMalformedFiles(context.Background(), func(processed, total int, _ string) {
		calls++
		lastProcessed = processed
		lastTotal = total
	})
	if err != nil {
		t.Fatalf("TranscodeMalformedFiles() unexpected error: %v", err)
	}
	if calls == 0 {
		t.Fatal("TranscodeMalformedFiles() progress callback was never called")
	}
	if lastTotal != 3 {
		t.Errorf("TranscodeMalformedFiles() final total = %d, want 3", lastTotal)
	}
	if lastProcessed != 3 {
		t.Errorf("TranscodeMalformedFiles() final processed = %d, want 3", lastProcessed)
	}
}

func TestTranscodeSkipKey(t *testing.T) {
	path := "/test/audio.m4b"
	key := TranscodeSkipKey(path)

	// Verify the key format includes the hash prefix
	h := sha256.Sum256([]byte(path))
	expected := fmt.Sprintf("transcode_skip_%x", h[:8])
	if key != expected {
		t.Errorf("TranscodeSkipKey() = %s, want %s", key, expected)
	}

	// Verify consistent hashing
	key2 := TranscodeSkipKey(path)
	if key != key2 {
		t.Errorf("TranscodeSkipKey() not consistent: %s != %s", key, key2)
	}

	// Verify different paths produce different keys
	key3 := TranscodeSkipKey("/other/audio.m4b")
	if key == key3 {
		t.Errorf("TranscodeSkipKey() should differ for different paths")
	}
}

func TestTranscodeFileErrorsOnNonexistentFile(t *testing.T) {
	err := TranscodeFile(context.Background(), "/nonexistent/file.m4b")
	if err == nil {
		t.Errorf("TranscodeFile() expected error for nonexistent file")
	}
}

func TestTranscodeFileTempFileCleanup(t *testing.T) {
	// Create a temporary directory
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "test.m4b")

	// Create a dummy file (will fail on ffmpeg, but we're testing cleanup)
	if err := os.WriteFile(testFile, []byte("dummy m4b content"), 0o644); err != nil {
		t.Fatalf("Failed to create test file: %v", err)
	}

	// This will fail due to invalid m4b, but temp file should still be cleaned up
	_ = TranscodeFile(context.Background(), testFile)

	tmpFile := testFile + ".remux.tmp"
	if _, err := os.Stat(tmpFile); err == nil {
		t.Errorf("TranscodeFile() left temp file behind: %s", tmpFile)
	}
}

// "Permanently unfixable" is per-install state recorded by the pass itself
// (TranscodeSkipKey settings), never a literal in the code. A completed run
// over a library with no failing files must therefore leave no skip key
// behind. Before 2026-10-30 every completed run pre-marked two paths from one
// real install, so this fails if any file path is named in production code.
func TestTranscodeMalformedFiles_MarksUnfixableOnlyFromRecordedState(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	root := t.TempDir()
	withRemuxAppDirs(t, root, true)

	// A recorded skip key is honored; nothing else may appear beside it.
	recorded := filepath.Join(root, "Synthetic Author", "Gotham Reckoning", "book.m4b")
	store := &MockStore{}
	if err := store.SetSetting(TranscodeSkipKey(recorded), "true", "bool"); err != nil {
		t.Fatal(err)
	}

	tr := NewTranscoder(store)
	tr.SetProtectedChecker(prefixChecker{dir: filepath.Join(root, "unrelated")})
	if err := tr.TranscodeMalformedFiles(context.Background(), nil); err != nil {
		t.Fatalf("TranscodeMalformedFiles: %v", err)
	}
	if !doneFlagSet(store, TranscodeKey) {
		t.Fatal("run did not complete; the test proves nothing")
	}
	var skipKeys []string
	for k := range store.settings {
		if strings.HasPrefix(k, "transcode_skip_") {
			skipKeys = append(skipKeys, k)
		}
	}
	if len(skipKeys) != 1 || skipKeys[0] != TranscodeSkipKey(recorded) {
		t.Errorf("skip keys after a clean run = %v, want only the recorded %s", skipKeys, TranscodeSkipKey(recorded))
	}
}

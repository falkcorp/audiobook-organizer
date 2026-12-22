// file: internal/server/transcode_resume_test.go
// guid: 0b7d4e29-5a61-4c3f-8e90-2f6a1d8c7b54

package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/libroot"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/transcode"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary/vptest"
)

// transcodeKilled is the panic dieAfterCreateBook throws, as a process kill
// right after the output's book row committed would stop the run.
type transcodeKilled struct{}

// dieAfterCreateBook commits CreateBook and then "dies".
type dieAfterCreateBook struct{ transcodeVersionStore }

func (d dieAfterCreateBook) CreateBook(b *database.Book) (*database.Book, error) {
	out, err := d.transcodeVersionStore.CreateBook(b)
	if err == nil {
		panic(transcodeKilled{})
	}
	return out, err
}

// fakeTranscodeWriter writes the output where transcode.Transcode would,
// counting the (hours-long) transcodes, and records through the real code.
type fakeTranscodeWriter struct {
	store      *database.PebbleStore
	transcodes int
	dieOnce    bool
}

func (w *fakeTranscodeWriter) Transcode(_ context.Context, opts transcode.TranscodeOpts, _ operations.ProgressReporter) (string, error) {
	w.transcodes++
	b, err := w.store.GetBookByID(opts.BookID)
	if err != nil {
		return "", err
	}
	files, _ := w.store.GetBookFiles(b.ID)
	out, err := transcode.PlannedOutputPath(b, files)
	if err != nil {
		return "", err
	}
	return out, os.WriteFile(out, []byte("m4b output"), 0o644)
}

func (w *fakeTranscodeWriter) RecordVersion(ctx context.Context, original *database.Book, outputPath string, bitrate int, rootDir string, logf func(level, msg string)) (*database.Book, bool, error) {
	var store transcodeVersionStore = w.store
	if w.dieOnce {
		w.dieOnce = false
		store = dieAfterCreateBook{store}
	}
	return recordTranscodedVersion(ctx, store, original, outputPath, bitrate, rootDir, logf)
}

func (w *fakeTranscodeWriter) FinishInterrupted(ctx context.Context, original *database.Book, bitrate int, rootDir string, logf func(level, msg string)) (*database.Book, error) {
	return finishInterruptedTranscode(ctx, w.store, original, bitrate, rootDir, logf)
}

// A library.transcode killed after the output's book row was created used to
// transcode again on its re-run and record a second version row for the same
// output file. The re-run now finds the recorded output, skips ffmpeg, adds
// the missing file row and hands the primary off as the first run would have.
func TestLibraryTranscode_ReRunAfterKillFinishesWithoutTranscodingAgain(t *testing.T) {
	f := vptest.New(t)
	origCfg := config.Snapshot()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(f.Root) })
	t.Cleanup(func() { config.ReplaceForTest(origCfg) })

	orig := f.Book(t, vptest.Spec{ID: "orig", Group: "g", Primary: "true", NoFile: true})
	mp3 := filepath.Join(f.Root, "Author", "orig", "orig.mp3")
	require.NoError(t, os.MkdirAll(filepath.Dir(mp3), 0o755))
	require.NoError(t, os.WriteFile(mp3, []byte("mp3"), 0o644))
	require.NoError(t, f.S.CreateBookFile(&database.BookFile{ID: "bf-orig", BookID: orig, FilePath: mp3}))
	_, err := f.S.ModifyBook(orig, func(b *database.Book) error { b.FilePath = mp3; return nil })
	require.NoError(t, err)

	w := &fakeTranscodeWriter{store: f.S, dieOnce: true}
	var summary string
	env := dedupTestEnv(true, "op-t", nil)
	env.Summary = func(msg string) { summary = msg }
	run := func() error {
		return libraryTranscodeCore(context.Background(), libraryTranscodeParams{BookID: orig},
			libraryTranscodeEnv{t7Env: env, Store: f.S, Writer: w})
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(transcodeKilled); !ok {
					panic(r)
				}
			}
		}()
		_ = run()
		t.Fatal("the first run was not killed")
	}()
	require.Equal(t, 1, w.transcodes)

	require.Empty(t, summary)
	require.NoError(t, run(), "the re-run")
	require.Equal(t, "recovered the M4B file from an earlier run", summary)
	require.Equal(t, 1, w.transcodes, "the re-run must not transcode again")

	out := filepath.Join(f.Root, "Author", "orig", "orig.m4b")
	members, err := f.S.GetBooksByVersionGroup("g")
	require.NoError(t, err)
	var outputs []string
	for _, m := range members {
		if m.FilePath == out {
			outputs = append(outputs, m.ID)
		}
	}
	require.Len(t, outputs, 1, "one version row for the output file, not one per run")
	files, err := f.S.GetBookFiles(outputs[0])
	require.NoError(t, err)
	require.Len(t, files, 1, "the re-run adds the file row the killed run never wrote")
	f.RequireSinglePrimary(t, "g", outputs[0])
}

func TestLibraryTranscode_ResumePolicies(t *testing.T) {
	s := &Server{}
	require.Equal(t, opsregistry.ResumeRequeue, s.libraryTranscodeDef().ResumePolicy)
	require.Equal(t, tasks.ResumeFromZero, tasks.CommonOf(s.libraryTranscodeNative(t7Deps{}, nil)).Resume)
}

// file: internal/server/openlibrary_ops.go
// guid: 3c7e9a21-f4b5-4d68-8e2f-1a6c0b9d7f43

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/openlibrary"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
)

const (
	olDownloadOpID = "openlibrary.download"
	olImportOpID   = "openlibrary.import"
)

type olDownloadOpParams struct {
	Types     []string `json:"types"`
	TargetDir string   `json:"target_dir"`
}

type olImportOpParams struct {
	Types     []string `json:"types"`
	TargetDir string   `json:"target_dir"`
}

// olDownloadWriter is the one write the dump download makes: a dump file under
// the target directory. progress is called as bytes are written and verified.
type olDownloadWriter interface {
	DownloadOLDump(dumpType, targetDir string, progress openlibrary.ProgressFunc) error
}

// olProgressEvery is how often a dump download reports progress to the op: well
// inside the registry watchdog's 5-minute progress timeout, and rare enough that
// a 17 GB download is not a stream of progress writes.
const olProgressEvery = 10 * time.Second

// olImportWriter is the writes of the dump import: opening the local search
// store under the target directory, and loading the dumps into it.
type olImportWriter interface {
	EnsureOLStore(targetDir string) error
	ImportOLDumps(ctx context.Context, progress operations.ProgressReporter, targetDir string, types []string) error
}

// olDownloadEnv is what the shared download core takes from its shell.
type olDownloadEnv struct {
	t7Env
	Writer olDownloadWriter
}

// olDownloadCore is the body of openlibrary.download, shared by HEAD's shell and
// the native kind.
func olDownloadCore(p olDownloadOpParams, env olDownloadEnv) error {
	if env.Writer == nil {
		return fmt.Errorf("openlibrary.download: OpenLibrary service not initialized")
	}
	for i, dumpType := range p.Types {
		if env.Canceled != nil && env.Canceled() {
			return fmt.Errorf("download canceled")
		}
		env.Log(slog.LevelInfo, fmt.Sprintf("Starting OL dump download: %s", dumpType))
		env.progress(i, len(p.Types), fmt.Sprintf("Downloading %s...", dumpType))
		var last time.Time
		report := func(phase string, done, total int64) {
			now := time.Now()
			if now.Sub(last) < olProgressEvery {
				return
			}
			last = now
			env.progress(i, len(p.Types), olProgressMessage(dumpType, phase, done, total))
		}
		if err := env.Writer.DownloadOLDump(dumpType, p.TargetDir, report); err != nil {
			env.Log(slog.LevelError, fmt.Sprintf("OL dump download failed for %s: %v", dumpType, err))
			return fmt.Errorf("download failed for %s: %w", dumpType, err)
		}
		env.Log(slog.LevelInfo, fmt.Sprintf("OL dump download complete: %s", dumpType))
	}
	env.progress(len(p.Types), len(p.Types), "All downloads complete")
	env.summary(openlibraryOpsRunSummary(len(p.Types)))
	return nil
}

// olProgressMessage is the op's progress note for one dump, e.g.
// "Downloading editions: 3.1 / 12.7 GB (24%)".
func olProgressMessage(dumpType, phase string, done, total int64) string {
	verb := "Downloading"
	if phase == "verifying" {
		verb = "Verifying"
	}
	const gb = 1 << 30
	if total > 0 {
		return fmt.Sprintf("%s %s: %.1f / %.1f GB (%d%%)", verb, dumpType,
			float64(done)/gb, float64(total)/gb, done*100/total)
	}
	return fmt.Sprintf("%s %s: %.1f GB", verb, dumpType, float64(done)/gb)
}

// olImportEnv is what the shared import core takes from its shell.
type olImportEnv struct {
	t7Env
	Writer olImportWriter
}

// olImportCore is the body of openlibrary.import, shared by HEAD's shell and the
// native kind.
func olImportCore(ctx context.Context, p olImportOpParams, env olImportEnv) error {
	if env.Writer == nil {
		return fmt.Errorf("openlibrary.import: OpenLibrary service not initialized")
	}
	if err := env.Writer.EnsureOLStore(p.TargetDir); err != nil {
		return fmt.Errorf("failed to open store: %w", err)
	}
	err := env.Writer.ImportOLDumps(ctx, env.reporter(), p.TargetDir, p.Types)
	if err == nil {
		env.summary("imported Open Library data")
	}
	return err
}

// headOLDownloadWriter is HEAD's download write: openlibrary.DownloadDump with
// the service's tracker, as HEAD's body called it.
type headOLDownloadWriter struct{ tracker *openlibrary.DownloadTracker }

func (w headOLDownloadWriter) DownloadOLDump(dumpType, targetDir string, progress openlibrary.ProgressFunc) error {
	return openlibrary.DownloadDump(dumpType, targetDir, w.tracker, progress)
}

// headOLImportWriter is HEAD's import writes: the service's EnsureStore then
// Import.
type headOLImportWriter struct{ svc *metafetch.OpenLibraryService }

func (w headOLImportWriter) EnsureOLStore(targetDir string) error {
	return w.svc.EnsureStore(targetDir)
}

func (w headOLImportWriter) ImportOLDumps(ctx context.Context, progress operations.ProgressReporter, targetDir string, types []string) error {
	return w.svc.Import(ctx, progress, targetDir, types)
}

// olDownloadNative is the native books.openlibrary.download kind. HEAD runs it
// only live (no preview, a files-write capability), so a Preview run is refused.
// It writes dump files on disk.
func (s *Server) olDownloadNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(olDownloadOpID)
	c := t7Common(kind, sched, tasks.Common{
		Title:    "OpenLibrary Dump Download",
		Help:     "Download OpenLibrary data dump files (editions, authors, works).",
		Priority: tasks.PriorityNormal,
		Timeout:  8 * time.Hour,
		// ResumeFromZero: a re-run overwrites the same target file and the downloader resumes
		// the bytes with a Range request.
		Resume:         tasks.ResumeFromZero,
		ConcurrencyKey: tasks.Key("books." + olDownloadOpID),
		Perms:          t7Perms(auth.PermSettingsManage),
		Ready:          []tasks.ReadySignal{t7SignalMemDB},
	})
	c.Effects = t7Writes(bookres.Files)
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			if err := t7LiveOnly(rc, kind); err != nil {
				return struct{}{}, err
			}
			p, err := t7DecodeNative[olDownloadOpParams](kind, raw)
			if err != nil {
				return struct{}{}, err
			}
			w, err := t7NewWriter(kind, deps, rc)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, olDownloadCore(p, olDownloadEnv{t7Env: t7NativeEnv(rc), Writer: w})
		},
	})
}

// olImportNative is the native books.openlibrary.import kind. HEAD runs it only
// live (no preview, a library-write capability), so a Preview run is refused.
// It writes the local OpenLibrary search store under the target directory.
func (s *Server) olImportNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(olImportOpID)
	c := t7Common(kind, sched, tasks.Common{
		Title:    "OpenLibrary Dump Import",
		Help:     "Import OpenLibrary data dump files into the local search store.",
		Priority: tasks.PriorityNormal,
		Timeout:  12 * time.Hour,
		// ResumeFromZero: ImportDump skips lines already processed and upserts, so a re-run
		// continues the import.
		Resume:         tasks.ResumeFromZero,
		ConcurrencyKey: tasks.Key("books." + olImportOpID),
		Perms:          t7Perms(auth.PermSettingsManage),
		Ready:          []tasks.ReadySignal{t7SignalMemDB},
	})
	c.Effects = t7Writes(bookres.Files)
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			if err := t7LiveOnly(rc, kind); err != nil {
				return struct{}{}, err
			}
			p, err := t7DecodeNative[olImportOpParams](kind, raw)
			if err != nil {
				return struct{}{}, err
			}
			w, err := t7NewWriter(kind, deps, rc)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, olImportCore(rc.Context(), p, olImportEnv{t7Env: t7NativeEnv(rc), Writer: w})
		},
	})
}

func openlibraryOpsRunSummary(files int) string {
	if files == 0 {
		return "no files selected for download"
	}
	return fmt.Sprintf("%d Open Library files downloaded", files)
}

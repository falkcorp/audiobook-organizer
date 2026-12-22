// file: internal/server/folder_autoscan_op.go
// guid: 7b3e9f2a-4c1d-4e85-a6b8-2f0d5c8e1a93
//
// folder_autoscan_op registers the "library.folder-auto-scan" UOS v2 OperationDef.
// This op is enqueued when a new import path is added to the library. It only
// DISCOVERS the folder's audio files into the pending scan queue and enqueues
// books.library.scan-process, exactly as library.scan does for a FolderPath; the
// metadata pass, auto-organize and dedup check run there, in batches that lock
// only the books they write.

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// folderAutoScanOpParams holds the parameters for a library.folder-auto-scan run.
// It carried a LegacyOpID until 2026-08-22, on a comment claiming callers
// polled the twinned v1 row "via the v1 ops endpoint". They do not: the client
// polls getOperationStatus, which is a pure v2 lookup, and the v1 operation
// routes were retired as shims. So the id the caller was handed resolved at
// neither endpoint and the poll could never complete.
type folderAutoScanOpParams struct {
	FolderPath string `json:"folder_path"`
	FolderID   int    `json:"folder_id"`
}

// folderAutoScanOpID is HEAD's def ID for the folder auto-scan.
const folderAutoScanOpID = "library.folder-auto-scan"

// folderAutoScanWriter is the writes of the auto-scan: the discovery that fills
// the pending queue and queues the processing runs (the same write
// library.scan makes), the import root's rootscan row and the activity rows.
// It writes no book: scan-process does, under per-book locks.
type folderAutoScanWriter interface {
	fastScanWriter
	// RecordImportScan records a scan of import root n (its file count and
	// when) in the root's rootscan row (roots.Service.RecordScan).
	RecordImportScan(ctx context.Context, n, bookCount int, at time.Time) error
	t7ActivityWriter
}

// folderAutoScanEnv is what the shared core takes from its shell (rules R2, R10).
type folderAutoScanEnv struct {
	t7Env
	Writer folderAutoScanWriter
}

// folderAutoScanCheck is the refusal for a folder that is not there. Discovery
// alone would only log a warning for it and finish, so the op says it itself.
func folderAutoScanCheck(folderPath string) error {
	if _, err := os.Stat(folderPath); os.IsNotExist(err) {
		return fmt.Errorf("folder does not exist: %s", folderPath)
	}
	return nil
}

// folderAutoScanCore is the body of the op, shared by HEAD's shell and the native
// kind. It is library.scan's discovery (libraryScanCore) over one folder: the
// folder's new or changed files go into the pending queue and scan-process
// batches are enqueued for them. The returned map is never nil.
//
// What the old inline pipeline did, and where it happens now:
//   - metadata pass, auto-organize (only when auto-organize is on) and the
//     per-book dedup check: scan-process, through the scanner's pending-folder
//     path (ProcessBooksParallel, the AutoOrganizeFn hook, and the on-import
//     dedup hook that fires for each book the scan creates);
//   - the missing-folder error, the unreadable-folder error, the import root's
//     rootscan update and the activity summary: here.
func folderAutoScanCore(ctx context.Context, p folderAutoScanOpParams, env folderAutoScanEnv) (map[string]any, error) {
	folderPath := p.FolderPath
	env.Log(slog.LevelInfo, fmt.Sprintf("Auto-scanning newly added folder: %s", folderPath))

	if err := folderAutoScanCheck(folderPath); err != nil {
		return map[string]any{}, err
	}

	out, err := libraryScanCore(ctx, scanner.LibraryScanParams{FolderPath: &folderPath}, libraryScanEnv{t7Env: env.t7Env, Writer: env.Writer})
	if out == nil {
		out = map[string]any{}
	}
	if err != nil {
		return out, fmt.Errorf("failed to scan folder: %w", err)
	}
	// Discovery logs an unreadable root and carries on, as a library-wide scan
	// should. For a scan of this one folder it is the whole result, and the old
	// walk failed the op for it.
	if unreadable, _ := out["root_unreadable"].([]string); slices.Contains(unreadable, filepath.Clean(folderPath)) {
		return out, fmt.Errorf("failed to scan folder: %s could not be read", folderPath)
	}

	found := count(out, "total_on_disk")
	queued := count(out, "leftover")

	// Update book count and last-scan timestamp for this import path.
	// A field-level write of the root's rootscan row (RecordScan): HEAD
	// reloaded the whole import_path row and wrote it back, which could lose a
	// concurrent enable toggle. The books are not written yet, so the count is
	// the audio files found under the folder (what the inline scan recorded:
	// the files it had walked), not a database count.
	if p.FolderID != 0 {
		if _, err := roots.Installed().ByID(ctx, p.FolderID); err != nil {
			env.Log(slog.LevelWarn, fmt.Sprintf("Could not reload import path %d for update: %v", p.FolderID, err))
		} else if err := env.Writer.RecordImportScan(ctx, p.FolderID, found, time.Now()); err != nil {
			env.Log(slog.LevelWarn, fmt.Sprintf("Failed to update book count: %v", err))
		}
	}

	// Status is NOT written here. The v2 worker derives it from this
	// function's return value, which is why the legacy row update this
	// replaced is gone rather than translated.
	//
	// The activity summary below tags on this op's OWN id; it used to tag on
	// the legacy one. That is the only entry involved. The repoint still
	// matters: GET /operations/:id/activity is reachable only with an id the
	// caller holds, and under the legacy id it never was.
	opID := env.OpID
	summary := fmt.Sprintf("Auto-scan found %d audio files; %d new or changed queued for processing", found, queued)
	env.Log(slog.LevelInfo, summary)
	if opID != "" {
		env.Writer.FlushActivityOp(opID)
		env.Writer.EmitActivityInfo(opID, "library.folder-auto-scan", "library", summary, activity.AlwaysShow)
	}
	env.summary(folderAutoscanOpRunSummary(found, queued))
	return out, nil
}

// headFolderAutoScan is HEAD's side of folderAutoScanWriter: the server's
// discovery, root scan record and activity writer, each called as HEAD's body
// called it.
type headFolderAutoScan struct {
	headT7Activity
	s *Server
}

func (h headFolderAutoScan) PerformFastScan(ctx context.Context, req *scanner.ScanRequest, log logger.Logger) (scanner.FastScanResult, error) {
	return headLibraryScan{s: h.s}.PerformFastScan(ctx, req, log)
}

func (h headFolderAutoScan) RecordImportScan(ctx context.Context, n, bookCount int, at time.Time) error {
	return roots.Installed().RecordScan(ctx, n, bookCount, at)
}

// folderAutoScanDef is HEAD's definition. Its Run is the v2 shell.
func (s *Server) folderAutoScanDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              folderAutoScanOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "Folder Auto-Scan",
		Description:     "Find the audiobook files in a newly added import path folder and queue them for background processing (metadata, organize and dedup run there).",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		// ResumeRequeue: discovery upserts the folder's pending rows by folder, so
		// a repeated run queues nothing twice, and the queued batches are their own
		// runs that a restart does not touch.
		ResumePolicy: opsregistry.ResumeRequeue,
		// No ConcurrencyKey: scans of two different folders may discover side by
		// side. Native dispatch still serializes them with other scans through the
		// kind's Subjects (the scan claim they share with library.scan).
		ConcurrencyKey: "",
		Permissions:    []auth.Permission{auth.PermScanTrigger},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesRead},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p folderAutoScanOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("folder.autoscan: decode params: %w", err)
				}
			}
			h := headFolderAutoScan{headT7Activity: headT7Activity{w: s.activityWriter}, s: s}
			_, err := folderAutoScanCore(ctx, p, folderAutoScanEnv{t7Env: t7HeadEnv(reporter, true), Writer: h})
			return err
		},
	}
}

// RegisterFolderAutoScanOp registers the "library.folder-auto-scan" OperationDef.
func (s *Server) RegisterFolderAutoScanOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.folderAutoScanDef())
}

// folderAutoScanNative is the native books.library.folder-auto-scan kind. HEAD
// runs it only live (no preview, a library-write capability), so a Preview run
// is refused.
//
// It is a discovery kind like books.library.scan: it writes the scan claim, the
// pending queue and activity, enqueues scan-process, and writes no book, so it
// declares no whole-library book lock. The processing runs as scan-process
// batches, which lock their own books. It has no ConcurrencyKey, so scans of
// different folders discover at once; Subjects (the scan and discovery claims)
// still queue it behind a running library scan and the reverse, and it carries
// no checkpoint, since one folder's discovery is repeated from the start.
func (s *Server) folderAutoScanNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(folderAutoScanOpID)
	c := t7Common(s.folderAutoScanDef(), sched)
	c.Effects = t7Writes(ops.ResLibraryScan, ops.ResScanPending, ops.ResActivity)
	c.Subjects = fastScanSubjects
	c.Enqueues = []tasks.Kind{scanProcessKind}
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, map[string]any]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (map[string]any, error) {
			if err := t7LiveOnly(rc, kind); err != nil {
				return nil, err
			}
			p, err := t7DecodeNative[folderAutoScanOpParams](kind, raw)
			if err != nil {
				return nil, err
			}
			// Before the restore point: a missing folder must not take one.
			if err := folderAutoScanCheck(p.FolderPath); err != nil {
				return nil, err
			}
			w, err := t7NewWriter(kind, deps, rc)
			if err != nil {
				return nil, err
			}
			// The batches this run queues organize under this run's restore point
			// (scanPoint follows the executor-stamped parent), as library.scan's do.
			point := s.scanPoint(rc)
			env := t7NativeEnv(rc)
			env.Checkpoint, env.Restore = nil, nil
			out, err := folderAutoScanCore(rc.Context(), p, folderAutoScanEnv{t7Env: env, Writer: w})
			point.Record(out)
			queued := count(out, "pending_folders")
			s.finishMap(rc, point, out, taskkit.Outcome{Written: queued, Err: err, Continue: queued != 0})
			return out, err
		},
	})
}

func folderAutoscanOpRunSummary(found, queued int) string {
	if found == 0 {
		return "no audio files found in the folder"
	}
	return fmt.Sprintf("%d audio files found in the folder, %d new or changed queued for processing", found, queued)
}

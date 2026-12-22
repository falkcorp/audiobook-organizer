// file: internal/server/library_size_refresh_op.go
// guid: 9f1c2d3e-4b5a-6c7d-8e9f-0a1b2c3d4e5f

// library.size-refresh: walks the library root + import-path trees to
// recompute physical on-disk sizes. Runs nightly via the maintenance
// window and can be triggered manually from /scheduler.

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// librarySizeRefreshOpID is the HEAD def ID; the native kind is "books." plus it.
const librarySizeRefreshOpID = "library.size-refresh"

// librarySizeRefreshEnv is what the shared core takes from its shell (rule R2,
// R10): the run's hooks. It reads no store: the roots it walks are the
// library root and books' import roots (roots.Installed(), ruling R19).
type librarySizeRefreshEnv struct {
	t7Env
}

// librarySizeRefreshCore is the body of the op, shared by HEAD's shell and the
// native kind. It invalidates the package-level size cache and then calls
// calculateLibrarySizes to repopulate it from a fresh filesystem walk.
func librarySizeRefreshCore(_ context.Context, env librarySizeRefreshEnv) error {
	folders, err := roots.Installed().List(context.Background())
	if err != nil {
		return err
	}
	rootDir := strings.TrimSpace(libroot.Dir())

	progress := env.reporter()
	_ = progress.Log("info", fmt.Sprintf("library size refresh starting (root=%s, import_folders=%d)", rootDir, len(folders)), nil)
	_ = progress.UpdateProgress(0, 1, "walking filesystem")

	// Invalidate the cache so calculateLibrarySizes does a real walk
	// instead of returning the existing cached value.
	resetLibrarySizeCache()
	started := time.Now()
	lib, imp := calculateLibrarySizes(rootDir, folders)
	elapsed := time.Since(started)

	slog.Info("library size refresh complete",
		"library_bytes", lib,
		"import_bytes", imp,
		"duration_ms", elapsed.Milliseconds(),
	)
	_ = progress.UpdateProgress(1, 1, "done")
	_ = progress.Log("info",
		fmt.Sprintf("library size refresh complete: library=%d import=%d (%dms)", lib, imp, elapsed.Milliseconds()),
		nil)
	env.summary(librarySizeRefreshOpRunSummary(int(lib), int(imp)))
	return nil
}

// librarySizeRefreshDef is HEAD's definition. Its Run is the v2 shell: it fills
// the core's env from the Reporter and the server's store.
func (s *Server) librarySizeRefreshDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              librarySizeRefreshOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "Library Size Refresh",
		Description:     "Walk the library + import-path trees to refresh on-disk size cache.",
		DefaultPriority: opsregistry.PriorityLow,
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		// ResumeRequeue: read-only, and the cache it fills is in memory, so a re-run after a
		// restart is exactly what is wanted.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: "library.size-refresh",
		Permissions:    []auth.Permission{auth.PermSettingsManage},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead},
		Run: func(ctx context.Context, _ json.RawMessage, reporter opsregistry.Reporter) error {
			env := librarySizeRefreshEnv{t7Env: t7HeadEnv(reporter, true)}
			return librarySizeRefreshCore(ctx, env)
		},
	}
}

// RegisterLibrarySizeRefreshOp registers the "library.size-refresh"
// OperationDef. The op invalidates the package-level size cache and then
// calls calculateLibrarySizes to repopulate it from a fresh filesystem
// walk. Used by both the manual /scheduler trigger and the nightly
// maintenance.window run.
func (s *Server) RegisterLibrarySizeRefreshOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.librarySizeRefreshDef())
}

// librarySizeRefreshNative is the native books.library.size-refresh kind. It
// writes no store (the size cache is in memory), so it is ReadOnly.
func (s *Server) librarySizeRefreshNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := t7Common(s.librarySizeRefreshDef(), sched)
	c.Effects = tasks.ReadOnly()
	return tasks.Task(t7KindFor(librarySizeRefreshOpID), tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, _ json.RawMessage) (struct{}, error) {
			env := librarySizeRefreshEnv{t7Env: t7NativeEnv(rc)}
			return struct{}{}, librarySizeRefreshCore(rc.Context(), env)
		},
	})
}

func librarySizeRefreshOpRunSummary(library, imports int) string {
	return fmt.Sprintf("%d bytes in the library, %d in import folders", library, imports)
}

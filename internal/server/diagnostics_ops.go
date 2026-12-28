// file: internal/server/diagnostics_ops.go
// guid: 7d8e9f0a-1b2c-3d4e-5f6a-7b8c9d0e1f2a

// diagnostics_ops holds the narrowing the diagnostics export applies. HEAD's
// diagnostics.export OperationDef was deleted at the F5-18 flip (step 4a): the
// export is core.diagnostics.export, and books writes its sections of the
// bundle (diagnostics_sections.go) narrowed by what is here.

package server

import (
	"context"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/diagnostics"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/corerun"
	"github.com/falkcorp/mediacore/tasks"
)

// diagnosticsExportOptionsFor narrows a bundle to what its viewer may read,
// holds being the viewer's HEAD atoms (diagnosticsNarrowing, from core's
// viewer when the section is written): operations.json leaves
// out the Repairs runs it may not read, as every operations route does
// (diagnosticsCoreRuns); logs.json leaves out the lines that name a
// user or come from a user-data subsystem (activity.NamesOthersUserLog) and the
// user-id column. An account that holds users.manage and every
// fixer's permissions (the admin role) gets the export whole.
func (s *Server) diagnosticsExportOptionsFor(holds func(auth.Permission) bool) diagnostics.ExportOptions {
	reader := s.holdsAccess(holds)
	seesUsers := reader.MayReadUserData()
	return diagnostics.ExportOptions{
		CoreRuns: s.diagnosticsCoreRuns(reader.MayReadEveryRepairsOp(), seesUsers),
		Log: func(l database.SystemActivityLog) (database.SystemActivityLog, bool) {
			if seesUsers {
				return l, true
			}
			l.UserID = ""
			return l, !activity.NamesOthersUserLog(l.Source, l.Message) && !reader.NamesHiddenBook(l.Message)
		},
	}
}

// diagnosticsCoreRunLimit is how many of core's newest runs the bundle lists.
const diagnosticsCoreRunLimit = 100

// diagnosticsCoreRuns lists core's newest runs of books' kinds for the bundle
// (nil without a run store), narrowed for the requester: no params,
// result, error or progress text (free text and payloads that can name users,
// and the bundle's reader is not each run's viewer); the actor only
// for a requester with users.manage; a Repairs fixer run only for one who may
// read every fixer's runs. A run is a row of DefID = its kind.
func (s *Server) diagnosticsCoreRuns(everyRepairs, seesUsers bool) func() ([]database.OperationV2Row, error) {
	if s.taskRows == nil {
		return nil
	}
	return func() ([]database.OperationV2Row, error) {
		rows := s.taskRows()
		if rows == nil {
			return nil, taskstart.ErrNoClient
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var out []database.OperationV2Row
		for rec, err := range rows.List(ctx, tasks.RunQuery{RunFilter: tasks.RunFilter{Limit: diagnosticsCoreRunLimit}}) {
			if err != nil {
				return out, err
			}
			if !everyRepairs && strings.HasPrefix(string(rec.Kind), "books.repairs.") {
				continue
			}
			row := database.OperationV2Row{
				ID: string(rec.ID), DefID: string(rec.Kind), Status: corerun.Status(rec.State),
				ProgressCurrent: rec.Done, ProgressTotal: rec.Total, QueuedAt: rec.Created,
			}
			if seesUsers && rec.Actor.UserID != "" {
				u := rec.Actor.UserID
				row.ActorUserID = &u
			}
			if !rec.Started.IsZero() {
				at := rec.Started
				row.StartedAt = &at
			}
			if !rec.Finished.IsZero() {
				at := rec.Finished
				row.CompletedAt = &at
			}
			out = append(out, row)
		}
		return out, nil
	}
}

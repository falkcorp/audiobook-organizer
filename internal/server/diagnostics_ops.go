// file: internal/server/diagnostics_ops.go
// version: 2.0.0
// guid: 7d8e9f0a-1b2c-3d4e-5f6a-7b8c9d0e1f2a
// last-edited: 2026-12-06

// diagnostics_ops holds the narrowing the diagnostics export applies. HEAD's
// diagnostics.export OperationDef was deleted at the F5-18 flip (step 4a): the
// export is core.diagnostics.export over the interim backend
// (interim_backends.go, diagnostics_on_core.go).

package server

import (
	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/diagnostics"
)

// diagnosticsExportOptionsFor narrows an export to what the account that queued
// it may read, holds being that account's permission set (opActorHolds, read
// from the op row when the export runs): operations.json leaves
// out the Repairs runs it may not read, as every operations route does, and
// blanks the params and result of an operation whose result names users
// (opaccess.ResultUserDataDefs); logs.json leaves out the lines that name a
// user or come from a user-data subsystem (activity.NamesOthersUserLog) and the
// user-id column. An account that holds users.manage and every
// fixer's permissions (the admin role) gets the export whole.
func (s *Server) diagnosticsExportOptionsFor(holds func(auth.Permission) bool) diagnostics.ExportOptions {
	reader := s.holdsAccess(holds)
	seesUsers := reader.MayReadUserData()
	return diagnostics.ExportOptions{
		Operation: func(row database.OperationV2Row) (database.OperationV2Row, bool) {
			if !reader.MayRead(&row) {
				return row, false
			}
			row = reader.WithoutResult(row)
			// The permission set the operation's requester held is that
			// account's credential scope, not something another account's
			// export reader needs to see: kept only for users.manage.
			if !seesUsers {
				row.ActorPermissions = nil
			}
			// The row's error and progress message are free text that can name
			// a user; a caller without users.manage gets them withheld, as the
			// operation routes serve them.
			if row.ErrorMessage != nil {
				msg := reader.UserText(*row.ErrorMessage)
				row.ErrorMessage = &msg
			}
			row.ProgressMessage = reader.UserText(row.ProgressMessage)
			return row, true
		},
		Log: func(l database.SystemActivityLog) (database.SystemActivityLog, bool) {
			if seesUsers {
				return l, true
			}
			l.UserID = ""
			return l, !activity.NamesOthersUserLog(l.Source, l.Message)
		},
	}
}

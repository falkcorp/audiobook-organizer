// file: internal/server/mcp_editor.go
// guid: bfb77768-bd88-4c78-af00-bedda02b8e81

package server

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	audiobookshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/audiobooks"
	metadatahandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/server/mcp"
)

// mcpEditor is the AI edit tools' way to the web app's own edit, match and undo.
type mcpEditor struct {
	s     *Server
	books *audiobookshandler.Handler
	meta  *metadatahandler.Handler
}

func (e *mcpEditor) Save(ctx context.Context, bookID string, payload map[string]any) (mcp.Files, error) {
	_, warnings, err := e.books.SaveBookEdit(ctx, bookID, payload)
	if errors.Is(err, audiobooks.ErrInvalidAudiobookUpdate) {
		return mcp.Files{}, mcp.Refuse(err.Error())
	}
	return editedFiles(ctx, bookID, warnings), err
}

// editedFiles reads the warnings of a saved edit. Their text can name files, so
// it goes to the log and not to the AI app.
func editedFiles(ctx context.Context, bookID string, warnings []string) (f mcp.Files) {
	for _, w := range warnings {
		if w == audiobookshandler.ErrWriteBackPending.Error() {
			f.Pending = true
			continue
		}
		f.Behind = true
		logger.WarnCtx(ctx, "an AI app's edit is saved but not everywhere", "book_id", logger.SanitizeLogValue(bookID), "warning", logger.SanitizeLogValue(w))
	}
	return f
}

func refusedMatch(err error) error {
	if r, ok := errors.AsType[*metadatahandler.MatchRefusal](err); ok {
		return mcp.Refuse(r.Reason)
	}
	return err
}

func (e *mcpEditor) FindMatches(ctx context.Context, bookID, query, author string) ([]metafetch.MetadataCandidate, error) {
	found, err := e.meta.FindMatches(ctx, bookID, query, author)
	return found, refusedMatch(err)
}

func (e *mcpEditor) MatchProblem(bookID string, m *metafetch.MetadataCandidate) (string, error) {
	err := e.meta.MatchProblem(bookID, m)
	if r, ok := errors.AsType[*metadatahandler.MatchRefusal](err); ok {
		return r.Reason, nil
	}
	return "", err
}

func (e *mcpEditor) PreviewMatch(bookID string, m metafetch.MetadataCandidate) (*metafetch.ApplyPreview, error) {
	p, err := e.meta.PreviewMatch(bookID, m)
	return p, refusedMatch(err)
}

func (e *mcpEditor) ApplyMatch(ctx context.Context, bookID string, m metafetch.MetadataCandidate) (mcp.Files, error) {
	started := time.Now()
	if err := e.meta.ApplyMatch(ctx, bookID, m); err != nil {
		return mcp.Files{}, refusedMatch(err)
	}
	return e.FinishUndo(ctx, bookID, started)
}

// undoRefusals are the undo's answers that are about the book, not the server.
var undoRefusals = []error{metafetch.ErrNoApplyToUndo, metafetch.ErrFieldChangedSince, metafetch.ErrFieldNotUndoable, metafetch.ErrFieldAlreadyUndone,
	metafetch.ErrApplyPredatesBatches, metafetch.ErrApplyAlreadyUndone, metafetch.ErrApplyHistoryIncomplete, metafetch.ErrApplyUndoneFromOperation}

func refusedUndo(err error) error {
	for _, r := range undoRefusals {
		if errors.Is(err, r) {
			return mcp.Refuse(r.Error())
		}
	}
	return err
}

func (e *mcpEditor) UndoField(ctx context.Context, bookID, field string) (*metafetch.UndoApplyResult, error) {
	res, err := e.s.metadataFetchService.UndoFieldChange(bookID, field, auth.ActorFromContext(ctx))
	if errors.Is(err, metafetch.ErrNoApplyToUndo) {
		return nil, mcp.Refuse("the field has no recorded change")
	}
	return res, refusedUndo(err)
}

func (e *mcpEditor) UndoMatch(ctx context.Context, bookID string) (*metafetch.UndoApplyResult, error) {
	res, err := e.s.metadataFetchService.UndoLastApply(bookID, auth.ActorFromContext(ctx))
	return res, refusedUndo(err)
}

// FinishUndo follows a change of the row that is not an edit: the files and
// the caches.
func (e *mcpEditor) FinishUndo(ctx context.Context, bookID string, since time.Time) (mcp.Files, error) {
	b, err := e.s.storeForWiring().GetBookByID(bookID)
	if err != nil || b == nil {
		logger.WarnCtx(ctx, "a changed book was not read back; the nightly write-back writes its files", "book_id", logger.SanitizeLogValue(bookID), "err", err)
		return mcp.Files{Behind: true}, nil
	}
	return editedFiles(ctx, bookID, e.books.FinishBookEdit(ctx, b, since)), nil
}

func (e *mcpEditor) WritesFiles(b *database.Book) bool {
	return b.FilePath != "" && !e.s.isProtectedPath(b.FilePath)
}

const (
	// The names say "user" so that the activity log keeps both from people who
	// may not manage users (activity.WithoutOthersUserData).
	aiEditUser = "user_id"
	aiEditVia  = "user_app"

	aiEditsRead = 1000
)

func (e *mcpEditor) Record(ed mcp.Edit) {
	if e.s.activityService == nil {
		return
	}
	err := e.s.activityService.Record(database.ActivityEntry{Timestamp: ed.At, Tier: "change", Type: activity.TypeAIBookEdit, Level: "info",
		Source: "mcp", BookID: ed.BookID, Summary: "AI app: " + ed.What,
		Details: map[string]any{aiEditUser: ed.UserID, aiEditVia: ed.Via, "what": ed.What}})
	if err != nil {
		logger.WarnCtx(context.Background(), "an AI app's edit is missing from the activity log", "book_id", logger.SanitizeLogValue(ed.BookID), "err", err)
	}
}

func (e *mcpEditor) Edits(ctx context.Context, userID string, limit int) ([]mcp.Edit, error) {
	out := []mcp.Edit{}
	if e.s.activityService == nil {
		return out, nil
	}
	rows, _, err := e.s.activityService.Query(ctx, database.ActivityFilter{Type: activity.TypeAIBookEdit, Limit: aiEditsRead})
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(rows, func(a, b database.ActivityEntry) int { return b.Timestamp.Compare(a.Timestamp) })
	for _, r := range rows {
		if r.Details[aiEditUser] != userID || len(out) == limit {
			continue
		}
		via, _ := r.Details[aiEditVia].(string)
		what, _ := r.Details["what"].(string)
		out = append(out, mcp.Edit{At: r.Timestamp, UserID: userID, Via: via, BookID: r.BookID, What: what})
	}
	return out, nil
}

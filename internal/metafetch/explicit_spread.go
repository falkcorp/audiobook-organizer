// file: internal/metafetch/explicit_spread.go
// guid: 372e214d-4bcc-4c17-b00b-3172a0eafe01

package metafetch

import (
	"errors"
	"log/slog"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

var errExplicitSpreadStale = errors.New("group member no longer takes the explicit mark")

// spreadExplicitToGroup gives an applied Audible explicit mark to the other
// copies of the same work in the book's version group (see
// database.ExplicitSpreadTargets). Readers see the group's primary row, so a
// mark on one copy alone leaves the book visible through another.
//
// Each member is re-checked inside its own write. The write keeps the
// member's updated_at when the store can, because the flag is not in the
// audio tags and must not make the tag writer rewrite its files. A failure is
// logged and leaves the apply standing: the explicit backfill repairs the
// group on its next run.
func (mfs *Service) spreadExplicitToGroup(src *database.Book) {
	if src == nil || src.VersionGroupID == nil || *src.VersionGroupID == "" {
		return
	}
	members, err := mfs.db.GetBooksByVersionGroup(*src.VersionGroupID)
	if err != nil {
		slog.Warn("explicit mark not spread to version group: read failed",
			"id", logger.SanitizeLogValue(src.ID), "error", logger.SanitizeLogValue(err.Error()))
		return
	}
	modify := mfs.db.ModifyBook
	if p, ok := mfs.db.(database.BookModifierPreservingUpdatedAt); ok {
		modify = p.ModifyBookPreservingUpdatedAt
	}
	for _, id := range database.ExplicitSpreadTargets(src, members) {
		_, err := modify(id, func(fresh *database.Book) error {
			if !database.ExplicitSpreadApplies(src, fresh) {
				return errExplicitSpreadStale
			}
			v := true
			fresh.Explicit = &v
			return nil
		})
		switch {
		case errors.Is(err, errExplicitSpreadStale):
		case err != nil:
			slog.Warn("explicit mark not spread to version group member",
				"id", logger.SanitizeLogValue(src.ID), "member", logger.SanitizeLogValue(id),
				"error", logger.SanitizeLogValue(err.Error()))
		default:
			slog.Info("explicit mark spread to version group member",
				"id", logger.SanitizeLogValue(src.ID), "member", logger.SanitizeLogValue(id))
		}
	}
}

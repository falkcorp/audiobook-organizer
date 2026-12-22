// file: internal/metafetch/explicit_spread.go
// guid: 372e214d-4bcc-4c17-b00b-3172a0eafe01

package metafetch

import (
	"errors"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

var explicitSpreadLog = logger.New("metafetch.explicit-spread")

var errExplicitSpreadStale = errors.New("group member no longer takes the explicit mark")

// spreadExplicitToGroup gives an applied Audible explicit mark to the other
// copies of the same work in the book's version group (see
// database.ExplicitSpreadTargets). Readers see the group's primary row, so a
// mark on one copy alone leaves the book visible through another.
//
// Each member is re-checked inside its own write. The write keeps the
// member's updated_at, because the flag is not in the audio tags and must not
// make the tag writer rewrite its files; a store that cannot do that skips the
// spread. A failure is logged and leaves the apply standing: the explicit
// backfill repairs the group on its next run.
func (mfs *Service) spreadExplicitToGroup(src *database.Book) {
	if src == nil || src.VersionGroupID == nil || *src.VersionGroupID == "" {
		return
	}
	members, err := mfs.db.GetBooksByVersionGroup(*src.VersionGroupID)
	if err != nil {
		explicitSpreadLog.Warn("explicit mark not spread to version group: read failed id=%s error=%s",
			logger.SanitizeLogValue(src.ID), logger.SanitizeLogValue(err.Error()))
		return
	}
	targets := database.ExplicitSpreadTargets(src, members)
	if len(targets) == 0 {
		return
	}
	// A run's gated store hides this write (metafetchgate: hidden write), and
	// a plain ModifyBook would bump updated_at and make the tag writer
	// rewrite the member's files for a flag that is not in its tags. So a
	// gated apply leaves the group to the explicit backfill.
	p, ok := database.AsCapability[database.BookModifierPreservingUpdatedAt](mfs.db)
	if !ok {
		explicitSpreadLog.Info("explicit mark not spread to version group: store cannot keep updated_at; the explicit backfill will id=%s members=%d",
			logger.SanitizeLogValue(src.ID), len(targets))
		return
	}
	for _, id := range targets {
		_, err := p.ModifyBookPreservingUpdatedAt(id, func(fresh *database.Book) error {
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
			explicitSpreadLog.Warn("explicit mark not spread to version group member id=%s member=%s error=%s",
				logger.SanitizeLogValue(src.ID), logger.SanitizeLogValue(id), logger.SanitizeLogValue(err.Error()))
		default:
			explicitSpreadLog.Info("explicit mark spread to version group member id=%s member=%s",
				logger.SanitizeLogValue(src.ID), logger.SanitizeLogValue(id))
		}
	}
}

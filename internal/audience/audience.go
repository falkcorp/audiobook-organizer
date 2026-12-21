// file: internal/audience/audience.go
// guid: 89161ad1-8b0e-4131-8cf7-e90da0f6822b

// Package audience decides which books a signed-in person may see.
//
// The library owner can hide a book from everyone else (Book.HiddenFromOthers)
// and books carry an explicit-content flag (Book.Explicit). Owner's rule,
// 2026-12-16: only the owner sees hidden books; everyone else sees no explicit
// books unless they turned "show explicit" on for themselves, and turning it on
// never reveals a hidden book.
//
// An Audience is the class of viewer a request belongs to (owner, explicit,
// clean), plus the viewer's user id when the owner shared books with them
// (2026-12-21: "user A sees books 1 and 3, user B sees 2 and 3"). Every
// library-wide view (lists, counts, series, authors, filter data, search) is
// built once per audience: three class views, plus one per user with shares.
package audience

import (
	"context"
	"strconv"
	"sync"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Class is the kind of viewer a request belongs to.
//
// The zero value is Clean, the narrowest: a code path that forgets to resolve
// the caller's class shows less, never more.
type Class uint8

const (
	// ClassClean sees neither hidden nor explicit books: every user other
	// than the owner, until the owner lets them see explicit content.
	ClassClean Class = iota
	// ClassExplicit sees explicit books but not hidden ones.
	ClassExplicit
	// ClassEverything sees every book: the owner (whoever may manage users).
	ClassEverything
)

// Audience is who a library view is built for: a Class, plus the user id of a
// viewer the owner shared books with (Book.SharedWith).
//
// Viewer is set only for a user who has at least one book shared with them
// (see SharedViewers), so every other user shares the three per-class views
// and the per-audience caches stay bounded by 3 + the number of users with
// shares, never by the number of users. Audience is comparable and is the
// key of those caches.
//
// The zero value is Clean.
type Audience struct {
	Class  Class
	Viewer string
}

// The three class audiences, with no viewer.
var (
	Clean      = Audience{Class: ClassClean}
	Explicit   = Audience{Class: ClassExplicit}
	Everything = Audience{Class: ClassEverything}
)

// All lists the three class audiences (the ones worth warming at start-up).
var All = []Audience{Clean, Explicit, Everything}

// String names the audience for cache keys and logs.
func (a Audience) String() string {
	var s string
	switch a.Class {
	case ClassExplicit:
		s = "explicit"
	case ClassEverything:
		s = "everything"
	default:
		s = "clean"
	}
	if a.Viewer != "" {
		s += ":" + a.Viewer
	}
	return s
}

// For resolves the class audience of a viewer. seesHidden is whether the
// viewer may manage users (the owner); showExplicit is whether they may see,
// and chose to see, explicit content.
func For(seesHidden, showExplicit bool) Audience {
	switch {
	case seesHidden:
		return Everything
	case showExplicit:
		return Explicit
	default:
		return Clean
	}
}

// WithViewer is a with userID as its viewer, so the books shared with userID
// join its view. The owner's audience already sees everything and stays as it
// is; an empty userID leaves a unchanged.
func (a Audience) WithViewer(userID string) Audience {
	if a.Class == ClassEverything || userID == "" {
		return a
	}
	a.Viewer = userID
	return a
}

// Apply narrows f to the books a sees.
func (a Audience) Apply(f database.BookSummaryFilter) database.BookSummaryFilter {
	f.ExcludeHiddenFromOthers = a.ExcludesHidden()
	f.ExcludeExplicit = a.ExcludesExplicit()
	f.SharedWithViewer = a.Viewer
	return f
}

// ExcludesHidden reports whether a's class must not see books hidden from
// others (books shared with a.Viewer excepted).
func (a Audience) ExcludesHidden() bool { return a.Class != ClassEverything }

// ExcludesExplicit reports whether a's class must not see explicit books
// (books shared with a.Viewer excepted).
func (a Audience) ExcludesExplicit() bool { return a.Class == ClassClean }

// Allows reports whether a sees b. It is the same rule Apply hands the store
// (database.AudienceExcludes), for callers that already hold the row.
func (a Audience) Allows(b *database.Book) bool {
	if b == nil {
		return false
	}
	return !database.AudienceExcludes(b, a.ExcludesHidden(), a.ExcludesExplicit(), a.Viewer)
}

// AllowsExplicitContent is what the Audiobookshelf permission block reports as
// accessExplicitContent.
func (a Audience) AllowsExplicitContent() bool { return a.Class != ClassClean }

// PrefShowExplicit is the per-user preference key (UserPreferenceStore's
// per-user keyspace) holding "true" when the user opted into explicit content.
const PrefShowExplicit = "content.show_explicit"

// PrefReader reads one per-user preference.
type PrefReader interface {
	GetUserPreferenceForUser(userID, key string) (*database.UserPreferenceKV, error)
}

// PrefWriter writes one per-user preference.
type PrefWriter interface {
	SetUserPreferenceForUser(userID, key, value string) error
}

// ShowsExplicit reports whether userID's own switch is explicitly on. A
// missing or unparsable row reads as false. Whether they SEE explicit books is
// SeesExplicit, which also needs the owner's allow.
func ShowsExplicit(r PrefReader, userID string) (bool, error) {
	return readBool(r, userID, PrefShowExplicit)
}

// PrefExplicitAllowed is the per-user key holding "true" once the owner let
// that user see explicit books. Owner's rule, 2026-12-21: explicit books are
// hidden from everyone but the owner unless the owner allows the user; a user
// cannot allow themselves. Written only by the owner's route.
const PrefExplicitAllowed = "content.explicit_allowed"

// ExplicitAllowed reports whether the owner allowed userID explicit content.
// A missing or unparsable row reads as false.
func ExplicitAllowed(r PrefReader, userID string) (bool, error) {
	return readBool(r, userID, PrefExplicitAllowed)
}

// SetExplicitAllowed records the owner's allow for userID.
func SetExplicitAllowed(w PrefWriter, userID string, on bool) error {
	return w.SetUserPreferenceForUser(userID, PrefExplicitAllowed, strconv.FormatBool(on))
}

// SeesExplicit reports whether userID sees explicit books: the owner allowed
// it, and the user did not turn explicit content off for themselves (an
// unset preference counts as on once allowed). Any read error is false.
func SeesExplicit(r PrefReader, userID string) (bool, error) {
	allowed, err := ExplicitAllowed(r, userID)
	if err != nil || !allowed {
		return false, err
	}
	return ShowsExplicitOrUnset(r, userID)
}

// ShowsExplicitOrUnset is userID's own explicit-content switch, reading an
// unset preference as on (it only matters once the owner allowed them).
func ShowsExplicitOrUnset(r PrefReader, userID string) (bool, error) {
	if r == nil || userID == "" {
		return false, nil
	}
	kv, err := r.GetUserPreferenceForUser(userID, PrefShowExplicit)
	if err != nil {
		return false, err
	}
	if kv == nil {
		return true, nil
	}
	on, perr := strconv.ParseBool(kv.Value)
	return perr == nil && on, nil
}

func readBool(r PrefReader, userID, key string) (bool, error) {
	if r == nil || userID == "" {
		return false, nil
	}
	kv, err := r.GetUserPreferenceForUser(userID, key)
	if err != nil || kv == nil {
		return false, err
	}
	on, perr := strconv.ParseBool(kv.Value)
	return perr == nil && on, nil
}

// SetShowsExplicit records userID's explicit-content preference.
func SetShowsExplicit(w PrefWriter, userID string, on bool) error {
	return w.SetUserPreferenceForUser(userID, PrefShowExplicit, strconv.FormatBool(on))
}

type ctxKey struct{}

// resolver resolves a request's audience at most once, on first use, so a
// request that never reads a book list pays for no permission check or
// preference read.
type resolver struct {
	once    sync.Once
	resolve func() Audience
	a       Audience
}

// WithResolver returns ctx carrying resolve, which FromContext calls at most
// once. The web API's middleware installs it for every signed-in request.
func WithResolver(ctx context.Context, resolve func() Audience) context.Context {
	return context.WithValue(ctx, ctxKey{}, &resolver{resolve: resolve})
}

// HasResolver reports whether ctx carries a request's audience resolver.
func HasResolver(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	r, ok := ctx.Value(ctxKey{}).(*resolver)
	return ok && r != nil && r.resolve != nil
}

// FromContext is the audience of the request ctx belongs to. A context with no
// resolver is Clean: a path that was never told who is asking shows the
// narrowest view, never the owner's.
func FromContext(ctx context.Context) Audience {
	if ctx == nil {
		return Clean
	}
	r, ok := ctx.Value(ctxKey{}).(*resolver)
	if !ok || r == nil || r.resolve == nil {
		return Clean
	}
	r.once.Do(func() { r.a = r.resolve() })
	return r.a
}

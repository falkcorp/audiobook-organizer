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
// An Audience is the class of viewer a request belongs to. There are exactly
// three, so per-audience caches stay bounded: every library-wide view (lists,
// counts, series, authors, filter data, search) is built once per audience,
// never per user.
package audience

import (
	"context"
	"strconv"
	"sync"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Audience is a class of viewer.
//
// The zero value is Clean, the narrowest: a code path that forgets to resolve
// the caller's audience shows less, never more.
type Audience uint8

const (
	// Clean sees neither hidden nor explicit books: every user other than the
	// owner, until they opt into explicit content.
	Clean Audience = iota
	// Explicit sees explicit books but not hidden ones.
	Explicit
	// Everything sees every book: the owner (whoever may manage users).
	Everything
)

// Count is the number of audiences: per-audience caches are [Count]T arrays
// indexed by Audience.
const Count = 3

// All lists every audience, for tests.
var All = []Audience{Clean, Explicit, Everything}

// String names the audience for cache keys and logs.
func (a Audience) String() string {
	switch a {
	case Explicit:
		return "explicit"
	case Everything:
		return "everything"
	default:
		return "clean"
	}
}

// For resolves the audience of a viewer. seesHidden is whether the viewer may
// manage users (the owner); showExplicit is their own preference.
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

// Apply narrows f to the books a sees.
func (a Audience) Apply(f database.BookSummaryFilter) database.BookSummaryFilter {
	f.ExcludeHiddenFromOthers = a.ExcludesHidden()
	f.ExcludeExplicit = a.ExcludesExplicit()
	return f
}

// ExcludesHidden reports whether a must not see books hidden from others.
func (a Audience) ExcludesHidden() bool { return a != Everything }

// ExcludesExplicit reports whether a must not see explicit books.
func (a Audience) ExcludesExplicit() bool { return a == Clean }

// Allows reports whether a sees b. It is the same rule Apply hands the store,
// for callers that already hold the row.
func (a Audience) Allows(b *database.Book) bool {
	if b == nil {
		return false
	}
	if a == Everything {
		return true
	}
	if b.HiddenFromOthers {
		return false
	}
	return a == Explicit || b.Explicit == nil || !*b.Explicit
}

// AllowsExplicitContent is what the Audiobookshelf permission block reports as
// accessExplicitContent.
func (a Audience) AllowsExplicitContent() bool { return a != Clean }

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

// ShowsExplicit reports whether userID opted into explicit content. A missing
// or unparsable row reads as false.
func ShowsExplicit(r PrefReader, userID string) (bool, error) {
	if r == nil || userID == "" {
		return false, nil
	}
	kv, err := r.GetUserPreferenceForUser(userID, PrefShowExplicit)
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

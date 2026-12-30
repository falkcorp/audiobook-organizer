// file: internal/plugins/maintenance/owner_ratings_fixer.go
// guid: 725511f7-7bda-459c-9691-fec27cc82882

package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

const ownerRatingsFixerID = "maintenance.owner-ratings"

const (
	orWouldCopy   = "would_copy"
	orSkipRated   = "skipped_own_rating"
	orSkipGone    = "skipped_gone"
	orSkipNoStars = "skipped_no_rating"
	orUnreadable  = "error_state_unreadable"
)

// ownerRatingsFixer gives the ratings from before each person had their own
// (one set per book, database.Book.UserRating*) to the server's owner. It
// copies: the book keeps its fields, which nothing shows any more, so an older
// version of the app still finds them. A book the owner has rated since, or
// whose rating they took back, is left alone, so a second run changes nothing.
type ownerRatingsFixer struct{ p *Plugin }

func newOwnerRatingsFixer(p *Plugin) *ownerRatingsFixer { return &ownerRatingsFixer{p: p} }

var (
	_ repairs.Fixer            = (*ownerRatingsFixer)(nil)
	_ repairs.PermissionScoped = (*ownerRatingsFixer)(nil)
)

func (f *ownerRatingsFixer) ID() string    { return ownerRatingsFixerID }
func (f *ownerRatingsFixer) Title() string { return "Copy old shared ratings to the owner" }
func (f *ownerRatingsFixer) Description() string {
	return "Ratings used to belong to the book and everyone saw the same stars. Now each person has their own. " +
		"This copies the old ratings to the server's owner: the active account with the configured owner email, or the only " +
		"active administrator. Another person can be named with the plan param user_id. A book that person has already rated is " +
		"left alone. Nothing else about the book or their listening changes. Undo with the apply operation's revert, which " +
		"refuses a book rated or listened to since."
}

func (f *ownerRatingsFixer) Meta() repairs.Meta {
	return repairs.Meta{Group: repairs.GroupMetadata, Rank: 6, Summary: "Copies the ratings from before each person had their own to the owner."}
}

// RequiredPermissions: it writes another person's data, as the read-status
// imports do.
func (f *ownerRatingsFixer) RequiredPermissions() []auth.Permission {
	return []auth.Permission{auth.PermUsersManage}
}

// UserStateOnly: the books a repair must leave to the owner get their rating
// too, since nothing of the book is written.
func (f *ownerRatingsFixer) UserStateOnly() bool { return true }

func (f *ownerRatingsFixer) Writes() []bookres.Resource {
	return []bookres.Resource{bookres.UserState, bookres.Operations}
}

type orRowState struct {
	User string `json:"user"`
}

type orDecision struct {
	user, book   string
	expect, next undo.UserStateSnapshot
}

// ratingsOwner is the account the old ratings go to.
func ratingsOwner(users UserReadStateStore, named string) (*database.User, error) {
	if named != "" {
		u, err := activeUser(users, named)
		if err == nil && u == nil {
			err = fmt.Errorf("%s: user_id %s is not an active user", ownerRatingsFixerID, named)
		}
		return u, err
	}
	all, err := users.ListUsers()
	if err != nil {
		return nil, err
	}
	all = slices.DeleteFunc(all, func(u database.User) bool { return u.Status != "active" })
	for _, is := range []func(database.User) bool{
		func(u database.User) bool { return auth.IsOwnerEmail(u.Email, config.Snapshot().OwnerEmail) },
		func(u database.User) bool { return slices.Contains(u.Roles, auth.SeedRoleAdmin) },
	} {
		var found []database.User
		for _, u := range all {
			if is(u) {
				found = append(found, u)
			}
		}
		if len(found) == 1 {
			return &found[0], nil
		}
	}
	return nil, fmt.Errorf("%s: cannot tell which account is the owner's: no single active account has the configured owner email, and there is not exactly one active administrator. Name one with user_id", ownerRatingsFixerID)
}

func (f *ownerRatingsFixer) storeVia(ctx context.Context) (OpsStore, UserReadStateStore, error) {
	st := f.p.fixerStores(ctx)
	if st == nil || st.OpsStore() == nil {
		return nil, nil, errors.New("database not initialized")
	}
	us := st.UserReadStateStore()
	if us == nil {
		return nil, nil, fmt.Errorf("%s: the store cannot read and write a person's ratings", ownerRatingsFixerID)
	}
	return st.OpsStore(), us, nil
}

// Plan lists every live book with an old rating.
func (f *ownerRatingsFixer) Plan(ctx context.Context, raw json.RawMessage, rep repairs.Reporter) ([]repairs.Row, error) {
	store, us, err := f.storeVia(ctx)
	if err != nil {
		return nil, err
	}
	var params struct {
		UserID string `json:"user_id"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, fmt.Errorf("%s: parse params: %w", ownerRatingsFixerID, err)
		}
	}
	all, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return nil, fmt.Errorf("GetAllBooksCore: %w", err)
	}
	rated := slices.DeleteFunc(all, func(b database.BookCore) bool { return b.IsRetired() || !oldRating(&b).Rated() })
	if len(rated) == 0 {
		return nil, nil
	}
	owner, err := ratingsOwner(us, strings.TrimSpace(params.UserID))
	if err != nil {
		return nil, err
	}
	rows := make([]repairs.Row, len(rated))
	var done atomic.Int64
	// Each worker writes only its own row.
	err = taskkit.RunItems(ctx, rep, indexesOf(len(rated)), func(_ context.Context, i int) error {
		defer done.Add(1)
		rows[i] = f.decide(us, owner.ID, &rated[i])
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: titleRepairWorkers(),
		ErrMode:     taskkit.ErrModeCollect,
		// Label runs inside the workers: it reads only the atomic.
		Label: func(_, total int) string { return fmt.Sprintf("Old ratings %d/%d", done.Load(), total) },
	})
	return rows, err
}

func (f *ownerRatingsFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	store, us, err := f.storeVia(ctx)
	if err != nil {
		return repairs.Row{}, err
	}
	var st orRowState
	if err := json.Unmarshal(planned.State, &st); err != nil || st.User == "" {
		return repairs.Row{}, fmt.Errorf("row %s: the plan stored no person: %w", planned.RowID, err)
	}
	b, err := store.GetBookByID(planned.RowID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read book %s: %w", planned.RowID, err)
	}
	if b == nil || b.IsRetired() {
		return orSkip(repairs.Row{RowID: planned.RowID, BookIDs: []string{planned.RowID}, Title: planned.Title, State: planned.State},
			orSkipGone, "the book is no longer in the library"), nil
	}
	core := b.Core()
	return f.decide(us, st.User, &core), nil
}

// oldRating is the book's rating from before each person had their own. When it
// was given is not known, so it is undated and loses to any later rating.
func oldRating(b *database.BookCore) *database.UserRating {
	r := &database.UserRating{Overall: b.UserRatingOverall, Story: b.UserRatingStory, Performance: b.UserRatingPerformance}
	if b.UserRatingNotes != nil {
		r.Notes = *b.UserRatingNotes
	}
	return r
}

func (f *ownerRatingsFixer) decide(us UserReadStateStore, user string, b *database.BookCore) repairs.Row {
	state, _ := json.Marshal(orRowState{User: user})
	r := repairs.Row{RowID: b.ID, BookIDs: []string{b.ID}, Title: b.Title, Risk: repairs.RiskLow, State: state}
	old := oldRating(b)
	if !old.Rated() {
		return orSkip(r, orSkipNoStars, "the book has no old rating")
	}
	cur, err := undo.ReadUserStateSnapshot(us, user, b.ID)
	if err != nil {
		r.Risk = repairs.RiskReview
		return orSkip(r, orUnreadable, err.Error())
	}
	if cur.State != nil && cur.State.Rating != nil {
		r.Current = orDisplay(cur.State.Rating)
		return orSkip(r, orSkipRated, "this person has rated the book since, or took their rating back")
	}
	next := arsCopyState(cur.State, user, b.ID)
	next.Rating = old
	r.Class, r.Reason = orWouldCopy, "the book's old rating becomes the owner's"
	r.Current, r.Proposed = map[string]string{"rating": "(none)"}, orDisplay(old)
	r.Detail = &orDecision{user: user, book: b.ID, expect: cur, next: undo.UserStateSnapshot{State: next, Positions: cur.Positions}}
	r.Fingerprint = orFingerprint(r, append(arsStateSummary(cur), user, fmt.Sprint(orDisplay(old)))...)
	return r
}

func orSkip(r repairs.Row, kind, why string) repairs.Row {
	r.Class, r.Skipped, r.SkipReason, r.Reason = kind, kind, why, why
	r.Fingerprint = orFingerprint(r)
	return r
}

func orFingerprint(r repairs.Row, parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(append([]string{r.RowID, r.Class}, parts...), "\x00")))
	return hex.EncodeToString(sum[:])[:32]
}

func orDisplay(r *database.UserRating) map[string]string {
	out := map[string]string{}
	for name, stars := range map[string]*float64{"overall": r.Overall, "story": r.Story, "performance": r.Performance} {
		if stars != nil {
			out[name] = strconv.FormatFloat(*stars, 'f', -1, 64)
		}
	}
	if r.Notes != "" {
		out["notes"] = r.Notes
	}
	return out
}

func (f *ownerRatingsFixer) Apply(ctx context.Context, w *repairs.Writer, fresh repairs.Row) error {
	d, ok := fresh.Detail.(*orDecision)
	if !ok || d == nil {
		return fmt.Errorf("%s: row %s carries no decision", ownerRatingsFixerID, fresh.RowID)
	}
	return w.SetUserState(ctx, d.user, d.book, d.expect, d.next)
}

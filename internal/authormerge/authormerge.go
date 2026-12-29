// file: internal/authormerge/authormerge.go
// guid: 7d3e9a51-2c84-4b6f-a0e7-5f19c3d82b46

// Package authormerge is the journaled write path every author merge shares:
// moving one book's credits off the merged author, and removing the merged author
// (database.MergeDeleteAuthorOf). Each write is journaled in the operation's undo
// ledger BEFORE it is made, as author_merge_credits / author_merge_delete rows the
// revert engine reverses (undo/author_merge.go), and a row whose write is refused
// is voided, so a row that stands always describes a write that happened.
//
// The Authors view merge (entities.author-merge, ai.author-scan-apply), the AI
// dedup apply (ai.author-merge-apply) and the maintenance merges
// (author-duplicate-merge, author-conjunction-repair, author-strip-merge,
// author-id-repair) all go through it, so every author merge is undoable the
// same way. Each caller still decides which books to move and what their credits
// become; this package only makes the write and its ledger row.
package authormerge

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/oklog/ulid/v2"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// JournalStore writes undo-ledger rows.
type JournalStore interface {
	CreateOperationChange(change *database.OperationChange) error
}

// Step writes one undo-ledger row BEFORE the write it describes and returns the
// function that voids it when that write is refused. A failed journal write is
// returned: the caller must not make the write (an unjournaled merge cannot be
// undone, and must never happen silently).
func Step(store JournalStore, opID string, row *database.OperationChange) (void func() error, err error) {
	if opID == "" {
		return nil, fmt.Errorf("no operation id to journal the undo row under")
	}
	row.ID = ulid.Make().String()
	row.OperationID = opID
	if err := database.RecordOperationChange(store, row); err != nil {
		return nil, err
	}
	return func() error {
		voided := *row
		now := time.Now()
		// RevertedAt is the wall time; the store stamps RevertedSeq, the order the
		// undo decisions use, as it writes a row that is born reverted.
		voided.RevertedAt, voided.Voided = &now, true
		return database.RecordOperationChange(store, &voided)
	}, nil
}

// CreditsStore is what MoveCredits reads and writes.
type CreditsStore interface {
	JournalStore
	GetBookByID(id string) (*database.Book, error)
	GetBookAuthors(bookID string) ([]database.BookAuthor, error)
	SetBookAuthors(bookID string, authors []database.BookAuthor) error
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
}

// CreditMove is one book's credits moving off FromID onto IntoID.
type CreditMove struct {
	BookID         string
	FromID, IntoID int
	// Into is written as the book's denormalized Author when its primary is
	// repointed. Every caller passes the keep author's row. Left nil, the
	// Author is cleared rather than left naming FromID (readers then fall back
	// to an AuthorID lookup); ModifyBook and ModifyBookCredits write that nil.
	Into *database.Author
	// Before is the book's junction as the caller read it; After is what the
	// caller wants it to be.
	Before, After []database.BookAuthor
	// PrimaryBefore is the book's primary AuthorID as the caller read it. The
	// primary is repointed only when it names FromID.
	PrimaryBefore *int
	// Locks, when set, makes the write respect the user's field locks: the book's
	// locks are read inside the one commit that writes its credits and primary
	// (database.ModifyBookCreditsRespectingLocks), and a book whose author the
	// user locked is left exactly as it is (its row voided, ErrBookLocked
	// returned). Opt-in, because the Authors view merge is a human act and must
	// not be blocked by a lock; the maintenance merges set it. With Locks set
	// every write goes through the store's ModifyBookCredits, whatever the move
	// changes (a co-author's credit with no primary repoint included), and a
	// store without that capability is refused before anything is journaled:
	// there is no fallback to a separate credit write with a window before it.
	//
	// A guarded move is also a compare-and-set: it writes After only if the
	// book's credits, read inside the commit, are still Before (author, role and
	// position of every credit), and refuses with ErrCreditsChanged otherwise, so
	// it never writes back a list a person edited since the caller read it. A
	// book whose row is gone is refused with ErrBookGone: there is no row for a
	// lock to protect and nothing the caller decided on.
	Locks database.MetadataFieldStateReader
}

// ErrBookLocked: a move with CreditMove.Locks set left the book alone because the
// user locked its author. Nothing was written and the move's row was voided.
var ErrBookLocked = errors.New("book left as it is: its author is locked by the user")

// ErrCreditsChanged: a move with CreditMove.Locks set found the book's credits
// different from CreditMove.Before inside the commit, so what the caller decided
// no longer describes the book. Nothing was written and the move's row was voided.
var ErrCreditsChanged = errors.New("book credits changed since they were read")

// ErrBookGone: a move with CreditMove.Locks set found no book row inside the
// commit. Nothing was written and the move's row was voided.
var ErrBookGone = errors.New("book no longer exists")

// MoveResult reports a MoveCredits that wrote the junction.
type MoveResult struct {
	// PrimaryRepointed: the primary named FromID and now names IntoID.
	PrimaryRepointed bool
	// Problems are failures after the junction moved: the primary could not be
	// repointed, or the row could not be updated to what was stored. The credits
	// did move; a caller that requires the primary to move counts these.
	Problems []string
	// PrimaryErr is set when the primary write failed (not when it was skipped
	// because the book is gone or another writer repointed it meanwhile). The
	// book then still names FromID as its primary, so a caller does not delete
	// FromID.
	PrimaryErr error
}

// errPrimaryMoved aborts MoveCredits' locked write when the book's primary no
// longer names FromID: the credits then move on their own, without the keep
// author the repoint would have brought.
var errPrimaryMoved = errors.New("primary no longer names the merged author")

// MoveCredits journals the move as an author_merge_credits row, writes After,
// and repoints the primary when it names FromID. An error means nothing was
// written (the row could not be built or recorded, or the write was refused
// and the row voided).
//
// A book whose primary moves to IntoID is credited to it too (IntoID appended
// to After when absent): a primary-only book, whose junction never credited
// FromID, otherwise ends with a primary its credits do not name. That append
// is made only when the repoint lands, so it goes through the store's
// database.BookCreditsModifier (ModifyBookCredits), which writes the junction and the row under the same
// locks: the primary is checked, repointed and credited in one write, and a
// book another writer moved off FromID meanwhile gets After alone. A store
// without that capability gets no append (the junction is written, then the
// primary repointed, as two writes): appending in a separate write ahead of
// the repoint is what credited IntoID on books whose primary never moved to it.
func MoveCredits(store CreditsStore, opID string, m CreditMove) (MoveResult, error) {
	var res MoveResult
	primaryChanged := m.PrimaryBefore != nil && *m.PrimaryBefore == m.FromID
	after := slices.Clone(m.After)
	modifier, canModify := database.AsCapability[database.BookCreditsModifier](store)
	guarded := m.Locks != nil
	if guarded && !canModify {
		return res, fmt.Errorf("move credits of book %s: %w: store is %T", m.BookID, database.ErrBookCreditsUnsupported, store)
	}
	// A guarded move writes through ModifyBookCredits whatever it changes: its
	// lock check and its write must be one commit. A guarded move that changes
	// nothing (the junction never credited FromID and the primary is not its)
	// writes nothing, as an unguarded one does not.
	atomic := canModify && (primaryChanged || (guarded && !undo.SameJunction(m.Before, after)))
	withKeep := after
	if canModify && primaryChanged && !slices.ContainsFunc(after, func(ba database.BookAuthor) bool { return ba.AuthorID == m.IntoID }) {
		withKeep = append(slices.Clone(after), database.BookAuthor{BookID: m.BookID, AuthorID: m.IntoID, Role: "author", Position: len(after)})
	}
	// Journaled as the write is expected to land (keep credited, primary
	// repointed), BEFORE it; rewritten below to what was stored when it lands
	// differently.
	journaled := slices.Clone(withKeep)
	move := undo.AuthorCreditsMove{FromAuthorID: m.FromID, IntoAuthorID: m.IntoID, CreditsAfter: &journaled, PrimaryChanged: primaryChanged}
	if primaryChanged {
		k := m.IntoID
		move.PrimaryAfter = &k
	}
	var primaryBefore *int
	if m.PrimaryBefore != nil {
		v := *m.PrimaryBefore
		primaryBefore = &v
	}
	before := undo.TitleRelinkCreditsSnapshot{AuthorID: primaryBefore, Credits: slices.Clone(m.Before)}
	if primaryChanged {
		// The repoint replaces the book's display copy of its author, which can
		// name someone else than the primary id does.
		stored, gerr := store.GetBookByID(m.BookID)
		if gerr != nil {
			return res, fmt.Errorf("read the author of book %s: %w", m.BookID, gerr)
		}
		if stored != nil {
			before.Author, before.AuthorKnown = stored.Author, true
		}
	}
	row, err := undo.NewAuthorCreditsRow(undo.ChangeTypeAuthorMergeCredits, m.BookID, before, move)
	if err != nil {
		return res, fmt.Errorf("undo row not built: %w", err)
	}
	void, err := Step(store, opID, row)
	if err != nil {
		return res, fmt.Errorf("undo row not recorded: %w", err)
	}
	refused := func(what string, err error) (MoveResult, error) {
		if verr := void(); verr != nil {
			return res, fmt.Errorf("%s: %w (and its undo row could not be voided: %v)", what, err, verr)
		}
		return res, fmt.Errorf("%s: %w", what, err)
	}
	rewrite := func(what string) {
		ov, merr := json.Marshal(before)
		var nv []byte
		if merr == nil {
			nv, merr = json.Marshal(move)
		}
		if merr == nil {
			row.OldValue, row.NewValue = string(ov), string(nv)
			merr = database.RecordOperationChange(store, row)
		}
		if merr != nil {
			res.Problems = append(res.Problems, fmt.Sprintf("undo row not updated %s: %v", what, merr))
		}
	}
	// notRepointed: the row must not claim a repoint that did not happen. A
	// row that still claimed it made the revert read the untouched primary as
	// "already back" and then refuse the junction as changed since.
	notRepointed := func() {
		move.PrimaryChanged, move.PrimaryAfter = false, nil
		journaled = append(journaled[:0], after...)
	}

	// displaced is the display copy the repoint replaced, read inside its write:
	// another writer can have changed it since the row was journaled.
	var displaced *database.Author
	authorChanged := false
	recordDisplaced := func() (changed bool) {
		if before.AuthorKnown && undo.SameAuthorCopy(before.Author, displaced) {
			return false
		}
		before.Author, before.AuthorKnown = displaced, true
		return true
	}

	wrote := false
	if atomic {
		creditsOnly := false
		mutate := func(cur *database.Book, credits *database.BookCreditsEdit) error {
			if guarded && !undo.SameJunction(credits.Authors, m.Before) {
				// The caller built After from Before. The credits it finds are someone
				// else's now, and After over them is a write nobody decided.
				return ErrCreditsChanged
			}
			markForTags(cur)
			if !primaryChanged {
				// A co-author's credit: the junction moves, the primary is not touched.
				creditsOnly = true
				credits.Authors = slices.Clone(after)
				return nil
			}
			if cur.AuthorID == nil || *cur.AuthorID != m.FromID {
				if !guarded {
					return errPrimaryMoved
				}
				// The primary moved off FromID meanwhile: the credits move alone,
				// in this same commit, without the keep author the repoint brings.
				creditsOnly = true
				credits.Authors = slices.Clone(after)
				return nil
			}
			id := m.IntoID
			cur.AuthorID = &id
			displaced = cur.Author
			cur.Author = nil
			if m.Into != nil {
				into := *m.Into
				cur.Author = &into
			}
			credits.Authors = slices.Clone(withKeep)
			return nil
		}
		var (
			book *database.Book
			held []string
			merr error
		)
		if guarded {
			book, held, merr = database.ModifyBookCreditsRespectingLocks(modifier, m.Locks, m.BookID, mutate)
		} else {
			book, _, merr = modifier.ModifyBookCredits(m.BookID, mutate)
		}
		switch {
		case len(held) > 0:
			// Left as it is: the row describes nothing.
			return refused("move credits and primary author", ErrBookLocked)
		case merr == nil && book != nil && creditsOnly:
			wrote = true
			notRepointed()
		case merr == nil && book != nil:
			wrote = true
			res.PrimaryRepointed = true
			authorChanged = recordDisplaced()
		case merr != nil && !errors.Is(merr, errPrimaryMoved):
			// One write: nothing moved, so the row describes nothing.
			return refused("move credits and primary author", merr)
		case guarded && merr == nil && book == nil:
			// A guarded move is refused for a book with no row, not written through
			// SetBookAuthors below: the commit it was promised never happened.
			return refused("move credits and primary author", ErrBookGone)
		default:
			// Unguarded only (a guarded move never reaches here): the primary moved
			// off FromID meanwhile, or the book row is gone (a ghost's junction
			// outlives it): the credits move alone.
			notRepointed()
		}
	}
	// A move that only repoints the primary (the book's junction never credited
	// FromID) leaves the junction as it is rather than rewriting it unchanged.
	if !wrote && !undo.SameJunction(m.Before, after) {
		if err := store.SetBookAuthors(m.BookID, slices.Clone(after)); err != nil {
			return refused("set book authors", err)
		}
		if _, _, err := database.ModifyLiveBook(store, m.BookID, func(cur *database.Book) error {
			markForTags(cur)
			return nil
		}); err != nil {
			res.Problems = append(res.Problems, fmt.Sprintf("credits moved but the book could not be marked for write-back, so its files keep the old author: %v", err))
		}
	}
	// The store may normalize what it was given (positions); the revert is a
	// compare-and-set against the stored junction, so journal what is stored.
	if stored, gerr := store.GetBookAuthors(m.BookID); gerr == nil && !undo.SameJunction(stored, journaled) {
		journaled = append(journaled[:0], stored...)
		rewrite("to the stored credits")
	} else if authorChanged {
		rewrite("to the author it replaced")
	} else if atomic && primaryChanged && !res.PrimaryRepointed {
		rewrite("after its primary author was not repointed")
	}
	if !primaryChanged || atomic {
		return res, nil
	}
	// No BookCreditsModifier: the primary is its own write, under the book's
	// write lock, only when it still names FromID, so a column another writer
	// commits meanwhile is not reverted (audit A1#15).
	_, upErr := store.ModifyBook(m.BookID, func(cur *database.Book) error {
		if cur.AuthorID == nil || *cur.AuthorID != m.FromID {
			return database.ErrSkipBookWrite
		}
		id := m.IntoID
		cur.AuthorID = &id
		displaced = cur.Author
		cur.Author = nil
		if m.Into != nil {
			into := *m.Into
			cur.Author = &into
		}
		markForTags(cur)
		wrote = true
		return nil
	})
	if upErr == nil && wrote {
		res.PrimaryRepointed = true
		if recordDisplaced() {
			rewrite("to the author it replaced")
		}
		return res, nil
	}
	if upErr != nil {
		res.PrimaryErr = upErr
		res.Problems = append(res.Problems, fmt.Sprintf("credits moved but its primary author could not be repointed: %v", upErr))
	}
	notRepointed()
	rewrite("after its primary author was not repointed")
	return res, nil
}

// DeleteStore is what MergeDelete reads and writes. The merge-delete itself is
// the store's database.AuthorMergeDeleter capability, and the name entry's
// holder is read through its database.AuthorNameHolderReader capability.
type DeleteStore interface {
	JournalStore
	GetAuthorAliases(authorID int) ([]database.AuthorAlias, error)
}

// DeleteResult reports a MergeDelete that removed the author.
type DeleteResult struct {
	Deleted *database.AuthorMergeDeleteResult
	// Problems: the row could not be updated to what the delete moved. The
	// author is gone; the undo then lacks what the snapshot missed.
	Problems []string
}

// MergeDelete journals an author_merge_delete row, merge-deletes from into into
// (database.MergeDeleteAuthorOf) and rewrites the row with exactly what the
// delete moved (only the delete knows the inbound redirects). An error means the
// author was not deleted; a refused delete voids its row.
func MergeDelete(store DeleteStore, opID string, from, into database.Author) (DeleteResult, error) {
	var out DeleteResult
	aliases, err := store.GetAuthorAliases(from.ID)
	if err != nil {
		return out, fmt.Errorf("its aliases could not be read for the undo row: %w", err)
	}
	snap := undo.AuthorSnapshot{ID: from.ID, Name: from.Name}
	for _, al := range aliases {
		snap.Aliases = append(snap.Aliases, undo.AuthorAliasSnapshot{ID: al.ID, Name: al.AliasName, Type: al.AliasType})
	}
	// The holder is read the way the restore and the undo preflight read it
	// (the raw entry, counted only for a live row), not through GetAuthorByName,
	// which follows a redirect, so the row records what the restore will judge.
	//
	// This read is provisional: after the delete, MergeSnapshotFrom replaces it
	// with what the delete itself saw under its locks (OwnedNameIndex). It stays
	// strict anyway, refusing the merge on a store that cannot read the holder,
	// because the provisional value is exactly what the undo reads when that
	// rewrite fails (a Problem, the author already gone), and a guessed value
	// there either drops the restored author's name entry or lets the restore
	// claim one it never held. Strict costs no merge in practice: the stores that
	// can merge-delete (database.AuthorMergeDeleter: PebbleStore, MockStore) can
	// all read the holder.
	names, ok := database.AsCapability[database.AuthorNameHolderReader](store)
	if !ok {
		return out, fmt.Errorf("this store cannot read the author name index for the undo row")
	}
	holder, err := names.AuthorNameHolder(from.Name)
	if err != nil {
		return out, fmt.Errorf("its name entry could not be read for the undo row: %w", err)
	}
	snap.SharedNameIndex = holder != 0 && holder != from.ID
	value := undo.AuthorMergeDelete{IntoAuthorID: into.ID, IntoName: into.Name}
	row, err := undo.NewAuthorDeleteRow(undo.ChangeTypeAuthorMergeDelete, snap, value)
	if err != nil {
		return out, fmt.Errorf("undo row not built: %w", err)
	}
	void, err := Step(store, opID, row)
	if err != nil {
		return out, fmt.Errorf("undo row not recorded: %w", err)
	}
	res, err := database.MergeDeleteAuthorOf(store, from.ID, into.ID)
	if err != nil {
		if verr := void(); verr != nil {
			return out, fmt.Errorf("%w (and its undo row could not be voided: %v)", err, verr)
		}
		return out, err
	}
	out.Deleted = res
	if exact := undo.MergeSnapshotFrom(from, res); !SameSnapshot(exact, snap) {
		fixed, ferr := undo.NewAuthorDeleteRow(undo.ChangeTypeAuthorMergeDelete, exact, value)
		if ferr == nil {
			row.OldValue = fixed.OldValue
			ferr = database.RecordOperationChange(store, row)
		}
		if ferr != nil {
			out.Problems = append(out.Problems, fmt.Sprintf("undo row not updated to what the delete moved: %v", ferr))
		}
	}
	return out, nil
}

// SameSnapshot compares two delete snapshots field by field.
func SameSnapshot(a, b undo.AuthorSnapshot) bool {
	return a.ID == b.ID && a.Name == b.Name && a.SharedNameIndex == b.SharedNameIndex &&
		slices.Equal(a.Aliases, b.Aliases) && slices.Equal(a.InboundTombstones, b.InboundTombstones)
}

// markForTags marks a book whose author credits change for write-back, so its
// files get the new author.
func markForTags(b *database.Book) {
	was := *b
	database.MarkTagChanges(&was, b, true)
}

// file: internal/plugins/metafetch/audible_fill_edition.go
// guid: 75ec7a13-5608-4c62-b39b-bf5ea6fa7857

package metafetch

// The right edition's ASIN. A book can carry the ASIN of another recording, or
// of its own recording in another country's store (each store numbers it on its
// own; the app asks the US store). Either way the US lookup gives it nothing or
// the wrong details. The ASIN is replaced only when a US product is proven to
// be the recording the book holds:
//
//   - its stored ASIN is another store's, that store's record fits the book, and
//     exactly one US product has the same narrators and the same length; or
//   - the book names a narrator, and exactly one US product fits the book's
//     title, author, narrator and length.
//
// A book whose ASIN does not fit and that has no such proof is listed for a
// person. The proven product's values also replace what the wrong record had
// put on the book (description, publisher, year, ISBN and so on): the wrong
// record is often another volume, and its description would stay for good.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

const (
	// editionMaxDiffMin is the largest difference, in minutes, between the
	// book's length and the proven product's. On a long book 5% would let
	// another recording through.
	editionMaxDiffMin = 5
	// editionMaxLookups bounds the products looked up for one book.
	editionMaxLookups = 6
)

// Why an ASIN is in doubt.
const (
	editionOtherLength   = "length_differs"
	editionOtherNarrator = "narrator_differs"
	editionOtherBook     = "another_book"
	editionNotInStore    = "not_in_store"
	editionRejected      = "rejected" // a person rejected this record for the book
)

// errEditionChangedMeanwhile aborts a correction whose book changed.
var errEditionChangedMeanwhile = errors.New("asin changed or locked, or book retired, during the search")

// fillEdition is one book whose ASIN did not fit.
type fillEdition struct {
	BookID   string `json:"book_id"`
	Title    string `json:"title"`
	Narrator string `json:"narrator,omitempty"`
	Minutes  int    `json:"minutes"`
	ASIN     string `json:"asin"`
	Reason   string `json:"reason"`
	// NewASIN is the proven edition's; empty for a book left to a person.
	NewASIN string `json:"new_asin,omitempty"`
	// Detail says what the stored ASIN's record is, and why nothing is proven.
	Detail string `json:"detail,omitempty"`
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func narratorCredit(id *metadata.AudibleIdentity) string { return strings.Join(id.Narrators, ", ") }

// otherNarrator reports whether the book names a narrator the product does not.
// A narrator that is only the author's name says nothing: files often carry the
// author there.
func otherNarrator(b *database.Book, authors []string, id *metadata.AudibleIdentity) bool {
	agree, known := metafetch.PeopleAgree(deref(b.Narrator), narratorCredit(id))
	if !known || agree {
		return false
	}
	isAuthor, _ := metafetch.PeopleAgree(deref(b.Narrator), strings.Join(authors, ", "))
	return !isAuthor
}

func editionLengthFits(bookSec, productMin int) bool {
	return sameRecording(bookSec, productMin) &&
		math.Abs(float64(onceThrough(bookSec, float64(productMin)*60))/60-float64(productMin)) <= editionMaxDiffMin
}

// rightEdition checks that the stored ASIN's record (id, nil when the US store
// has none) is the recording the book holds, and replaces the ASIN when another
// is proven. It returns the record to fill from; settled false means the book
// was not decided.
func (r *audibleFillRun) rightEdition(ctx context.Context, sub *fillSubject, facts asinBookFacts, id *metadata.AudibleIdentity) (use *metadata.AudibleIdentity, settled bool, err error) {
	b := sub.b
	row := fillEdition{BookID: b.ID, Title: b.Title, Narrator: deref(b.Narrator), Minutes: facts.RuntimeSec / 60, ASIN: sub.asin}
	var foreign *metadata.AudibleIdentity
	switch {
	case id == nil:
		row.Reason = editionNotInStore
		if foreign, err = r.newClient().LookupIdentityInOtherStores(ctx, sub.asin); err != nil {
			return nil, false, r.hostError(ctx, b.ID, "Audible lookup in other stores", err, &r.lookupFails)
		}
		if foreign != nil {
			row.Detail = "in another country's store"
			if ok, _, _ := confirmProduct(facts, *foreign); !ok || !editionLengthFits(facts.RuntimeSec, foreign.RuntimeMin) || otherNarrator(b, sub.authors, foreign) {
				row.Detail = fmt.Sprintf("in another country's store: %q, read by %s, %d minutes", foreign.Title, narratorCredit(foreign), foreign.RuntimeMin)
				foreign = nil
			}
		}
	default:
		ok, _, detail := confirmProduct(facts, *id)
		known := facts.RuntimeSec > 0 && id.RuntimeMin > 0
		switch {
		case known && !sameRecording(facts.RuntimeSec, id.RuntimeMin):
			row.Reason = editionOtherLength
		case ok && otherNarrator(b, sub.authors, id):
			row.Reason = editionOtherNarrator
		case !ok:
			row.Reason = editionOtherBook
		default:
			rejected, err := audibleRecordRejected(r.store, b.ID, id.Title, sub.asin, normISBN13(id.ISBN))
			if err != nil {
				r.bookError(b.ID, "read owner rejections", err)
				return nil, false, nil
			}
			if !rejected {
				return id, true, nil
			}
			row.Reason = editionRejected
		}
		row.Detail = fmt.Sprintf("%q, read by %s, %d minutes", id.Title, narratorCredit(id), id.RuntimeMin)
		if detail != "" {
			row.Detail += "; " + detail
		}
	}

	if sub.locks.Locked(database.FieldKeyASIN) {
		return id, true, nil // a person settled the ASIN
	}
	if !r.recheck {
		undone, err := r.clearedByPerson(b.ID, fillField{key: database.FieldKeyASIN})
		if err != nil {
			r.bookError(b.ID, "read change history", err)
			return nil, false, nil
		}
		if undone {
			return id, true, nil
		}
	}
	proven, why, err := r.provenEdition(ctx, sub, facts, foreign)
	if err != nil {
		return nil, false, r.hostError(ctx, b.ID, "Audible edition search", err, &r.lookupFails)
	}
	r.lookupFails.Store(0)
	if proven == nil {
		row.Detail = strings.TrimPrefix(row.Detail+"; "+why, "; ")
		r.asinDoubt.Add(1)
		r.noteEdition(row)
		if foreign != nil {
			return foreign, true, nil // right recording, only not sold in the US
		}
		return id, true, nil
	}
	row.NewASIN = strings.TrimSpace(proven.ASIN)
	wrong := id
	if wrong == nil {
		wrong = foreign
	}
	if ok, err := r.replaceASIN(ctx, sub, proven, wrong); err != nil || !ok {
		return nil, false, err
	}
	r.asinCorrected.Add(1)
	r.noteEdition(row)
	r.openWrongCover(ctx, sub, wrong, proven)
	return proven, true, nil
}

// fromRecord reports whether had, the book's value of f, is the record's.
// A description may be stored with other spacing or entities, or be the
// record's teaser.
func fromRecord(f fillField, had string, b *database.Book, id *metadata.AudibleIdentity) bool {
	from := f.value(b, id, "")
	if f.key == database.FieldKeyDescription {
		return (from != "" && sameText(had, from)) || isAudibleTeaser(had, id.Teaser)
	}
	return had == from
}

// openWrongCover opens the cover for replacing when it is the wrong record's
// picture. A picture that cannot be compared stays.
func (r *audibleFillRun) openWrongCover(ctx context.Context, sub *fillSubject, wrong, proven *metadata.AudibleIdentity) {
	if wrong == nil || wrong.CoverURL == "" || proven.CoverURL == "" || wrong.CoverURL == proven.CoverURL ||
		sub.locks.Locked(database.FieldKeyCoverURL) || (!bookHasCover(sub.b) && !r.covers.Has(sub.b.ID)) {
		return
	}
	same, err := r.covers.Shows(ctx, sub.b.ID, deref(sub.b.CoverURL), wrong.CoverURL)
	if err != nil {
		r.log.Warn("the cover could not be compared with the wrong record's; it stays: book_id=%s err=%s",
			logger.SanitizeLogValue(sub.b.ID), logger.SanitizeLogValue(err.Error()))
		return
	}
	if same {
		sub.open = replacingCover(sub.open)
	}
}

func (r *audibleFillRun) noteEdition(row fillEdition) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.editionRows) >= audibleFillSampleCap {
		r.dropped++
		return
	}
	r.editionRows = append(r.editionRows, row)
}

// provenEdition is the one US product proven to be the book's recording, or nil
// and why there is none. foreign is the book's own record in another store.
func (r *audibleFillRun) provenEdition(ctx context.Context, sub *fillSubject, facts asinBookFacts, foreign *metadata.AudibleIdentity) (proven *metadata.AudibleIdentity, why string, err error) {
	b := sub.b
	narrator := deref(b.Narrator)
	if foreign == nil {
		if _, known := metafetch.PeopleAgree(narrator, narrator); !known {
			return nil, "the book names no narrator", nil
		}
		if facts.RuntimeSec <= 0 {
			return nil, "the book's length is not known", nil
		}
	}
	client := r.newClient()
	found, err := searchAudible(ctx, client, asinPCacheView{reads: r.store, writer: r.raw}, b.ID, facts, metafetch.IdentitySearchCache{ReadOnly: r.dry})
	if err != nil {
		return nil, "", err
	}
	seen := map[string]bool{strings.ToUpper(sub.asin): true}
	for _, c := range found {
		key := strings.ToUpper(strings.TrimSpace(c.ASIN))
		if key == "" || seen[key] || !editionLengthFits(facts.RuntimeSec, c.RuntimeMin) {
			continue
		}
		seen[key] = true
		if ok, _, _ := confirmProduct(facts, c); !ok {
			continue
		}
		if len(seen) > editionMaxLookups {
			return nil, "too many editions fit", nil
		}
		// A search answer from the shared cache can lack the narrators.
		full, err := client.LookupIdentityByASIN(ctx, key)
		if err != nil {
			return nil, "", err
		}
		if full == nil || !strings.EqualFold(strings.TrimSpace(full.ASIN), key) || candidateManualOnly(*full) || !editionLengthFits(facts.RuntimeSec, full.RuntimeMin) {
			continue
		}
		if foreign != nil {
			if !metafetch.SamePeople(narratorCredit(foreign), narratorCredit(full)) || max(foreign.RuntimeMin-full.RuntimeMin, full.RuntimeMin-foreign.RuntimeMin) > 1 {
				continue
			}
		} else if agree, _ := metafetch.PeopleAgree(narrator, narratorCredit(full)); !agree {
			continue
		}
		if proven != nil {
			return nil, fmt.Sprintf("both %s and %s fit", proven.ASIN, full.ASIN), nil
		}
		proven = full
	}
	if proven == nil {
		return nil, "no edition has this narrator and length", nil
	}
	rejected, err := audibleRecordRejected(r.store, b.ID, proven.Title, proven.ASIN, normISBN13(proven.ISBN))
	if err != nil {
		return nil, "", err
	}
	if rejected {
		return nil, proven.ASIN + " fits, but was rejected for this book", nil
	}
	holders, err := r.store.GetBookIDsByISBNASIN("", "", strings.TrimSpace(proven.ASIN))
	if err != nil {
		return nil, "", err
	}
	for _, id := range holders {
		if id == b.ID {
			continue
		}
		o, err := r.store.GetBookByID(id)
		if err != nil {
			return nil, "", err
		}
		if o == nil || o.IsRetired() || (o.VersionGroupID != nil && b.VersionGroupID != nil && *o.VersionGroupID != "" && *o.VersionGroupID == *b.VersionGroupID) {
			continue
		}
		return nil, fmt.Sprintf("%s fits, but another book has it: %s", proven.ASIN, id), nil
	}
	return proven, "", nil
}

// replaceASIN writes the proven edition's ASIN, and its values over those the
// wrong record had supplied. ok false means the
// book changed meanwhile or could not be written; both are counted.
func (r *audibleFillRun) replaceASIN(ctx context.Context, sub *fillSubject, proven, wrong *metadata.AudibleIdentity) (ok bool, err error) {
	old, bookID := sub.asin, sub.b.ID
	apply := func(b *database.Book, locks database.FieldLocks) {
		asin := strings.TrimSpace(proven.ASIN)
		b.ASIN = &asin
		if wrong == nil {
			return
		}
		for _, f := range fillFields {
			// The narrator proved the edition, the cover is compared as a picture
			// (openWrongCover), and the explicit flag has its own write.
			if f.key == database.FieldKeyNarrator || f.key == database.FieldKeyCoverURL || f.set == nil || anyLocked(f, locks) {
				continue
			}
			had, err := database.RenderBookField(b, f.key)
			if err != nil || had == "" || !fromRecord(f, had, b, wrong) {
				continue
			}
			if to := f.value(b, proven, ""); to != "" && to != had {
				f.set(b, to)
			}
		}
	}
	if !r.dry {
		release, gone, err := holdBackfillBook(ctx, r.store.GetBookByID, bookID)
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			r.bookError(bookID, "lock book", err)
			return false, nil
		case gone:
			r.meanwhile.Add(1)
			return false, nil
		}
		defer release()
		_, err = r.writer.Modify(bookID, func(fresh *database.Book) error {
			locks, lerr := database.LoadFieldLocks(r.store, bookID)
			if lerr != nil {
				return fmt.Errorf("read field locks: %w", lerr)
			}
			if fresh.IsRetired() || !strings.EqualFold(strings.TrimSpace(deref(fresh.ASIN)), old) || locks.Locked(database.FieldKeyASIN) ||
				deref(fresh.Narrator) != deref(sub.b.Narrator) {
				return errEditionChangedMeanwhile
			}
			apply(fresh, locks)
			return nil
		})
		switch {
		case errors.Is(err, errEditionChangedMeanwhile):
			r.meanwhile.Add(1)
			return false, nil
		case err != nil:
			r.bookError(bookID, "write the right edition's asin", err)
			return false, nil
		}
		r.log.Info("replaced asin=%s with %s: book_id=%s", logger.SanitizeLogValue(old), logger.SanitizeLogValue(proven.ASIN), logger.SanitizeLogValue(bookID))
	}
	apply(sub.b, sub.locks)
	sub.asin = strings.TrimSpace(proven.ASIN)
	return true, nil
}

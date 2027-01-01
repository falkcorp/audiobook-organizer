// file: internal/audiobooks/filter_confirmed.go
// guid: e7041738-d142-4e20-9691-85c513171e94

package audiobooks

import (
	"errors"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// metadata:confirmed and metadata:unconfirmed are the rule automatic
// organizing follows (database.DetailsConfirmed): the match was applied, or a
// person set the title, author or series. The edits are rows of their own, so
// the filter is resolved to a set of book ids, like ident:.

// confirmedFilterWants maps a metadata: value to "wants confirmed"; ok is false
// for the values metadataFilterWantsApplied knows.
func confirmedFilterWants(v string) (want, ok bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "confirmed":
		return true, true
	case "unconfirmed":
		return false, true
	}
	return false, false
}

func isConfirmedFilter(f FieldFilter) bool {
	_, ok := confirmedFilterWants(f.Value)
	return ok && f.Field == "metadata"
}

var errConfirmedUnavailable = errors.New("this store cannot tell which books have confirmed details")

// resolveConfirmedFilters takes the metadata:confirmed filters out of
// f.FieldFilters and narrows f.RestrictToIDs, as a new set, to the books they
// select together.
func (svc *AudiobookService) resolveConfirmedFilters(f ListFilters) (ListFilters, error) {
	var yes, no bool
	rest := make([]FieldFilter, 0, len(f.FieldFilters))
	for _, ff := range f.FieldFilters {
		if !isConfirmedFilter(ff) {
			rest = append(rest, ff)
			continue
		}
		if want, _ := confirmedFilterWants(ff.Value); want != ff.Negated {
			yes = true
		} else {
			no = true
		}
	}
	if !yes && !no {
		return f, nil
	}
	ids := map[string]struct{}{}
	if yes != no {
		reader, ok := database.AsCapability[database.MetadataFieldStateReader](svc.store)
		if !ok {
			return f, errConfirmedUnavailable
		}
		books, err := svc.booksToConfirm(f)
		if err != nil {
			return f, err
		}
		confirmed, err := database.DetailsConfirmedAll(reader, len(books), func(i int) (string, *string) {
			return books[i].ID, books[i].MetadataReviewStatus
		})
		if err != nil {
			return f, err
		}
		for i := range books {
			if _, in := f.RestrictToIDs[books[i].ID]; confirmed[i] == yes && (in || f.RestrictToIDs == nil) {
				ids[books[i].ID] = struct{}{}
			}
		}
	}
	f.FieldFilters = rest
	f.RestrictToIDs = ids
	return f, nil
}

// booksToConfirm is every book the list can reach: the trash too when the
// request asks for it.
func (svc *AudiobookService) booksToConfirm(f ListFilters) ([]database.BookCore, error) {
	books, err := svc.store.GetAllBooksCore(0, 0)
	if err != nil {
		return nil, err
	}
	for _, ff := range f.FieldFilters {
		if ff.Field != "marked_for_deletion" {
			continue
		}
		trashed, err := svc.store.ListSoftDeletedBooks(0, 0, nil)
		if err != nil {
			return nil, err
		}
		for i := range trashed {
			books = append(books, trashed[i].Core())
		}
		break
	}
	return books, nil
}

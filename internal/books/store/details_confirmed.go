// file: internal/books/store/details_confirmed.go
// guid: 0ae11532-42e2-490c-9440-3e42132fdc40

package store

import (
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
)

// nameFields are the fields a book's place in the library is named after.
var nameFields = []string{FieldKeyTitle, FieldKeyAuthorName, FieldKeySeriesName}

// DetailsConfirmed reports whether book id's names can be trusted enough to
// name files after: its match was applied (MetadataApplied), or a person set
// its title, author or series. Automatic and bulk organizing moves no other
// book (organizer.Request.RequireConfirmedMetadata).
//
// Only a stored override value proves a person. A lock alone does not: repairs
// set those too, the older ones without saying so. An automatic fill
// (MetadataReviewAutoFilled) was never verified, so it doesn't count either.
func DetailsConfirmed(r MetadataFieldStateReader, id string, status *string) (bool, error) {
	if MetadataApplied(status) {
		return true, nil
	}
	states, err := r.GetMetadataFieldStates(id)
	if err != nil {
		return false, fmt.Errorf("read the edits of book %s: %w", id, err)
	}
	if len(states) > 0 {
		return slices.ContainsFunc(states, func(s MetadataFieldState) bool {
			return s.OverrideValue != nil && *s.OverrideValue != "" && *s.OverrideValue != "null" && slices.Contains(nameFields, s.Field)
		}), nil
	}
	legacy, err := ParseLegacyMetadataState(r, id)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(nameFields, func(f string) bool { return legacy[f].OverrideValue != nil }), nil
}

// DetailsConfirmedAll is DetailsConfirmed for n books, read on several workers;
// at gives book i's id and review status. A book that cannot be read is not
// confirmed, and the first such error is returned beside the full answer.
func DetailsConfirmedAll(r MetadataFieldStateReader, n int, at func(i int) (id string, status *string)) ([]bool, error) {
	out := make([]bool, n)
	var next atomic.Int64
	var once sync.Once
	var firstErr error
	var wg sync.WaitGroup
	for range min(n, runtime.NumCPU()) {
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < n; i = int(next.Add(1)) - 1 {
				id, status := at(i)
				ok, err := DetailsConfirmed(r, id, status)
				if err != nil {
					once.Do(func() { firstErr = err })
				}
				out[i] = ok
			}
		})
	}
	wg.Wait()
	return out, firstErr
}

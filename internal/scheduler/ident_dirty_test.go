// file: internal/scheduler/ident_dirty_test.go
// guid: edf322ca-86f8-44fe-ae0e-9594b386d982

package scheduler

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

type dirtyPages struct {
	page []database.IdentDirtyEntry
	err  error
}

func (d dirtyPages) IdentDirtyPage(string, int) ([]database.IdentDirtyEntry, error) {
	return d.page, d.err
}

func TestIdentDirtySetNonEmpty(t *testing.T) {
	sealed := errors.New("gotham vault sealed")
	for name, tc := range map[string]struct {
		store any
		want  bool
		err   error
	}{
		"no store":                  {nil, false, nil},
		"a store without the set":   {struct{}{}, true, nil},
		"an empty set":              {dirtyPages{}, false, nil},
		"a set holding a book":      {dirtyPages{page: []database.IdentDirtyEntry{{}}}, true, nil},
		"a set that cannot be read": {dirtyPages{err: sealed}, false, sealed},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := IdentDirtySetNonEmpty(tc.store)
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.want, got)
		})
	}
}

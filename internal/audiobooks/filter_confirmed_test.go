// file: internal/audiobooks/filter_confirmed_test.go
// guid: 910c0727-73b7-4d31-a7e8-4ae4f3c8cee7

package audiobooks

import (
	"slices"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

func TestConfirmedFilter(t *testing.T) {
	f := newIdentFixture(t)
	edited := f.byState[database.IdentUnasked][0]
	require.NoError(t, f.store.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: edited, Field: database.FieldKeyTitle, OverrideValue: new(`"Mine"`)}))
	confirmed := append(f.want(database.IdentApplied), edited)
	slices.Sort(confirmed)
	var rest []string
	for _, id := range f.want(database.AllIdentStates...) {
		if !slices.Contains(confirmed, id) {
			rest = append(rest, id)
		}
	}
	yes := FieldFilter{Field: "metadata", Value: "confirmed"}
	no := FieldFilter{Field: "metadata", Value: "unconfirmed"}
	negated := FieldFilter{Field: "metadata", Value: "confirmed", Negated: true}

	require.NoError(t, FirstInvalidFilterValue([]FieldFilter{yes, no}))
	require.True(t, HasIdentFilter([]FieldFilter{yes}), "an edit does not move the list cache's key")
	require.Equal(t, confirmed, f.list(t, defaultView(yes)))
	require.Equal(t, rest, f.list(t, defaultView(no)))
	require.Equal(t, rest, f.list(t, defaultView(negated)))
	require.Empty(t, f.list(t, defaultView(yes, no)))
	require.Equal(t, f.want(database.IdentHeld), f.list(t, defaultView(no, FieldFilter{Field: "review", Value: "no_match"})))

	n, err := f.svc.CountAudiobooksFiltered(t.Context(), defaultView(no))
	require.NoError(t, err)
	require.Equal(t, len(rest), n)

	trash := ListFilters{FieldFilters: []FieldFilter{no, {Field: "marked_for_deletion", Value: "true"}}}
	require.Equal(t, []string{f.other[1]}, f.list(t, trash))
}

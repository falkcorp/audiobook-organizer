// file: internal/plugins/maintenance/regroup_apply_runtime_test.go
// guid: 477a2530-dc0f-4b60-a826-7c7c67ea5a50

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// mkTimedBook creates a book with one file per runtime and returns its id and paths.
func mkTimedBook(t *testing.T, store database.Store, prefix, folder string, secs ...int) (string, []string) {
	t.Helper()
	id := prefix + ulid.Make().String()
	paths := make([]string, len(secs))
	for i := range secs {
		paths[i] = fmt.Sprintf("%s/%s-%d.mp3", folder, id, i)
	}
	_, err := store.CreateBook(&database.Book{ID: id, Title: "Book " + id, Format: "mp3", FilePath: paths[0]})
	require.NoError(t, err)
	for i, sec := range secs {
		require.NoError(t, store.CreateBookFile(&database.BookFile{
			ID: ulid.Make().String(), BookID: id, FilePath: paths[i], Format: "mp3",
			Duration: &sec, FileSize: int64(sec) * 8000,
		}))
	}
	return id, paths
}

func withPayload(t *testing.T, item database.ReviewItem, edit func(*regroupPayload)) database.ReviewItem {
	t.Helper()
	var p regroupPayload
	require.NoError(t, json.Unmarshal([]byte(item.Payload), &p))
	edit(&p)
	raw, err := json.Marshal(p)
	require.NoError(t, err)
	item.Payload = string(raw)
	return item
}

func requireLive(t *testing.T, store database.Store, ids ...string) {
	t.Helper()
	for _, id := range ids {
		b, err := store.GetBookByID(id)
		require.NoError(t, err)
		require.NotNil(t, b)
		require.False(t, b.IsSoftDeleted(), "book %s must not be merged away", id)
	}
}

func TestApplyMultidisc_RefusesAMemberThatIsNowBookLength(t *testing.T) {
	store := newApplyTestStore(t)
	a, _ := mkTimedBook(t, store, "a", "/lib/grown", 600)
	b, _ := mkTimedBook(t, store, "b", "/lib/grown", 9*3600)
	item := multidiscItem(t, "/lib/grown", []string{a, b})

	err := ApplyMultidisc(store, merge.NewService(store))(context.Background(), item)
	require.ErrorContains(t, err, "changed since this was suggested")
	require.True(t, database.IsNothingWritten(err), "the check precedes every write: %v", err)
	requireLive(t, store, a, b)

	// The same books, with the long one in front of the reviewer: their call.
	item = withPayload(t, item, func(p *regroupPayload) { p.RecommendationEvidence.BookLengthMembers = 1 })
	require.NoError(t, ApplyMultidisc(store, merge.NewService(store))(context.Background(), item))
}

// A combine that stopped halfway leaves one member holding several pieces, which
// together run as long as a book. Approving again must finish it.
func TestApplyMultidisc_HalfCombinedMemberIsNotABook(t *testing.T) {
	store := newApplyTestStore(t)
	a, pathsA := mkTimedBook(t, store, "a", "/lib/half", 3000, 3000, 3000)
	b, pathsB := mkTimedBook(t, store, "b", "/lib/half", 3000)
	item := withPayload(t, multidiscItem(t, "/lib/half", []string{a, b}), func(p *regroupPayload) {
		p.Files = append(pathsA, pathsB...)
	})
	require.NoError(t, ApplyMultidisc(store, merge.NewService(store))(context.Background(), item))
	files, err := store.GetBookFiles(a)
	require.NoError(t, err)
	require.Len(t, files, 4)
}

func TestApplyDuplicateOf_ChecksRuntimes(t *testing.T) {
	for _, tc := range []struct {
		name         string
		debris, real int
		seen         int
		refuse       string
	}{
		{"a piece merges into the longer book", 600, 10 * 3600, 0, ""},
		{"a member that grew is refused", 9 * 3600, 9 * 3600, 0, "changed since this was suggested"},
		{"a full copy the reviewer saw merges", 9 * 3600, 9*3600 + 60, 1, ""},
		{"a different recording is refused", 7 * 3600, 10 * 3600, 1, "is not a copy of"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newApplyTestStore(t)
			debris, _ := mkTimedBook(t, store, "a", "/lib/junk", tc.debris)
			canonical, _ := mkTimedBook(t, store, "z", "/lib/real", tc.real)
			cands := &fakeCandidates{byEntity: map[string][]database.DedupCandidate{debris: {pendingCand(debris, canonical)}}}
			item := withPayload(t, duplicateOfItem(t, "/lib/junk", []string{debris}), func(p *regroupPayload) {
				p.RecommendationEvidence.BookLengthMembers = tc.seen
			})
			err := ApplyDuplicateOf(store, merge.NewService(store), cands)(context.Background(), item)
			if tc.refuse == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.refuse)
			require.True(t, database.IsNothingWritten(err), "the check precedes every write: %v", err)
			requireLive(t, store, debris, canonical)
		})
	}
}

// Pieces with gaps, or of a book that is there whole, are joined by no action: a combine
// would play with gaps, a merge would add them to the whole book, a link would hide them.
func TestApply_RefusesPiecesThatMustNotBeJoined(t *testing.T) {
	store := newApplyTestStore(t)
	a, _ := mkTimedBook(t, store, "a", "/lib/pieces", 240)
	b, _ := mkTimedBook(t, store, "b", "/lib/pieces", 240)
	whole, _ := mkTimedBook(t, store, "z", "/lib/whole", 9*3600)
	item := withPayload(t, multidiscItem(t, "/lib/pieces", []string{a, b}), func(p *regroupPayload) {
		p.JoinRefused = "the library seems to have the whole book already"
	})
	cands := &fakeCandidates{byEntity: map[string][]database.DedupCandidate{a: {pendingCand(a, whole)}, b: {pendingCand(b, whole)}}}
	for name, apply := range map[string]func(context.Context, database.ReviewItem) error{
		"combine":      ApplyMultidisc(store, merge.NewService(store)),
		"duplicate-of": ApplyDuplicateOf(store, merge.NewService(store), cands),
		"link":         ApplyVersionGroup(store),
	} {
		err := apply(context.Background(), item)
		require.ErrorContains(t, err, "the whole book already", name)
		require.True(t, database.IsNothingWritten(err), name)
		requireLive(t, store, a, b, whole)
	}
}

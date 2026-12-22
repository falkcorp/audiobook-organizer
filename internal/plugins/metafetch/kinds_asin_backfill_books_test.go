// file: internal/plugins/metafetch/kinds_asin_backfill_books_test.go
// guid: 2f6a9d31-8b47-4c05-a1e3-5d70c4b8e926

package metafetch

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// The apply follow-on is the walk's body as an unscheduled Debounce kind: the
// one shape core lets the books system actor start (the arrival of a Debounce
// kind), while a person's start still needs settings.manage.
func TestASINBackfillBooksKind_Shape(t *testing.T) {
	sched := func(tasks.Kind) *tasks.Schedule { return tasks.Every(time.Hour) }
	defs := (&Plugin{}).Kinds(fakeKindDeps(t), sched)
	c := tasks.CommonOf(byKind(t, defs, asinBackfillBooksKind))
	walk := tasks.CommonOf(byKind(t, defs, asinBackfillKind))

	require.Nil(t, c.Schedule, "a Debounce kind may not be scheduled, whatever the schedule hook says")
	require.NotNil(t, walk.Schedule, "the walk keeps its schedule")
	require.NotNil(t, c.Debounce)
	require.Equal(t, asinBackfillBooksMaxSubjects, c.Debounce.MaxSubjects)
	require.Equal(t, taskkit.DebouncedStartReason, c.Perms.SystemStart)
	require.Equal(t, walk.Perms.Start, c.Perms.Start, "a person's start still needs settings.manage")
	require.Equal(t, walk.ConcurrencyKey, c.ConcurrencyKey, "the follow-on and the walk never run at once")
	require.Equal(t, refStrings2(walk.Effects.WriteSet()), refStrings2(c.Effects.WriteSet()), "the same body, the same writes")
	require.Equal(t, walk.NotWhile, c.NotWhile)
	for _, k := range []tasks.Kind{descBackfillKind, genreBackfillKind, explicitBackfillKind, coverBackfillKind} {
		require.Contains(t, tasks.CommonOf(byKind(t, defs, k)).NotWhile, asinBackfillBooksKind,
			"%s shares Audible's token bucket with the follow-on as with the walk", k)
	}
}

func TestASINBackfillBooksParams_AreBookSubjects(t *testing.T) {
	var p tasks.DebounceParams
	require.NoError(t, json.Unmarshal(ASINBackfillBooksParams([]string{"b1", "", "b2"}), &p))
	require.Equal(t, []entity.Ref{
		{Module: "books", Kind: "books", ID: "b1"},
		{Module: "books", Kind: "books", ID: "b2"},
	}, p.Subjects)
	require.Equal(t, []string{"b1", "b2"}, asinBackfillBookIDs(append(p.Subjects,
		entity.Ref{Module: "books", Kind: "authors", ID: "a1"})), "a subject that is not a book is skipped")
}

// A run with no book subjects must not fall through to the whole-library walk
// (asinBackfillCore with no book ids): it does nothing, and reads no store
// (fakeKindDeps' guardStore fails the test on any read).
func TestASINBackfillBooksKind_NoBooksIsNoWalk(t *testing.T) {
	d := byKind(t, (&Plugin{}).Kinds(fakeKindDeps(t), nil), asinBackfillBooksKind)
	_, out, err := runKind(t, d, tasks.ModeLive, nil, `{"subjects":[{"module":"books","kind":"authors","id":"a1"}]}`)
	require.NoError(t, err)
	var res asinBackfillResult
	require.NoError(t, json.Unmarshal(out, &res))
	require.Equal(t, asinBackfillResult{}, res)
}

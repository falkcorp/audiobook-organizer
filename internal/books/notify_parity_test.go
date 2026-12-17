// file: internal/books/notify_parity_test.go
// guid: 0d5b8f27-3c61-4a9e-8e24-b7f1c6a3d950

package books

import (
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
)

// headQuietKinds are the kinds whose runs HEAD kept off the bell: the defs
// that declared registry.NotifyActivity (dedup.check-book, a background run).
// Every other HEAD operation rang the bell, however it was started.
var headQuietKinds = []tasks.Kind{"books.dedup.check-book"}

// The bell matches HEAD (owner, 2026-12-07): every books kind rings it for
// every start, a person's, a schedule's, the boot's, the window's, a parent's,
// a resume's, the outbox's or a debounce flush's, except HEAD's quiet set,
// which stays off it for every start. The defs are the ones registerTaskLists
// hands core.
func TestTasksRegister_TheBellMatchesHEAD(t *testing.T) {
	defs, err := bookTaskLists(listsFixture(t))
	require.NoError(t, err)
	defs, err = withRouteArms(defs)
	require.NoError(t, err)
	defs = withHEADNotify(defs)
	triggers := []tasks.Trigger{tasks.TriggerManual, tasks.TriggerSchedule, tasks.TriggerWindow, tasks.TriggerOnStart,
		tasks.TriggerOutbox, tasks.TriggerParent, tasks.TriggerResume, tasks.TriggerDebounce}
	var quiet []tasks.Kind
	for _, d := range defs {
		require.Empty(t, tasks.Problems(d), "%s", d.Kind())
		n := tasks.CommonOf(d).Notify
		require.NotZero(t, n, "%s has no explicit notification policy", d.Kind())
		t.Logf("| %s | %v | %s |", d.Kind(), d.Shape(), n)
		want := tasks.NotifyAlert
		if slices.Contains(headQuietKinds, d.Kind()) {
			want = tasks.NotifyActivity
			quiet = append(quiet, d.Kind())
		}
		for _, tr := range triggers {
			if got := n.For(tr); got != want {
				t.Errorf("%s, %s start: %s, want %s (HEAD's level)", d.Kind(), tr, got, want)
			}
		}
	}
	require.ElementsMatch(t, headQuietKinds, quiet, "a kind of HEAD's quiet set is not in the lists")
}

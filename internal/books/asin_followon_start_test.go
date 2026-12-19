// file: internal/books/asin_followon_start_test.go
// guid: 9d4c2e71-5a38-4b16-8f0e-c3a7b1d6e452

package books

import (
	"errors"
	"testing"

	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	metafetchplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/metafetch"
)

// TestASINFollowOn_ModuleStartIsAdmitted boots the composed app and starts the
// metadata-apply ASIN follow-on the way the queue does: through the books
// module's own task client, with no request in the context, so the actor is
// the books system actor (finish-2026-12 TASK-01).
//
// Production refused that start on 2026-12-17 ("actor not permitted: module
// books's system actor does not hold books.metafetch.asin-backfill's start
// requirement"): the queue started the scheduled walk kind, whose Start is
// settings.manage, and the system actor can never hold core:system.manage
// (AuthRequired). The cell keeps that refusal as its control row and requires
// the follow-on kind, a Debounce kind, to be held instead. A person's start of
// it is still judged on settings.manage.
func TestASINFollowOn_ModuleStartIsAdmitted(t *testing.T) {
	if parent, out := inFreshProcess(t); parent {
		logCells(t, out)
		return
	}
	reg := &pairRegistration{}
	runComposedWith(t, func(c *config.Config) { c.EnableAuth = true }, func(*database.PebbleStore) {}, nil, nil,
		func(m module.Module) module.Module { reg.Module = m; return reg })
	if reg.client == nil {
		t.Fatal("no Deps.Tasks captured")
	}
	live := func(kind tasks.Kind) tasks.StartRequest {
		p := metafetchplugin.ASINBackfillBooksParams([]string{"book-follow-on-1"})
		return tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerManual, Params: p}
	}

	// Control: the walk kind, as the queue started it before the fix.
	_, err := reg.client.Start(t.Context(), "books.metafetch.asin-backfill", tasks.StartRequest{
		Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerManual, Params: []byte(`{"book_ids":["book-follow-on-1"],"retry_after_days":0}`),
	})
	if !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("the system actor's start of the walk kind: got %v, want the production refusal (ErrNotPermitted); if core now admits it, the follow-on kind may be unnecessary", err)
	}
	t.Logf("asin follow-on cell walk kind, system actor -> %v", err)

	// The fix: the module's own start of the follow-on kind is held.
	ref, err := reg.client.Start(t.Context(), metafetchplugin.ASINBackfillBooksKind, live(metafetchplugin.ASINBackfillBooksKind))
	if err != nil {
		t.Fatalf("the system actor's start of %s was refused: %v", metafetchplugin.ASINBackfillBooksKind, err)
	}
	t.Logf("asin follow-on cell %s, system actor -> %+v", metafetchplugin.ASINBackfillBooksKind, ref)
	if !ref.Debounced {
		t.Errorf("start of %s: got %+v, want a held (Debounced) start", metafetchplugin.ASINBackfillBooksKind, ref)
	}

	// A person who lacks settings.manage is still refused.
	viewer := scopeHolder{held: map[rbac.Permission]bool{"core:library.browse": true, "core:system.view": true}}
	if _, err := reg.client.Start(personContext(t.Context(), viewer), metafetchplugin.ASINBackfillBooksKind, live(metafetchplugin.ASINBackfillBooksKind)); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("a person without settings.manage started %s: got %v, want ErrNotPermitted", metafetchplugin.ASINBackfillBooksKind, err)
	}
	// And a settings.manage person is admitted.
	person := scopeHolder{held: map[rbac.Permission]bool{}}
	for _, p := range personSettingsManage {
		person.held[p] = true
	}
	if _, err := reg.client.Start(personContext(t.Context(), person), metafetchplugin.ASINBackfillBooksKind, live(metafetchplugin.ASINBackfillBooksKind)); err != nil {
		t.Errorf("a settings.manage person's start of %s was refused: %v", metafetchplugin.ASINBackfillBooksKind, err)
	}
}

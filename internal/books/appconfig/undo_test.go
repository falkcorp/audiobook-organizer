// file: internal/books/appconfig/undo_test.go
// guid: 2f7a9c64-1b38-4e05-9d62-c3a8e5b07f14

package appconfig

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/configkeys"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/secrets"
)

// undoRig is an Engine whose one Update touches every store an Update writes:
// two core keys (one a stored override, one a default), a registered secret key
// written through Apply, two unregistered secrets put (one replacing a value,
// one new), one unregistered secret cleared, and a residual row.
type undoRig struct {
	e                       *Engine
	f                       *fakeAccess
	hardcover, openai, goog secrets.Name
	pwd                     secrets.Name
	update                  config.Update
}

func secretName(t *testing.T, head string) secrets.Name {
	t.Helper()
	row, ok := configkeys.Table().Row(head)
	if !ok || len(row.Targets) == 0 {
		t.Fatalf("no row for %s", head)
	}
	return secrets.Name(row.Targets[0].Path)
}

// write runs the rig's update through the Engine's write without the API's
// checks. Since the integrations flip (R12) PUT /config refuses the instance
// credentials this rig puts (openai, hardcover, google books), so the API path
// can no longer reach three ordered secret writes; the commit-and-undo
// sequence under test is the same one for both callers.
func (r *undoRig) write(ctx context.Context) (config.UpdateResult, error) {
	r.e.writeMu.Lock()
	defer r.e.writeMu.Unlock()
	return r.e.write(ctx, adminActor, r.update, false)
}

func newUndoRig(t *testing.T) *undoRig {
	t.Helper()
	r := &undoRig{
		f:         newFake(),
		hardcover: secretName(t, "hardcover_api_token"), openai: secretName(t, "openai_api_key"),
		goog: secretName(t, "google_books_api_key"), pwd: "core.http.basic_gate.password",
	}
	f := r.f
	f.vals["core.log.level"] = json.RawMessage(`"warn"`)
	f.vals["modules.books.scan.on_startup"] = json.RawMessage(`true`)
	f.defs["core.log.level"] = json.RawMessage(`"warn"`)
	f.defs["modules.books.scan.on_startup"] = json.RawMessage(`true`)
	f.regSecret[coreconfig.Path(r.pwd)] = true
	f.secrets[r.pwd] = "riddler"
	f.secrets[r.openai] = "penguin-old"
	f.secrets[r.goog] = "scarecrow"
	r.e = New(f, nil)
	if err := r.e.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	// log_level starts as a stored override, scan_on_startup as a default.
	if _, err := r.e.Update(t.Context(), adminActor, set("log_level", `"info"`)); err != nil {
		t.Fatal(err)
	}
	r.update = set("log_level", `"debug"`, "scan_on_startup", `false`, "basic_auth_password", `"joker"`,
		"openai_api_key", `"harley"`, "hardcover_api_token", `"bane"`)
	r.update.Unset = []string{"google_books_api_key"}
	return r
}

// state is every store the Update writes, as plain values to compare.
type undoState struct {
	vals    map[coreconfig.Path]string
	over    map[coreconfig.Path]bool
	secrets map[secrets.Name]string
}

func (r *undoRig) state() undoState {
	s := undoState{vals: map[coreconfig.Path]string{}, over: maps.Clone(r.f.over), secrets: maps.Clone(r.f.secrets)}
	for k, v := range r.f.vals {
		s.vals[k] = string(v)
	}
	return s
}

func (r *undoRig) wantUnchanged(t *testing.T, before undoState) {
	t.Helper()
	after := r.state()
	if !maps.Equal(before.vals, after.vals) || !maps.Equal(before.over, after.over) || !maps.Equal(before.secrets, after.secrets) {
		t.Fatalf("a failed Update changed what it should have left alone\nbefore %+v\nafter  %+v", before, after)
	}
}

// TestUpdate_AFailureAtEveryStepLeavesEveryStoreAsItWas: the update fails at each
// of its steps in turn; whatever committed before it is undone, and each
// compensation is asserted on the store it restores.
func TestUpdate_AFailureAtEveryStepLeavesEveryStoreAsItWas(t *testing.T) {
	cases := []struct {
		name   string
		inject func(*undoRig)
		undone func(t *testing.T, r *undoRig) // what only this case's compensations can prove
	}{
		{"the core Apply fails: nothing committed, nothing to undo", func(r *undoRig) { r.f.failApply = 2 /* 1 was the setup write */ },
			func(t *testing.T, r *undoRig) {
				if len(r.f.puts) != 0 || len(r.f.dels) != 0 {
					t.Errorf("a secret was written after the Apply failed: puts %v dels %v", r.f.puts, r.f.dels)
				}
			}},
		{"the first secret put fails: the core keys are put back", func(r *undoRig) { r.f.putFail[r.hardcover] = true },
			func(t *testing.T, r *undoRig) {
				if got := string(r.f.vals["core.log.level"]); got != `"info"` || !r.f.over["core.log.level"] {
					t.Errorf("a stored override was not restored: log_level = %s override %v", got, r.f.over["core.log.level"])
				}
				if r.f.over["modules.books.scan.on_startup"] || string(r.f.vals["modules.books.scan.on_startup"]) != `true` {
					t.Error("a default was not restored by unsetting its override")
				}
				if r.f.secrets[r.pwd] != "riddler" {
					t.Error("a registered secret key written by Apply was not restored")
				}
			}},
		{"the second secret put fails: the first put is deleted again, the core keys restored", func(r *undoRig) { r.f.putFail[r.openai] = true },
			func(t *testing.T, r *undoRig) {
				if !slices.Contains(r.f.dels, r.hardcover) {
					t.Errorf("a secret that was new was not deleted again: dels %v", r.f.dels)
				}
				if r.f.secrets[r.pwd] != "riddler" {
					t.Error("the core Apply was not undone")
				}
			}},
		{"the clear fails: both puts are undone, the replaced secret gets its old value back", func(r *undoRig) { r.f.delFail[r.goog] = true },
			func(t *testing.T, r *undoRig) {
				if r.f.secrets[r.openai] != "penguin-old" {
					t.Errorf("a replaced secret was not restored: %q", r.f.secrets[r.openai])
				}
				if _, still := r.f.secrets[r.hardcover]; still {
					t.Error("a new secret was not deleted")
				}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newUndoRig(t)
			before := r.state()
			c.inject(r)
			gen := r.e.Snapshot()
			_, err := r.write(t.Context())
			if err == nil {
				t.Fatal("expected the injected failure")
			}
			if errors.Is(err, ErrRollbackIncomplete) {
				t.Fatalf("every compensation was possible, yet: %v", err)
			}
			r.wantUnchanged(t, before)
			c.undone(t, r)
			// The projection says the same: nothing the failed update set is visible.
			now := r.e.Snapshot()
			if now.LogLevel != gen.LogLevel || now.OpenAIAPIKey != gen.OpenAIAPIKey || now.HardcoverAPIToken != gen.HardcoverAPIToken {
				t.Errorf("the projection kept part of the failed update: %+v", now)
			}
		})
	}
}

// TestUpdate_UndoesNewestFirstAsTheSameActor: the compensations run in the
// reverse of the order the steps committed, and the core keys are put back as
// the actor that wrote them (the keys it holds are the ones that actor was
// allowed to change).
func TestUpdate_UndoesNewestFirstAsTheSameActor(t *testing.T) {
	r := newUndoRig(t)
	r.f.delFail[r.goog] = true
	r.f.trace = nil
	r.f.actors = nil
	if _, err := r.write(t.Context()); err == nil {
		t.Fatal("expected the clear of google_books_api_key to fail")
	}
	// Forward: the core Apply, then the secret puts; the clear fails. The undo
	// is the mirror of what committed, newest first. A new secret's undo is its
	// deletion, a replaced one's is its old value put back.
	if len(r.f.trace) != 6 || r.f.trace[0] != "apply" || r.f.trace[5] != "apply" {
		t.Fatalf("trace = %v", r.f.trace)
	}
	inverse := map[string]string{
		"put " + string(r.hardcover): "del " + string(r.hardcover),
		"put " + string(r.openai):    "put " + string(r.openai),
	}
	fwd, back := r.f.trace[1:3], r.f.trace[3:5]
	for i, op := range fwd {
		want, ok := inverse[op]
		if !ok {
			t.Fatalf("unexpected forward step %q in %v", op, r.f.trace)
		}
		if got := back[len(back)-1-i]; got != want {
			t.Errorf("undo of %q ran as %q at position %d, want %q (trace %v)", op, got, len(back)-1-i, want, r.f.trace)
		}
	}
	if len(r.f.actors) != 2 || r.f.actors[0].Subject != r.f.actors[1].Subject {
		t.Errorf("the undo ran as a different actor than the write: %+v", r.f.actors)
	}
}

// TestUpdate_AnUndoThatFailsDoesNotStopTheOthers: a compensation in the middle
// fails (the deletion of the new hardcover token), and the older one (the core
// keys) still runs.
func TestUpdate_AnUndoThatFailsDoesNotStopTheOthers(t *testing.T) {
	r := newUndoRig(t)
	r.f.delFail[r.goog] = true      // the forward failure
	r.f.delFail[r.hardcover] = true // the forward step on hardcover is a put; only its undo is a delete
	_, err := r.write(t.Context())
	if !errors.Is(err, ErrRollbackIncomplete) || !strings.Contains(err.Error(), "hardcover_api_token") {
		t.Fatalf("the failed undo must be named: %v", err)
	}
	if r.f.secrets[r.openai] != "penguin-old" {
		t.Errorf("a newer undo did not run: openai = %q", r.f.secrets[r.openai])
	}
	if r.f.secrets[r.pwd] != "riddler" {
		t.Error("the core keys were not restored after a newer undo failed")
	}
}

// TestUpdate_ARegisteredSecretThatCannotBeReadIsReported: the same for a secret
// that is a core key, written by the core Apply.
func TestUpdate_ARegisteredSecretThatCannotBeReadIsReported(t *testing.T) {
	r := newUndoRig(t)
	r.f.unreadble[r.pwd] = true
	r.f.delFail[r.goog] = true
	_, err := r.write(t.Context())
	if !errors.Is(err, ErrRollbackIncomplete) || !strings.Contains(err.Error(), string(r.pwd)) {
		t.Fatalf("an unrestorable registered secret must be reported: %v", err)
	}
}

// TestUpdate_ACompletedUpdateWritesEveryStoreOnce: the success path is untouched
// by the undo bookkeeping: one core Apply, the secrets, the residual.
func TestUpdate_ACompletedUpdateWritesEveryStoreOnce(t *testing.T) {
	r := newUndoRig(t)
	applies := len(r.f.applied)
	if _, err := r.write(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(r.f.applied) != applies+1 {
		t.Errorf("Apply ran %d times for one update", len(r.f.applied)-applies)
	}
	s := r.e.Snapshot()
	if s.LogLevel != "debug" || s.OpenAIAPIKey != "harley" || s.HardcoverAPIToken != "bane" || s.GoogleBooksAPIKey != "" {
		t.Errorf("projection after a completed update: %+v", s)
	}
}

// TestUpdate_ACompensationThatFailsIsReportedAndTheRestStillRun: when the undo of
// the core Apply fails, the secrets are still restored and the error says which
// step could not be, joined to the original cause.
func TestUpdate_ACompensationThatFailsIsReportedAndTheRestStillRun(t *testing.T) {
	r := newUndoRig(t)
	r.f.putFail[r.openai] = true
	r.f.failApply = 3 // 1 setup, 2 the update's, 3 its undo
	_, err := r.write(t.Context())
	if !errors.Is(err, ErrRollbackIncomplete) {
		t.Fatalf("a failed undo must say so: %v", err)
	}
	if !strings.Contains(err.Error(), "the core keys") || !strings.Contains(err.Error(), "storing openai_api_key") {
		t.Errorf("the error names neither the step that could not be undone nor the cause: %v", err)
	}
	if _, still := r.f.secrets[r.hardcover]; still {
		t.Error("the secret undo did not run after the core undo failed")
	}
	for _, leaked := range []string{"harley", "bane", "joker"} {
		if strings.Contains(err.Error(), leaked) {
			t.Errorf("the error carries a secret value %q", leaked)
		}
	}
}

// TestUpdate_ASecretThatCannotBeReadCannotBeRestored: overwriting an unreadable
// record is a repair, but if a later step fails the old value is gone, and the
// error says so rather than claiming a clean undo.
func TestUpdate_ASecretThatCannotBeReadCannotBeRestored(t *testing.T) {
	r := newUndoRig(t)
	r.f.unreadble[r.openai] = true
	r.f.delFail[r.goog] = true
	_, err := r.write(t.Context())
	if !errors.Is(err, ErrRollbackIncomplete) || !strings.Contains(err.Error(), "openai_api_key") {
		t.Fatalf("an unrestorable secret must be reported: %v", err)
	}
}

// TestUpdate_AFailedSecretPutRestoresAKeyThatWasAtItsDefault: log_level is at
// its default (no stored override) and acoustid_api_key's put fails, so the
// Update's undo unsets log_level and its default is effective again. Stage 4b
// saw log_level keep the new value here; that was the fake's Unset (it had no
// default to fall back to unless a test seeded one), not the Engine or core,
// whose registered keys all have a default.
func TestUpdate_AFailedSecretPutRestoresAKeyThatWasAtItsDefault(t *testing.T) {
	f := newFake()
	f.vals["core.log.level"] = json.RawMessage(`"warn"`)
	f.putFail[secretName(t, "acoustid_api_key")] = true
	e := New(f, nil)
	if err := e.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Update(t.Context(), adminActor, set("log_level", `"error"`, "acoustid_api_key", `"bane"`)); err == nil {
		t.Fatal("the Update succeeded with its secret put failing")
	}
	if got := string(f.vals["core.log.level"]); got != `"warn"` || f.over["core.log.level"] {
		t.Fatalf("log_level after the failed Update = %s (stored override %v), want the default \"warn\" with no override", got, f.over["core.log.level"])
	}
	if got := e.Snapshot().LogLevel; got != "warn" {
		t.Fatalf("projected log_level = %q, want warn", got)
	}
}

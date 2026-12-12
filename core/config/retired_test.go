// file: core/config/retired_test.go
// version: 1.0.2
// guid: c9512284-cfd6-44bd-a433-5161ae2a9d20
// last-edited: 2026-12-12

package config_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/config"
)

// lairFix is a module section with one admin key, registered after Boot as
// the kernel registers module sections.
type lairFix struct {
	Door  string `json:"door" protect:"admin"`
	Light string `json:"light"`
}

// retiredRig is realRig with Options.Retired set.
func retiredRig(t *testing.T, env []string, yml string, retired ...config.RetiredName) *rig {
	t.Helper()
	return realRig(t, env, yml, rigOpts{o: config.Options{
		Retired:     retired,
		Passthrough: func(p config.Path) bool { return strings.HasPrefix(string(p), "integrations.ai.") },
	}})
}

// TestRetiredName_ProtectedOrSecretRefusesBoot (05-config §1.3.6, SEC10-9):
// a retired name set for an admin, owner or operator key, a secret key, or a
// file key whose subtree holds one refuses boot with *RetiredNameError
// naming it with its canonical env name, before the boot record's directory
// is opened; it is listed in RetiredSet. A module key is judged at Load, and
// a passthrough path by the app's Refuse flag.
func TestRetiredName_ProtectedOrSecretRefusesBoot(t *testing.T) {
	for _, c := range []struct {
		name    string
		env     []string
		yml     string
		retired config.RetiredName
	}{
		{"admin", []string{"BATCAVE_PATH=/srv/cave"}, "", config.RetiredName{Name: "BATCAVE_PATH", Canonical: kPath}},
		{"owner", []string{"BATCAVE_OWNER=bruce@192.0.2.1"}, "", config.RetiredName{Name: "BATCAVE_OWNER", Canonical: kOwner}},
		{"operator", []string{"BATCAVE_VAULT=deep"}, "", config.RetiredName{Name: "BATCAVE_VAULT", Canonical: kVault}},
		{"secret", []string{"BATCAVE_KEY=alfred"}, "", config.RetiredName{Name: "BATCAVE_KEY", Canonical: kAPIKey}},
		{"file subtree", nil, "batcave:\n  level: debug\n", config.RetiredName{Name: "batcave", File: true, Canonical: "core.batcave"}},
		{"unregistered core key", []string{"BATCAVE_MOAT=wide"}, "", config.RetiredName{Name: "BATCAVE_MOAT", Canonical: "core.batcave.moat"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := retiredRig(t, c.env, c.yml, c.retired)
			_, err := r.st.Boot(context.Background())
			re, ok := errors.AsType[*config.RetiredNameError](err)
			if !ok || !errors.Is(err, config.ErrRetiredName) {
				t.Fatalf("Boot: err = %v, want *RetiredNameError", err)
			}
			want := config.RetiredUse{Name: c.retired.Name, File: c.retired.File, Canonical: c.retired.Canonical,
				CanonicalEnv: config.CanonicalEnvName("GOTHAM", c.retired.Canonical), Refused: true}
			if len(re.Uses) != 1 || re.Uses[0] != want {
				t.Errorf("Uses = %+v, want [%+v]", re.Uses, want)
			}
			if !strings.Contains(err.Error(), c.retired.Name) || !strings.Contains(err.Error(), want.CanonicalEnv) {
				t.Errorf("the error does not name the retired and the canonical name: %v", err)
			}
			if len(r.roots) != 0 {
				t.Errorf("the boot record's directory was opened: %v", r.roots)
			}
			if got := r.st.RetiredSet(); !slices.Equal(got, []config.RetiredUse{want}) {
				t.Errorf("RetiredSet = %+v", got)
			}
		})
	}

	t.Run("module key at Load", func(t *testing.T) {
		r := retiredRig(t, []string{"LAIR_DOOR=open"}, "",
			config.RetiredName{Name: "LAIR_DOOR", Canonical: "modules.joker.lair.door"})
		if _, err := r.st.Boot(context.Background()); err != nil {
			t.Fatalf("Boot judged a module key it cannot see yet: %v", err)
		}
		if got := r.st.RetiredSet(); len(got) != 0 {
			t.Errorf("RetiredSet after Boot = %+v, want the module key unjudged", got)
		}
		if _, err := config.Register(r.st.Registry(), config.Define("modules.joker.lair", lairFix{})); err != nil {
			t.Fatal(err)
		}
		if err := r.st.Load(context.Background()); !errors.Is(err, config.ErrRetiredName) {
			t.Errorf("Load: err = %v, want ErrRetiredName", err)
		}
	})

	t.Run("missing key of an enabled module", func(t *testing.T) {
		// The module registers sections, so a key the list names and no
		// section declares is a defect of the list, as for core.
		r := retiredRig(t, []string{"LAIR_WINDOW=open"}, "",
			config.RetiredName{Name: "LAIR_WINDOW", Canonical: "modules.joker.lair.window"})
		if _, err := config.Register(r.st.Registry(), config.Define("modules.joker.lair", lairFix{})); err != nil {
			t.Fatal(err)
		}
		if err := r.boots(); !errors.Is(err, config.ErrRetiredName) {
			t.Errorf("boot err = %v, want ErrRetiredName", err)
		}
	})

	t.Run("key of a module with no sections is unchecked", func(t *testing.T) {
		r := retiredRig(t, []string{"PENGUIN_SECRET=umbrella"}, "",
			config.RetiredName{Name: "PENGUIN_SECRET", Canonical: "modules.penguin.auth.secret"})
		if err := r.boots(); err != nil {
			t.Fatalf("boot err = %v: a disabled module's key refused boot", err)
		}
		want := []config.RetiredUse{{Name: "PENGUIN_SECRET", Canonical: "modules.penguin.auth.secret",
			CanonicalEnv: "GOTHAM_PENGUIN_AUTH_SECRET", Unchecked: true}}
		if got := r.st.RetiredSet(); !slices.Equal(got, want) {
			t.Errorf("RetiredSet = %+v, want %+v", got, want)
		}
		if r.logs.count("unchecked=") != 1 {
			t.Errorf("the warning does not say the use is unchecked:\n%s", r.logs.all())
		}
	})

	t.Run("passthrough by the Refuse flag", func(t *testing.T) {
		for _, refuse := range []bool{true, false} {
			r := retiredRig(t, []string{"WAYNE_KEY=lucius"}, "",
				config.RetiredName{Name: "WAYNE_KEY", Canonical: ptAPIKey, Refuse: refuse})
			if _, err := r.st.Boot(context.Background()); err != nil {
				t.Fatalf("Boot judged a passthrough path: %v", err)
			}
			err := r.st.Load(context.Background())
			if refuse != errors.Is(err, config.ErrRetiredName) {
				t.Errorf("Refuse=%v: Load err = %v", refuse, err)
			}
		}
	})
}

// TestRetiredName_OtherWarns (05-config §1.3.6): a retired name set for a
// ProtectNone key, a dropped key, or a file key whose subtree holds no
// protected key is never read and is ignored with one warning per boot,
// health config_retired_name_ignored and the gauge; it is listed in
// RetiredSet and does not warn as an unknown name.
func TestRetiredName_OtherWarns(t *testing.T) {
	r := retiredRig(t,
		[]string{"GOTHAM_LOG_LEVEL=debug", "GOTHAM_BAT_SIGNAL=on", "GOTHAM_CORE_BATCAVE_LEVEL=warn"},
		"watch:\n  max: 30\n",
		config.RetiredName{Name: "GOTHAM_LOG_LEVEL", Canonical: kLevel},
		config.RetiredName{Name: "GOTHAM_BAT_SIGNAL", Message: "the signal moved to the roof"},
		config.RetiredName{Name: "watch", File: true, Canonical: "modules.gotham.watch"},
		config.RetiredName{Name: "GOTHAM_UNSET"},
	)
	r.start()
	if got := r.cave.Get().Level; got != "warn" {
		t.Errorf("level = %s: a retired name was read", got)
	}
	if got := r.watch.Get().Max; got != 10 {
		t.Errorf("max = %d: a retired file key was read", got)
	}
	want := []config.RetiredUse{
		{Name: "GOTHAM_LOG_LEVEL", Canonical: kLevel, CanonicalEnv: "GOTHAM_CORE_BATCAVE_LEVEL"},
		{Name: "GOTHAM_BAT_SIGNAL", Message: "the signal moved to the roof"},
		{Name: "watch", File: true, Canonical: "modules.gotham.watch", CanonicalEnv: "GOTHAM_GOTHAM_WATCH"},
	}
	if got := r.st.RetiredSet(); !slices.Equal(got, want) {
		t.Errorf("RetiredSet = %+v\nwant %+v", got, want)
	}
	for _, name := range []string{"name=GOTHAM_LOG_LEVEL", "name=GOTHAM_BAT_SIGNAL", "name=watch"} {
		if n := r.logs.count(name); n != 1 {
			t.Errorf("%s warned %d times, want once", name, n)
		}
	}
	if r.logs.count("the signal moved to the roof") != 1 {
		t.Error("the dropped name's message was not logged")
	}
	if n := r.logs.count("no registered section owns"); n != 0 {
		t.Errorf("a retired name also warned as unknown:\n%s", r.logs.all())
	}
	if !slices.Contains(r.st.HealthTokens(), "config_retired_name_ignored") || config.RetiredGauge(r.st) != 3 {
		t.Errorf("health %v gauge %d, want config_retired_name_ignored and 3", r.st.HealthTokens(), config.RetiredGauge(r.st))
	}

	clean := retiredRig(t, []string{"GOTHAM_LOG_LEVEL="}, "", config.RetiredName{Name: "GOTHAM_LOG_LEVEL", Canonical: kLevel})
	clean.start()
	if len(clean.st.RetiredSet()) != 0 || config.RetiredGauge(clean.st) != 0 || slices.Contains(clean.st.HealthTokens(), "config_retired_name_ignored") {
		t.Error("an empty retired name counts as set")
	}
}

// TestRetiredName_EmptyCanonicalFollowsTheAppsRefuse (05-config §1.3.6): a retired
// name with no canonical key has no key class to judge, so the app's own Refuse
// decides it, before anything else: refused when the app says so, a warning
// when it does not. Mutant: answer warn for an empty Canonical first and the
// refused cell fails.
func TestRetiredName_EmptyCanonicalFollowsTheAppsRefuse(t *testing.T) {
	r := retiredRig(t, []string{"GOTHAM_JOKER_LAUGH=on"}, "",
		config.RetiredName{Name: "GOTHAM_JOKER_LAUGH", Refuse: true})
	_, err := r.st.Boot(context.Background())
	if !errors.Is(err, config.ErrRetiredName) || !strings.Contains(err.Error(), "GOTHAM_JOKER_LAUGH") {
		t.Fatalf("Boot: err = %v, want a retired-name refusal naming GOTHAM_JOKER_LAUGH", err)
	}

	warn := retiredRig(t, []string{"GOTHAM_RIDDLE=on"}, "",
		config.RetiredName{Name: "GOTHAM_RIDDLE"})
	warn.start()
	if got := warn.st.RetiredSet(); len(got) != 1 || got[0].Name != "GOTHAM_RIDDLE" {
		t.Errorf("RetiredSet = %+v, want GOTHAM_RIDDLE warned", got)
	}
	if n := warn.logs.count("name=GOTHAM_RIDDLE"); n != 1 {
		t.Errorf("GOTHAM_RIDDLE warned %d times, want once", n)
	}
}

// TestRetiredName_FileFormIsJudgedLikeTheName (05-config §1.3.6): core reads any
// env name as <NAME>_FILE=<path>, so a retired name set that way is set, judged
// by the same verdict as the name (a refuse row refuses, a warn row warns), and
// reported under the variable the operator set. An empty variable is unset, and
// the file is never opened. Mutants: drop the _FILE read (the refuse cell
// fails); judge every _FILE form a refusal (the warn cell fails).
func TestRetiredName_FileFormIsJudgedLikeTheName(t *testing.T) {
	missing := "/gotham/no-such-file"
	r := retiredRig(t, []string{"GOTHAM_JOKER_LAUGH_FILE=" + missing}, "",
		config.RetiredName{Name: "GOTHAM_JOKER_LAUGH", Refuse: true})
	_, err := r.st.Boot(context.Background())
	re, ok := errors.AsType[*config.RetiredNameError](err)
	if !ok || !strings.Contains(err.Error(), "GOTHAM_JOKER_LAUGH_FILE") {
		t.Fatalf("Boot: err = %v, want a refusal naming GOTHAM_JOKER_LAUGH_FILE", err)
	}
	if strings.Contains(err.Error(), missing) {
		t.Errorf("the refusal prints the file path: %v", err)
	}
	if len(re.Uses) != 1 || !re.Uses[0].ViaFile || re.Uses[0].Name != "GOTHAM_JOKER_LAUGH" {
		t.Errorf("Uses = %+v, want one use of GOTHAM_JOKER_LAUGH via its _FILE form", re.Uses)
	}

	warn := retiredRig(t, []string{"GOTHAM_RIDDLE_FILE=" + missing}, "", config.RetiredName{Name: "GOTHAM_RIDDLE"})
	warn.start()
	if got := warn.st.RetiredSet(); len(got) != 1 || got[0].Name != "GOTHAM_RIDDLE" || !got[0].ViaFile || got[0].Refused {
		t.Errorf("RetiredSet = %+v, want GOTHAM_RIDDLE via _FILE, warned", got)
	}
	if n := warn.logs.count("name=GOTHAM_RIDDLE_FILE"); n != 1 {
		t.Errorf("GOTHAM_RIDDLE_FILE warned %d times, want once", n)
	}

	for _, env := range [][]string{{"GOTHAM_JOKER_LAUGH_FILE="}, {"GOTHAM_JOKER_LAUGH_FILE=", "GOTHAM_JOKER_LAUGH="}, {"GOTHAM_JOKER_LAUGH=null"}} {
		empty := retiredRig(t, env, "", config.RetiredName{Name: "GOTHAM_JOKER_LAUGH", Refuse: true})
		empty.start()
		if got := empty.st.RetiredSet(); len(got) != 0 {
			t.Errorf("env %v: RetiredSet = %+v, want none: an empty value is unset", env, got)
		}
	}

	both := retiredRig(t, []string{"GOTHAM_RIDDLE=on", "GOTHAM_RIDDLE_FILE=" + missing}, "", config.RetiredName{Name: "GOTHAM_RIDDLE"})
	both.start()
	if got := both.st.RetiredSet(); len(got) != 1 || got[0].ViaFile {
		t.Errorf("RetiredSet = %+v, want the one direct use when both spellings are set", got)
	}
}

// TestRetiredName_FileFormNullPathIsSetNotUnset (F7-09 D6 r3 item 2): for
// <NAME>_FILE the value is a file path, and only the empty string is unset. The
// literal null is unset for the variable itself (§1.3.5) but a path "null" for the
// _FILE form, a file the env reader would try to open, so a refuse row set as
// GOTHAM_JOKER_LAUGH_FILE=null is refused, via its _FILE form, and never skipped.
// Mutant: retiredSetForm's _FILE test `!= ""` becomes `!envUnset(...)` and this
// cell fails.
func TestRetiredName_FileFormNullPathIsSetNotUnset(t *testing.T) {
	r := retiredRig(t, []string{"GOTHAM_JOKER_LAUGH_FILE=null"}, "",
		config.RetiredName{Name: "GOTHAM_JOKER_LAUGH", Refuse: true})
	_, err := r.st.Boot(context.Background())
	re, ok := errors.AsType[*config.RetiredNameError](err)
	if !ok || !strings.Contains(err.Error(), "GOTHAM_JOKER_LAUGH_FILE") {
		t.Fatalf("Boot: err = %v, want a refusal naming GOTHAM_JOKER_LAUGH_FILE", err)
	}
	if len(re.Uses) != 1 || !re.Uses[0].ViaFile || re.Uses[0].Name != "GOTHAM_JOKER_LAUGH" {
		t.Errorf("Uses = %+v, want one use of GOTHAM_JOKER_LAUGH via its _FILE form", re.Uses)
	}
}

// TestRetiredName_RefusalCarriesTheMessage (05-config §1.3.6): the app's
// reason for a retired name travels with its use, so a refused boot's error
// prints it beside the canonical name (the operator reads the reason where
// the service stopped, not only in a warning), and RetiredSet carries it.
func TestRetiredName_RefusalCarriesTheMessage(t *testing.T) {
	const why = "the cave moved under the manor"
	r := retiredRig(t, []string{"BATCAVE_PATH=/srv/cave", "BATCAVE_KEY=alfred"}, "",
		config.RetiredName{Name: "BATCAVE_PATH", Canonical: kPath, Message: why},
		config.RetiredName{Name: "BATCAVE_KEY", Canonical: kAPIKey})
	_, err := r.st.Boot(context.Background())
	re, ok := errors.AsType[*config.RetiredNameError](err)
	if !ok {
		t.Fatalf("Boot: err = %v, want *RetiredNameError", err)
	}
	if !strings.Contains(err.Error(), "BATCAVE_PATH (now env "+config.CanonicalEnvName("GOTHAM", kPath)+" or file key "+string(kPath)+"): "+why) {
		t.Errorf("the refusal does not print the reason after its name: %v", err)
	}
	if strings.Count(err.Error(), why) != 1 {
		t.Errorf("the reason is printed for a use that has none: %v", err)
	}
	byName := map[string]string{}
	for _, u := range re.Uses {
		byName[u.Name] = u.Message
	}
	if byName["BATCAVE_PATH"] != why || byName["BATCAVE_KEY"] != "" {
		t.Errorf("Uses messages = %v", byName)
	}
	for _, u := range r.st.RetiredSet() {
		if u.Message != byName[u.Name] {
			t.Errorf("RetiredSet %s message = %q, want %q", u.Name, u.Message, byName[u.Name])
		}
	}
}

// TestNewStore_RefusesBadRetiredList (05-config §1.3.6): an entry with no
// name, a canonical top-level file key, or a name listed twice fails
// NewStore.
func TestNewStore_RefusesBadRetiredList(t *testing.T) {
	for name, rs := range map[string][]config.RetiredName{
		"no name":   {{Canonical: kLevel}},
		"canonical": {{Name: "core", File: true}},
		"twice":     {{Name: "BATCAVE_PATH"}, {Name: "BATCAVE_PATH"}},
	} {
		if _, err := config.NewStore(config.Options{AppID: "gotham", Retired: rs}); err == nil {
			t.Errorf("%s: NewStore succeeded", name)
		}
	}
	if st, err := config.NewStore(config.Options{AppID: "gotham", Retired: []config.RetiredName{
		{Name: "batcave"}, {Name: "batcave", File: true},
	}}); err != nil {
		t.Errorf("an env name and a file key that share a spelling: %v", err)
	} else {
		_ = st.Close(context.Background())
	}
}

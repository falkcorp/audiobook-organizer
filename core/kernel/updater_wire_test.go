// file: core/kernel/updater_wire_test.go
// guid: 3cd09998-6add-432b-b823-40d30a8707c0

package kernel

import (
	"errors"
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/updater"
)

// updaterFlipHost is the identity-boot host with the tasks switch on and an
// updater shipped (Config.Updater). The source is a fake that never answers:
// boot builds the updater and reads nothing from it.
func updaterFlipHost(t *testing.T) (*swapHost, Config) {
	t.Helper()
	h, c := identityHost(t)
	c.TasksBoot = true
	o := updaterOptions(upInputs())
	c.Updater = &o
	c.Version = "v1.2.3" // updater.New refuses a build with no running version
	return h, c
}

// updaterWired is what a boot holds of the updater, each read from the
// booted kernel and nothing else.
type updaterWired struct {
	topic, owner, keyspace, health, built bool
	kinds, routes                         []string
}

func updaterWiredIn(t *testing.T, k *Kernel) updaterWired {
	t.Helper()
	var w updaterWired
	if k.events != nil && k.events.bus != nil {
		_, w.topic = k.events.bus.Catalog().Lookup(updater.FoundTopicName)
	}
	w.owner = slices.Contains(ownerIDs(k), updaterOwnerID)
	_, w.keyspace = k.store.db.Keyspace(updaterOwnerID)
	_, w.health = states(k.healthReg)[componentUpdater]
	w.health = w.health || k.kernelComponentSources().Updater != nil
	w.built = k.updater != nil
	if k.core != nil {
		for _, kind := range k.core.man.TaskLedger {
			if kind == updater.KindCheck || kind == updater.KindApply || kind == updater.KindRollback {
				w.kinds = append(w.kinds, string(kind))
			}
		}
	}
	slices.Sort(w.kinds)
	for key := range updaterRoutes(k.router) {
		w.routes = append(w.routes, key)
	}
	slices.Sort(w.routes)
	return w
}

var updaterRouteKeys = []string{
	"GET /api/core/v1/updater",
	"POST /api/core/v1/updater/apply",
	"POST /api/core/v1/updater/check",
	"POST /api/core/v1/updater/rollback",
}

var updaterKinds = []string{string(updater.KindApply), string(updater.KindCheck), string(updater.KindRollback)}

// TestUpdaterWire_FlipOn: an app that declared the identity boot, turned the
// tasks switch on and ships an updater gets the topic, the c/updater/ owner
// (claimed in the store), the updater, its three kinds, the core.updater
// component and the four routes. One subtest per facet, so dropping one wiring
// line fails exactly one named case.
func TestUpdaterWire_FlipOn(t *testing.T) {
	h, c := updaterFlipHost(t)
	k := h.mustBoot(c)
	w := updaterWiredIn(t, k)
	t.Run("topic", func(t *testing.T) {
		if !w.topic {
			t.Errorf("the bus catalog lacks %s", updater.FoundTopicName)
		}
	})
	t.Run("owner", func(t *testing.T) {
		if !w.owner || !w.keyspace {
			t.Errorf("owner %v keyspace %v: owners %v", w.owner, w.keyspace, ownerIDs(k))
		}
	})
	t.Run("kinds", func(t *testing.T) {
		if !w.built || !slices.Equal(w.kinds, updaterKinds) {
			t.Errorf("built %v kinds %v, want %v", w.built, w.kinds, updaterKinds)
		}
	})
	t.Run("health", func(t *testing.T) {
		// Run's step (3a) registers the kernel's components; a boot alone
		// has not run it.
		if err := k.registerKernelComponents(); err != nil {
			t.Fatal(err)
		}
		st, ok := states(k.healthReg)[componentUpdater]
		if !ok {
			t.Fatal("the health registry lacks core.updater")
		}
		if st.Critical {
			t.Error("core.updater is registered critical")
		}
	})
	t.Run("routes", func(t *testing.T) {
		if !slices.Equal(w.routes, updaterRouteKeys) {
			t.Errorf("updater routes = %v, want %v", w.routes, updaterRouteKeys)
		}
	})
}

// TestUpdaterWire_NeedsTheTasksSwitch: with the identity boot and an updater
// but the tasks switch off, the store still claims c/updater/ (an offline open
// of the same app carries the same declaration), and nothing else is wired:
// the kinds would have no executor and the routes nothing to start.
func TestUpdaterWire_NeedsTheTasksSwitch(t *testing.T) {
	h, c := updaterFlipHost(t)
	c.TasksBoot = false
	k := h.mustBoot(c)
	w := updaterWiredIn(t, k)
	if !w.owner || !w.keyspace {
		t.Errorf("the c/updater/ claim depends on the tasks switch: owner %v keyspace %v", w.owner, w.keyspace)
	}
	if w.built || w.health || len(w.kinds) != 0 || len(w.routes) != 0 {
		t.Errorf("a boot without the tasks switch wired the updater: %+v", w)
	}
}

// TestUpdaterWire_FlipOnWithoutUpdater: an app that flipped but ships no
// updater gets no owner, kind, component or route. The topic is a catalog
// entry, with no publisher.
func TestUpdaterWire_FlipOnWithoutUpdater(t *testing.T) {
	h, c := updaterFlipHost(t)
	c.Updater = nil
	k := h.mustBoot(c)
	w := updaterWiredIn(t, k)
	if w.owner || w.keyspace || w.built || w.health || len(w.kinds) != 0 || len(w.routes) != 0 {
		t.Errorf("a boot with no Updater wired the updater: %+v", w)
	}
	if !w.topic {
		t.Errorf("the catalog lacks %s", updater.FoundTopicName)
	}
}

// TestUpdaterWire_FlipOff: with the identity boot off an Updater in the Config
// wires none of it, and the owner list is the one with no Updater at all.
func TestUpdaterWire_FlipOff(t *testing.T) {
	hOff, cOff := updaterFlipHost(t)
	cOff.IdentityBoot, cOff.TasksBoot = false, false
	kOff := hOff.mustBoot(cOff)

	hBase, cBase := updaterFlipHost(t)
	cBase.IdentityBoot, cBase.TasksBoot, cBase.Updater = false, false, nil
	kBase := hBase.mustBoot(cBase)

	if got, want := ownerIDs(kOff), ownerIDs(kBase); !slices.Equal(got, want) {
		t.Errorf("owners with an Updater on a flip-off boot = %v, want the no-Updater list %v", got, want)
	}
	if w := updaterWiredIn(t, kOff); w.owner || w.keyspace || w.built || w.health || len(w.kinds) != 0 || len(w.routes) != 0 {
		t.Errorf("a flip-off boot wired the updater: %+v", w)
	}
}

// TestUpdaterWire_OwnerOrder: the claim goes after core's own and before the
// modules', in storageOwners' order.
func TestUpdaterWire_OwnerOrder(t *testing.T) {
	h, c := updaterFlipHost(t)
	k := h.mustBoot(c)
	ids := ownerIDs(k)
	i := slices.Index(ids, updaterOwnerID)
	if i < 1 || i+1 >= len(ids) || ids[i+1] != storage.Owner("alfred") {
		t.Fatalf("owners = %v, want %s directly before alfred", ids, updaterOwnerID)
	}
}

// TestUpdaterDeclared: the two predicates.
func TestUpdaterDeclared(t *testing.T) {
	o := updaterOptions(upInputs())
	for _, tc := range []struct {
		name         string
		cfg          Config
		owned, wired bool
	}{
		{"identity, tasks and updater", Config{IdentityBoot: true, TasksBoot: true, Updater: &o}, true, true},
		{"identity and updater (offline)", Config{IdentityBoot: true, Updater: &o}, true, false},
		{"updater alone", Config{Updater: &o, TasksBoot: true}, false, false},
		{"identity and tasks, no updater", Config{IdentityBoot: true, TasksBoot: true}, false, false},
		{"none", Config{}, false, false},
	} {
		k := &Kernel{cfg: tc.cfg}
		if got := k.updaterOwned(); got != tc.owned {
			t.Errorf("%s: updaterOwned = %v, want %v", tc.name, got, tc.owned)
		}
		if got := k.updaterDeclared(); got != tc.wired {
			t.Errorf("%s: updaterDeclared = %v, want %v", tc.name, got, tc.wired)
		}
	}
}

func TestUpdaterSettingsOver(t *testing.T) {
	get := func(s *updaterSettings) func() *updaterSettings { return func() *updaterSettings { return s } }
	if got := updaterSettingsOver(get(nil), updater.ModeCheck)(); got != updater.DefaultSettings(updater.ModeCheck) {
		t.Errorf("nil section = %+v, want the defaults", got)
	}
	got := updaterSettingsOver(get(&updaterSettings{Mode: "check", Channel: "prerelease", MaxDownload: 1 << 20}), updater.ModeOff)()
	if got.Mode != updater.ModeCheck || got.Channel != updater.ChannelPrerelease || got.MaxDownload != 1<<20 {
		t.Errorf("settings = %+v", got)
	}
	got = updaterSettingsOver(get(&updaterSettings{Mode: "auto", Channel: "nightly"}), updater.ModeCheck)()
	if got.Mode != updater.ModeOff || got.Channel != updater.ChannelStable {
		t.Errorf("unknown values = %+v, want off and stable", got)
	}
}

func TestUpdaterRestarter_RefusesBeforeReady(t *testing.T) {
	l := newLifecycle()
	r := updaterRestarter{l: l}
	if err := r.Restart(t.Context(), "swap"); !errors.Is(err, errUpdaterNotReady) {
		t.Errorf("Restart before ready = %v, want errUpdaterNotReady", err)
	}
	l.ready.Store(true)
	if err := r.Restart(t.Context(), "swap"); err != nil {
		t.Errorf("Restart when ready = %v", err)
	}
	if err := (updaterRestarter{}).Restart(t.Context(), "swap"); !errors.Is(err, errUpdaterNotReady) {
		t.Errorf("a nil lifecycle = %v, want errUpdaterNotReady", err)
	}
}

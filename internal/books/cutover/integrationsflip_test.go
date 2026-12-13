// file: internal/books/cutover/integrationsflip_test.go
// guid: 94082d5e-2241-4768-99ba-0708b353d521

package cutover

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/m6"
	"github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/integrations/notify"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage"
)

// The importers M6's config needs non-nil; no test here runs a step, so no
// method is ever called.
type (
	nopInstances struct{ integrations.Importer }
	nopAIJobs    struct{ ai.Importer }
	nopRules     struct{ notify.Importer }
	nopConfig    struct{ config.Importer }
	nopSecrets   struct{ secrets.Importer }
)

// integrationsOpts are M6's inputs over stubs.
func integrationsOpts() *IntegrationsFlipOptions {
	return &IntegrationsFlipOptions{Config: m6.Config{
		Integrations: nopInstances{}, AI: nopAIJobs{}, Notify: nopRules{}, Config: nopConfig{}, Secrets: nopSecrets{},
		SecretNames: func(context.Context) ([]secrets.Name, error) { return nil, nil },
		SecretValue: func(context.Context, secrets.Name) (string, bool, error) { return "", false, nil },
		Legacy:      func() storage.Reader { return nil },
		Effective: func(context.Context, integrations.Ref) (map[string]string, error) {
			return nil, nil
		},
		EnableAIParsing:   func(context.Context) (bool, error) { return true, nil },
		GoogleBooksLimits: func(context.Context) (m6.GoogleBooksLimits, error) { return m6.GoogleBooksLimits{}, nil },
	}}
}

func integrationsFlip(t testing.TB) Flip {
	t.Helper()
	opts := flipOpts(t, true)
	opts.Tasks = tasksOpts()
	opts.Integrations = integrationsOpts()
	f, err := NewFlip(nil, nil, opts)
	if err != nil {
		t.Fatalf("NewFlip(integrations): %v", err)
	}
	return f
}

// TestFlip_IntegrationsOnListIsValid: with the integrations flip on, NewFlip
// registers books.level-1, M2, books.level-2, M3, books.level-3, M4, M5,
// books.level-4 and M6 in that order with M8 last, and ValidateCutoverList
// accepts it against books level 4 and refuses it against level 3.
func TestFlip_IntegrationsOnListIsValid(t *testing.T) {
	f := integrationsFlip(t)
	l := flipList(f, BooksIntegrationsLevel)
	if err := ValidateCutoverList(l); err != nil {
		t.Fatalf("the integrations-on list is invalid: %v", err)
	}
	want := []string{"core.level-1", BooksCutoverLevelStepID, ConfigCutoverID, BooksIdentityLevelStepID, IdentityCutoverID,
		BooksTasksLevelStepID, TasksCutoverID, LogCutoverID, BooksIntegrationsLevelStepID, IntegrationsCutoverID, RewriteID}
	if got := entryNames(l.Entries); !slices.Equal(got, want) {
		t.Errorf("integrations-on entries = %q, want %q", got, want)
	}
	if err := ValidateCutoverList(flipList(f, BooksTasksLevel)); err == nil {
		t.Error("the integrations-on list passed against books level 3, but its last level step raises to 4")
	}
}

// TestFlip_IntegrationsStepLevelAndAfter: M6 is the last data step, raises books
// to level 4 behind books.level-4 (the version after books.level-3's) and runs
// after M5 (brief correction 7); M8 runs after it too, and the pure shape the
// manifest builds with no importers has the same level steps and M8.
func TestFlip_IntegrationsStepLevelAndAfter(t *testing.T) {
	f := integrationsFlip(t)
	if got, want := dataIDs(f.Data), []string{ConfigCutoverID, IdentityCutoverID, TasksCutoverID, LogCutoverID, IntegrationsCutoverID}; !slices.Equal(got, want) {
		t.Fatalf("data steps %v, want %v", got, want)
	}
	m6step := f.Data[4]
	level4 := BooksLevelStepRef(booksLevelVersion + 3)
	if !slices.Equal(stepRefs(m6step.After...), stepRefs(level4, ref(LogCutoverID))) {
		t.Errorf("M6 After = %v, want books.level-4 and M5", stepRefs(m6step.After...))
	}
	if m6step.RaisesLevel != BooksIntegrationsLevel || !m6step.Cutover {
		t.Errorf("M6 raises %d (cutover %v), want %d, a cutover step", m6step.RaisesLevel, m6step.Cutover, BooksIntegrationsLevel)
	}
	wantM8 := stepRefs(ref(ConfigCutoverID), ref(IdentityCutoverID), ref(TasksCutoverID), ref(TasksActivityRewriteID), ref(LogCutoverID), ref(IntegrationsCutoverID))
	if !slices.Equal(stepRefs(f.Rewrite.After...), wantM8) {
		t.Errorf("M8 After = %v, want %v", stepRefs(f.Rewrite.After...), wantM8)
	}
	opts := flipOpts(t, true)
	opts.Tasks, opts.Integrations = &TasksFlipOptions{}, &IntegrationsFlipOptions{}
	shape := NewFlipShape(opts)
	if !slices.Equal(stepRefs(shape.Rewrite.After...), wantM8) || len(shape.Levels) != 4 || len(shape.Data) != 0 {
		t.Errorf("shape: %d levels, %d data, M8 After %v", len(shape.Levels), len(shape.Data), stepRefs(shape.Rewrite.After...))
	}
	if m := shape.Levels[3]; m.Name != BooksIntegrationsLevelStepID || m.Version != booksLevelVersion+3 || m.RaisesLevel != BooksIntegrationsLevel ||
		!slices.Equal(stepRefs(m.After...), stepRefs(BooksLevelStepRef(booksLevelVersion+2))) {
		t.Errorf("fourth level step = %s v%d raising %d after %v", m.Name, m.Version, m.RaisesLevel, stepRefs(m.After...))
	}
}

// TestFlip_IntegrationsNeedsTasks: level 4 is built over level 3 and M6 runs
// after M5, so the integrations flip without the tasks flip is refused.
func TestFlip_IntegrationsNeedsTasks(t *testing.T) {
	opts := flipOpts(t, true)
	opts.Integrations = integrationsOpts()
	_, err := NewFlip(nil, nil, opts)
	if err == nil || !strings.Contains(err.Error(), "needs FlipOptions.Tasks") {
		t.Fatalf("NewFlip(integrations without tasks) = %v, want the refusal", err)
	}
}

// TestFlip_IntegrationsIncompleteConfigRefused: m6.New's own refusal (a missing
// read) surfaces from NewFlip, so a wiring fault fails the build of the list
// instead of a step that errors mid-boot.
func TestFlip_IntegrationsIncompleteConfigRefused(t *testing.T) {
	opts := flipOpts(t, true)
	opts.Tasks = tasksOpts()
	opts.Integrations = integrationsOpts()
	opts.Integrations.Config.EnableAIParsing = nil
	if _, err := NewFlip(nil, nil, opts); err == nil || !strings.Contains(err.Error(), "the integrations flip") {
		t.Fatalf("NewFlip(no EnableAIParsing) = %v, want M6's refusal", err)
	}
}

// TestFlip_IntegrationsSpec: Spec declares level 4, retires every claim M6
// drains whole, adds the nested retired counter:import_path and
// idx:sidx:dirty: claims and the read-write rootscan: claim, and keeps the
// settings blob a read-write, Serialized claim (M2's Residual and M6's); every
// other M6 source range lies inside a retired claim. The claims are the M6
// rig's (m6/rig_test.go spec), so the rig and the shipped manifest agree.
func TestFlip_IntegrationsSpec(t *testing.T) {
	f := integrationsFlip(t)
	base := store.BooksSpec(nil)
	spec := f.Spec(base)
	if spec.Level != BooksIntegrationsLevel {
		t.Errorf("Spec.Level = %d, want %d", spec.Level, BooksIntegrationsLevel)
	}
	if tail := spec.Migrations[len(base.Migrations):]; len(tail) != 4 || tail[3].Name != BooksIntegrationsLevelStepID {
		t.Fatalf("Spec appended %d steps, the last %v; want 4 ending in %s", len(tail), tail, BooksIntegrationsLevelStepID)
	}
	claim := func(key, prefix string) (storage.Claim, bool) {
		i := slices.IndexFunc(spec.Claims, func(c storage.Claim) bool { return c.Key == key && c.Prefix == prefix })
		if i < 0 {
			return storage.Claim{}, false
		}
		return spec.Claims[i], true
	}
	for _, p := range []string{m6.PrefixAIJob, m6.PrefixAIJobBatch, m6.PrefixAIJobPayload, m6.PrefixImportPath, m6.PrefixDailyBudget, m6.PrefixThrottle, m6.PrefixDirty} {
		if c, ok := claim("", p); !ok || c.Mode != storage.ClaimRetired {
			t.Errorf("claim %q: present %v mode %v, want retired", p, ok, c.Mode)
		}
	}
	if c, ok := claim(m6.KeyImportCounter, ""); !ok || c.Mode != storage.ClaimRetired {
		t.Errorf("claim %q: present %v mode %v, want retired", m6.KeyImportCounter, ok, c.Mode)
	}
	if c, ok := claim(m6.KeyBlob, ""); !ok || c.Mode != storage.ClaimReadWrite || !c.Serialized {
		t.Errorf("the blob claim: present %v mode %v serialized %v, want read-write and Serialized", ok, c.Mode, c.Serialized)
	}
	if m6step := f.Data[len(f.Data)-1]; len(m6step.Residual) != 1 || string(m6step.Residual[0]) != m6.KeyBlob {
		t.Errorf("M6 Residual = %q, want the blob alone", m6step.Residual)
	}
	if c, ok := claim("", m6.PrefixRootScan); !ok || c.Mode != storage.ClaimReadWrite {
		t.Errorf("claim %q: present %v mode %v, want read-write", m6.PrefixRootScan, ok, c.Mode)
	}
	// The whole families the nested claims sit in stay read-write.
	for _, p := range []string{"counter:", "idx:"} {
		if c, ok := claim("", p); !ok || c.Mode != storage.ClaimReadWrite {
			t.Errorf("the %s family: present %v mode %v, want read-write", p, ok, c.Mode)
		}
	}
	var retired []storage.Claim
	for _, c := range spec.Claims {
		if c.Mode == storage.ClaimRetired {
			retired = append(retired, c)
		}
	}
	for _, r := range m6.SourceRanges() {
		if string(r.Start) == m6.KeyBlob {
			continue
		}
		if !slices.ContainsFunc(retired, func(c storage.Claim) bool {
			lo, hi := c.Prefix, ""
			if c.Key != "" {
				lo, hi = c.Key, c.Key+"\x00"
			} else {
				hi = string(prefixEndOf(c.Prefix))
			}
			return string(r.Start) >= lo && string(r.End) <= hi
		}) {
			t.Errorf("M6 source range [%q, %q) lies in no retired claim", r.Start, r.End)
		}
	}
}

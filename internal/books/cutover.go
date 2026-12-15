// file: internal/books/cutover.go
// guid: 5a82d1c7-3e94-4f60-b7a8-0c19e6d4f253

package books

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/configkeys"
	"github.com/falkcorp/audiobook-organizer/internal/books/cutover"
	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/m4"
	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/m5"
	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/m6"
	"github.com/falkcorp/audiobook-organizer/internal/books/flipshape"
	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	coreconfig "github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/kernel"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/datamigrate"
	"github.com/falkcorp/mediacore/tasks"
)

// Books' half of F3's cutover (F3-07 d; 03 section 3.8 rows M2, M7, M8). The
// manifest declares three things together or none of them, on one predicate
// (declaresFlip): the level step books.level-1 on its storage spec with the
// spec's Level raised to match (M7), M2 in Manifest.Cutover, and M8 in
// Manifest.Rewrite. Core's half of M7 is the kernel's, registered when a
// manifest declares a cutover (kernel.CoreCutoverOwner). Every boot of the
// module over a database declares them: the config boot they need is core's
// own and always runs.

// flipConfigNames are the config lists app.Options carries: the retired env
// names and file keys (HEAD's names, which core config replaces) and the OPENAI
// ecosystem bindings, with the predicate that lets core config place those
// bindings (and the integrations values M2 stages) onto paths no registered
// section owns (configkeys.ConfigPassthrough).
func flipConfigNames() (retired []coreconfig.RetiredName, bindings []coreconfig.EnvName, passthrough func(coreconfig.Path) bool) {
	return configkeys.RetiredConfigNames(), configkeys.ConfigEnvBindings(), configkeys.ConfigPassthrough
}

// booksLevelStepVersion is the version books.level-1 takes: books' next
// contiguous one, pinned. The cutover-list cell fails when
// nextBooksVersion (the tests' count of the R1 steps) drifts from it, which is a versioned step added
// ahead of the level step that has already shipped.
const booksLevelStepVersion = database.LegacyCap + 3

// StandaloneSpec is books' storage spec for the openers that plan no manifest
// (the op-runner child's store, the restore stager's verify of an archive): the
// R1 spec with the level step and the level the serve boot raises the store to
// (cutover.Flip.Spec). Without it those opens refuse a flipped store as written
// by a newer build.
func StandaloneSpec(base storage.Spec) storage.Spec {
	// Only the level steps and the claims are applied (Flip.Spec reads nothing
	// else): the data steps need M2's inputs, which a standalone open has none
	// of and never runs, so this is the shape alone (cutover.NewFlipShape).
	return cutover.NewFlipShape(flipShapeOptions()).Spec(base)
}

// StandaloneOptions is o with the flip's storage declarations added for an open
// that plans no manifest: books' spec through StandaloneSpec and core's level
// owner (kernel.CoreOwners), so a store the serve boot raised opens at both of
// its levels.
func StandaloneOptions(o database.StandaloneOptions) database.StandaloneOptions {
	o.Spec = StandaloneSpec
	m := Module().(*booksModule)
	m.dbPath = "standalone" // declaresFlip needs a database named; only the declaration is read
	o.ExtraOwners = append(slices.Clone(o.ExtraOwners), kernel.CoreOwners(m)...)
	return o
}

// FastExitModule is books' module as main's app.FastExit reads it
// (--print-storage-levels, --print-capabilities): the manifest a serve boot
// hands app.New, the flip's level step included. Module() alone names no
// database and so declares no flip (declaresFlip); a level vector printed from
// it would read books 0 for a build that raises the store to the cutover
// level. Only the declaration is read: nothing opens the placeholder path.
func FastExitModule() module.Module {
	m := Module().(*booksModule)
	m.dbPath = "fast-exit"
	return m
}

// declaresFlip reports whether this manifest declares F3's cutover: Options
// has named the database (the steps read HEAD's paths, and a module built
// without one, the help listing's, plans no cutover, so a dry run over it never
// raises a level without M2 behind it).
func (m *booksModule) declaresFlip() bool { return m.dbPath != "" }

// storageSpec is books' storage declaration: the R1 spec, plus the level step,
// its level and the retired claims of the rows M2 drains when the flip is
// declared (cutover.Flip.Spec). The step is appended after the observed ones:
// it writes nothing, so it must not run the HNSW observer.
func (m *booksModule) storageSpec() storage.Spec {
	spec := database.BooksSpec(m.beforeMigration)
	if m.declaresFlip() {
		spec = cutover.NewFlipShape(flipShapeOptions()).Spec(spec)
	}
	if derivedIndexesOn() {
		// Books' derived indexes (derived_flip.go): the full-text index, the
		// memdb and the two vector backends.
		spec.Derived = searchindex.DerivedIndexes()
	}
	return spec
}

// cutoverSteps is Manifest.Cutover: nil unless the flip is declared. The func
// is called at P2 (and by Describe and the offline opens, whose importers
// refuse every call); it builds the steps and runs nothing.
func (m *booksModule) cutoverSteps() func(module.Importers) []datamigrate.DataMigration {
	if !m.declaresFlip() {
		return nil
	}
	return func(imp module.Importers) []datamigrate.DataMigration {
		f, err := m.flipSteps(imp)
		if err != nil {
			// Manifest.Cutover has no error return. NewFlip's errors are its step
			// constructors' (IdentityStep's and the identity config's own, m3Config:
			// importers that cannot stage the step; m6.New's, a config missing an
			// importer or a read), which need their flip's option: set only while
			// its switch is on. An error there is not a panic (a boot must refuse,
			// not crash a Describe or an offline plan): it is recorded, the list is
			// empty, and Register refuses the boot with it (cutoverErr). Options has
			// already built and checked the declaration, so what reaches here is the
			// importers the kernel handed, which are its own late forwarders and
			// always carry the reads M3 needs; a failure is a wiring fault.
			m.cutoverErr.Store(&err)
			return nil
		}
		// The activity rewrite is no Cutover step, so it is not in Data; it registers
		// beside them (cutover.Flip.InPlace).
		return append(slices.Clone(f.Data), f.InPlace...)
	}
}

// rewriteStep is Manifest.Rewrite (M8): nil unless the flip is declared.
func (m *booksModule) rewriteStep() *storage.RewriteStep {
	if !m.declaresFlip() {
		return nil
	}
	r := cutover.NewFlipShape(flipShapeOptions()).Rewrite
	return &r
}

// flipSteps is the cutover list over imp: the one value the manifest registers
// and the cutover-list cell validates. The parts that carry no importer (the
// level steps, M8) come from the same value's pure shape, flipShapeOptions, so the
// manifest can build them with zero importers.
func (m *booksModule) flipSteps(imp module.Importers) (cutover.Flip, error) {
	fo := m.flipOptions(imp)
	if fo.Identity != nil {
		d, err := m.identityDecl()
		if err != nil {
			return cutover.Flip{}, err
		}
		cfg, err := d.m3Config(imp)
		if err != nil {
			return cutover.Flip{}, err
		}
		fo.Identity.Config = cfg
	}
	return cutover.NewFlip(imp.Config, imp.Secrets, fo)
}

// identityDecl is the identity declaration: the one Options built and checked, or
// a fresh one for a module that never went through Options (Describe, the offline
// plan).
func (m *booksModule) identityDecl() (*identityDecl, error) {
	if m.idw != nil {
		return m.idw.decl, nil
	}
	return buildIdentityDecl()
}

// flipShapeOptions is the part of flipOptions the shape reads: the level step's
// version and the identity and tasks switches. Identity is on for good since
// B10g, so the shape always carries books.level-2 and the retired identity
// claims. Tasks is nil while tasksFlipOn is false (it is, until the F5-18
// switch); with it on the shape adds books.level-3 with the retired ops-family
// and syslog: claims. The tasks flip is built over the identity flip
// (cutover.NewFlip refuses Tasks without Identity), so the order of the two
// switches cannot be reversed. M3's and M4's own configs are the manifest's,
// which the shape does not read. Integrations is set with integrationsFlipOn
// (F7-09), which adds books.level-4 and M6's claims; it is built over the
// tasks flip (cutover.NewFlip refuses Integrations without Tasks).
func flipShapeOptions() cutover.FlipOptions {
	return flipShapeOptionsAt(flipshape.BooksIntegrationsLevel)
}

// flipShapeOptionsAt is flipShapeOptions for the build whose last flip raises
// books to level: the shipped build passes the highest level its switches turn
// on, and a test models an earlier build (the tasks flip's, level 3) by passing
// that build's level, so the flips above it are left off. A level below 3
// still carries the identity flip (on for good since B10g).
func flipShapeOptionsAt(level int) cutover.FlipOptions {
	fo := cutover.FlipOptions{LevelStepVersion: booksLevelStepVersion}
	if identityOn() {
		fo.Identity = &cutover.IdentityFlipOptions{}
	}
	if tasksFlipOn() && level >= flipshape.BooksTasksLevel {
		fo.Tasks = &cutover.TasksFlipOptions{}
	}
	if integrationsFlipOn() && level >= flipshape.BooksIntegrationsLevel {
		fo.Integrations = &cutover.IntegrationsFlipOptions{}
	}
	return fo
}

// scanStandDownKey is the concurrency key the library scan kinds run under, and
// so the key HEAD's scan stand-down marker holds once imported: books.library.scan
// and books.library.scan-full share it (05-tasks 5T.8.2; the native kinds
// prefix HEAD's "library.scan" key with "books.").
const scanStandDownKey tasks.Key = "books.library.scan"

// tasksStampAt is the instant every Requires stamp M4 imports carries. HEAD
// stored the dependency revision a completion was recorded at, never a time, so
// the stamp has no source time, and the step takes one instant chosen once, not
// read from the clock: a boot that resumes after a crash must import the stamps
// an uninterrupted one would. The date is the day the step was wired; it is
// earlier than every boot that can run the step, so a subject changed since is
// seen as changed since its stamp and its kind runs again, never skipped.
var tasksStampAt = time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)

// unboundRuns is the run reader of an Importers.Tasks that cannot read: every
// call refuses as an unbound importer does.
type unboundRuns struct{}

func (unboundRuns) Get(context.Context, tasks.RunID) (tasks.RunRecord, error) {
	return tasks.RunRecord{}, module.ErrImporterNotBound
}

// tasksFlipOptions is M4's and M5's configs over imp (the kernel's late
// forwarders: the tasks and log importers refuse until it binds them at P4b),
// books' legacy range and a logger that carries names and counts, never a value.
func tasksFlipOptions(imp module.Importers) *cutover.TasksFlipOptions {
	log := logger.FromContext(context.Background()).With("subsystem", "books-cutover")
	return &cutover.TasksFlipOptions{
		Runs: m4.Config{
			Importer: imp.Tasks,
			Legacy: func() storage.Reader {
				if imp.Legacy == nil {
					return nil
				}
				return imp.Legacy(flipshape.BooksOwner)
			},
			// HEAD's reconcile, run by the step before it decodes a row, with its
			// repairs kept in memory: retired claims refuse them as writes (see
			// database.ProjectOpsV3ForCutover).
			Reconcile: func(ctx context.Context) (m4.Reconciled, error) {
				if imp.Legacy == nil {
					return m4.Reconciled{}, errors.New("books: tasks cutover: no legacy range is bound")
				}
				lr, ok := imp.Legacy(flipshape.BooksOwner).(storage.LegacyRange)
				if !ok {
					return m4.Reconciled{}, errors.New("books: tasks cutover: books' legacy range is not bound")
				}
				p, _, err := database.ProjectOpsV3ForCutover(ctx, lr)
				if err != nil {
					return m4.Reconciled{}, err
				}
				return m4.Reconciled{Rows: p.Rows, Hidden: p.Hidden}, nil
			},
			ViewOf:           importedKindView(headFixers),
			ScanStandDownKey: scanStandDownKey,
			// HEAD wrote the maintenance window's date as the local calendar day.
			Location: time.Local,
			StampAt:  tasksStampAt,
			Logger:   log,
		},
		Activity: m4.ActivityConfig{
			// A repairs row's fixer is named only by the run M4 imported, which the
			// kernel's tasks importer reads back (module.Importers.Tasks).
			Runs: func() m4.RunReader {
				if r, ok := imp.Tasks.(m4.RunReader); ok {
					return r
				}
				return unboundRuns{}
			},
			Logger: log,
		},
		Log: m5.Config{Importer: imp.Log, Logger: log},
	}
}

// flipOptions are M2's inputs: HEAD's state directory, database path and
// config.yaml, the legacy range and the key-regen switch the kernel binds at
// P4b through imp, and a logger that carries names and counts, never a value.
func (m *booksModule) flipOptions(imp module.Importers) cutover.FlipOptions {
	opts := cutover.ConfigStepOptions{
		StateDir:     m.stateDir,
		DatabasePath: m.dbPath,
		ConfigFile:   gapFillPath(m.dbPath),
		Logger:       logger.FromContext(context.Background()).With("subsystem", "books-cutover"),
	}
	if imp.Legacy != nil {
		opts.Legacy = func() storage.Reader { return imp.Legacy(flipshape.BooksOwner) }
	}
	opts.AllowKeyRegen = imp.AllowKeyRegen
	if imp.OperatorSet != nil {
		opts.OperatorSet = func(p string) (string, bool) { return imp.OperatorSet(coreconfig.Path(p)) }
	}
	fo := flipShapeOptions()
	fo.Config = opts
	if fo.Tasks != nil {
		fo.Tasks = tasksFlipOptions(imp)
	}
	if fo.Integrations != nil {
		fo.Integrations = &cutover.IntegrationsFlipOptions{Config: integrationsCutoverConfig(imp)}
	}
	return fo
}

// integrationsCutoverConfig is M6's config over imp (05-metadata M1.10; brief
// obligation 4): the kernel's late forwarders for the integrations, AI job,
// notify, config and secrets importers, the secrets reads over the store M2
// wrote, books' legacy range, the operator overlay core's Registry applies
// (m6.EffectiveFromPassthrough over Importers.PassthroughValues, never HEAD's
// environment) and enable_ai_parsing as this boot resolves it. Every read is
// lazy: the importers are bound only at P4b, and the manifest builds this at P2
// and in Describe, where nothing may be read.
func integrationsCutoverConfig(imp module.Importers) m6.Config {
	return m6.Config{
		Integrations: imp.Integrations,
		AI:           imp.AIJobs,
		Notify:       imp.Notify,
		Config:       imp.Config,
		Secrets:      imp.Secrets,
		SecretNames:  imp.SecretNames,
		SecretValue:  imp.SecretValue,
		Legacy: func() storage.Reader {
			if imp.Legacy == nil {
				return nil
			}
			return imp.Legacy(flipshape.BooksOwner)
		},
		Effective:         (&operatorOverlay{values: imp.PassthroughValues}).effective,
		EnableAIParsing:   enableAIParsingAt(imp.Lookup),
		GoogleBooksLimits: googleBooksLimitsAt(imp.Lookup),
		Logger:            logger.FromContext(context.Background()).With("subsystem", "books-cutover"),
	}
}

// operatorOverlay is m6.Config.Effective over Importers.PassthroughValues: the
// operator layer is read once, at the step's first call (after P4b bound it),
// and every later call answers from that snapshot, as EffectiveFromPassthrough
// requires. A read that fails (the forwarder is not bound yet) is not kept, so
// the next call reads again.
type operatorOverlay struct {
	values func() (iter.Seq2[coreconfig.Path, coreconfig.OperatorValue], error)

	mu sync.Mutex
	f  func(context.Context, integrations.Ref) (map[string]string, error)
}

func (o *operatorOverlay) effective(ctx context.Context, ref integrations.Ref) (map[string]string, error) {
	o.mu.Lock()
	f := o.f
	if f == nil {
		if o.values == nil {
			o.mu.Unlock()
			return nil, module.ErrImporterNotBound
		}
		vals, err := o.values()
		if err != nil {
			o.mu.Unlock()
			return nil, fmt.Errorf("books: the operator layer for M6: %w", err)
		}
		f = m6.EffectiveFromPassthrough(vals)
		o.f = f
	}
	o.mu.Unlock()
	return f(ctx, ref)
}

// enableAIParsingAt is m6.Config.EnableAIParsing over Importers.Lookup: the
// effective modules.books.ai.enable_ai_parsing (M2 moved HEAD's value there),
// with HEAD's default, true, when the key is not registered.
// HEAD's Google Books daily-quota settings, where M2 put them.
const (
	keyGoogleBooksDailyLimit      coreconfig.Path = "modules.books.metadata.google_books_daily_limit"
	keyGoogleBooksBackgroundLimit coreconfig.Path = "modules.books.metadata.google_books_background_daily_limit"
	keyGoogleBooksFallbackLimit   coreconfig.Path = "modules.books.metadata.google_books_fallback_daily_limit"
)

// googleBooksLimitsAt is m6.Config.GoogleBooksLimits over Importers.Lookup:
// the effective value of each setting (the operator's layer over the stored
// one), zero when neither sets it, as HEAD read an unset one (F7-09 R32).
func googleBooksLimitsAt(lookup func(coreconfig.Path) (coreconfig.KeyState, bool, error)) func(context.Context) (m6.GoogleBooksLimits, error) {
	return func(context.Context) (m6.GoogleBooksLimits, error) {
		if lookup == nil {
			return m6.GoogleBooksLimits{}, module.ErrImporterNotBound
		}
		read := func(p coreconfig.Path) (int, error) {
			ks, ok, err := lookup(p)
			if err != nil {
				return 0, fmt.Errorf("books: %s for M6: %w", p, err)
			}
			if !ok || len(ks.Effective) == 0 {
				return 0, nil
			}
			var n int
			if err := json.Unmarshal(ks.Effective, &n); err != nil {
				return 0, fmt.Errorf("books: %s for M6 is not an integer: %w", p, err)
			}
			return n, nil
		}
		var l m6.GoogleBooksLimits
		var err error
		if l.Daily, err = read(keyGoogleBooksDailyLimit); err != nil {
			return m6.GoogleBooksLimits{}, err
		}
		if l.Background, err = read(keyGoogleBooksBackgroundLimit); err != nil {
			return m6.GoogleBooksLimits{}, err
		}
		if l.Fallback, err = read(keyGoogleBooksFallbackLimit); err != nil {
			return m6.GoogleBooksLimits{}, err
		}
		return l, nil
	}
}

func enableAIParsingAt(lookup func(coreconfig.Path) (coreconfig.KeyState, bool, error)) func(context.Context) (bool, error) {
	return func(context.Context) (bool, error) {
		if lookup == nil {
			return false, module.ErrImporterNotBound
		}
		ks, ok, err := lookup(gateEnableAIParsing)
		if err != nil {
			return false, fmt.Errorf("books: %s for M6: %w", gateEnableAIParsing, err)
		}
		if !ok || len(ks.Effective) == 0 {
			return true, nil
		}
		var on bool
		if err := json.Unmarshal(ks.Effective, &on); err != nil {
			return false, fmt.Errorf("books: %s for M6 is not a boolean: %w", gateEnableAIParsing, err)
		}
		return on, nil
	}
}

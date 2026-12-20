// file: internal/books/flipshape/shape.go
// guid: 5ce65c3a-5ada-4caf-8558-5a5163f9d500

// Package flipshape is the part of books' R2 cutover that stays declared after
// R3 deletes the cutover's data steps: the level steps books.level-1..4 (and
// books.level-5 of the side-records retirement, TASK-08i), the
// claims the cutover retired, and the M8 rewrite step. A store opens at the
// level these steps raise it to and keeps the retired key spaces reserved, so
// the shape is books' storage declaration for good, while M2..M6 survive only
// as the step IDs of books' upgrade floor.
//
// The retired key spaces are literals here: the packages that computed them
// (the M3..M6 steps) are deleted in R3. TestShapeMatchesCutoverSources in
// internal/books/cutover held them equal to those sources until then.
package flipshape

import (
	"slices"
	"strings"

	"github.com/falkcorp/mediacore/storage"
)

// Options says which of the R2 flips the shape includes. Each flip is built
// over the one before it (identity over config, tasks over identity,
// integrations over tasks); the shipped build has all of them.
type Options struct {
	LevelStepVersion int  // the version books.level-1 takes
	Identity         bool // F4-08: books.level-2 and M3's retired claims
	Tasks            bool // F5-18: books.level-3 and M4/M5's retired claims
	Integrations     bool // F7-09: books.level-4 and M6's claims
	SideRecords      bool // TASK-08i: books.level-5 and the side-record claims
}

// Shape is the declaration of the flips Options names: the level steps in
// order and the M8 rewrite step.
type Shape struct {
	Levels  []storage.Migration
	Rewrite storage.RewriteStep
	opts    Options
}

// New is the shape of opts. M8 runs after the last level step: the data steps
// it ran after (M2..M6) are deleted, and books' upgrade floor refuses a store
// on which any of them is not done, so they need no edge.
func New(opts Options) Shape {
	s := Shape{opts: opts, Levels: []storage.Migration{BooksLevelStep(opts.LevelStepVersion, BooksCutoverLevel)}}
	if opts.Identity {
		s.Levels = append(s.Levels, BooksLevelStep(opts.LevelStepVersion+1, BooksIdentityLevel, BooksLevelStepRef(opts.LevelStepVersion)))
	}
	if opts.Tasks {
		v := opts.LevelStepVersion + len(s.Levels)
		s.Levels = append(s.Levels, BooksLevelStep(v, BooksTasksLevel, BooksLevelStepRef(v-1)))
	}
	if opts.Integrations {
		v := opts.LevelStepVersion + len(s.Levels)
		s.Levels = append(s.Levels, BooksLevelStep(v, BooksIntegrationsLevel, BooksLevelStepRef(v-1)))
	}
	if opts.SideRecords {
		v := opts.LevelStepVersion + len(s.Levels)
		s.Levels = append(s.Levels, BooksLevelStep(v, BooksSideRecordsLevel, BooksLevelStepRef(v-1)))
	}
	last := s.Levels[len(s.Levels)-1]
	s.Rewrite = RewriteStep(BooksLevelStepRef(last.Version))
	return s
}

// Spec is base with the shape applied: the level steps appended after base's
// migrations, Level raised to the last one's, and the claims of the rows the
// flips drained marked retired (plus M3's, M4's and M6's own claims). A
// retired claim keeps its key space reserved and unreadable; it never returns
// to read-write.
func (s Shape) Spec(base storage.Spec) storage.Spec {
	spec := base
	spec.Migrations = append(slices.Clone(base.Migrations), s.Levels...)
	if n := len(s.Levels); n > 0 {
		spec.Level = s.Levels[n-1].RaisesLevel
	}
	spec.Claims = slices.Clone(base.Claims)
	drained := map[string]bool{}
	for _, k := range DrainedSecretKeys {
		drained[k] = true
	}
	var retiredPrefixes []string
	if s.opts.Identity {
		retiredPrefixes = slices.Clone(IdentitySourcePrefixes)
	}
	if s.opts.Tasks {
		retiredPrefixes = append(retiredPrefixes, LogSourcePrefix)
	}
	if s.opts.Integrations {
		retiredPrefixes = append(retiredPrefixes, IntegrationsRetiredPrefixes...)
	}
	if s.opts.SideRecords {
		retiredPrefixes = append(retiredPrefixes, SideRecordPrefixes...)
	}
	for i := range spec.Claims {
		c := &spec.Claims[i]
		if (c.Key != "" && drained[c.Key]) || (c.Prefix != "" && slices.Contains(retiredPrefixes, c.Prefix)) {
			c.Mode = storage.ClaimRetired
		}
		if s.opts.Tasks && c.Prefix != "" && underAny(c.Prefix, TasksSourcePrefixes) {
			c.Mode = storage.ClaimRetired
		}
	}
	if s.opts.Identity {
		for _, k := range IdentitySourceKeys {
			spec.Claims = append(spec.Claims, storage.Claim{Key: k, Mode: storage.ClaimRetired, Serialized: true, Description: "HEAD's bootstrap row (ownership table row 8)"})
		}
	}
	if s.opts.Tasks {
		for _, p := range TasksSourcePrefixes {
			if strings.HasPrefix(p, "setting:") {
				spec.Claims = append(spec.Claims, storage.Claim{Prefix: p, Mode: storage.ClaimRetired, Description: "M4 source: " + p})
			}
		}
		for _, k := range TasksSourceKeys {
			spec.Claims = append(spec.Claims, storage.Claim{Key: k, Mode: storage.ClaimRetired, Description: "M4 source: " + k})
		}
	}
	if s.opts.Integrations {
		spec.Claims = append(spec.Claims,
			storage.Claim{Key: KeyImportCounter, Mode: storage.ClaimRetired, Description: "M6 source: the import-path counter, nested in counter:"},
			storage.Claim{Prefix: PrefixDirty, Mode: storage.ClaimRetired, Description: "M6 source: the search dirty set, nested in idx:"},
			storage.Claim{Prefix: PrefixRootScan, Mode: storage.ClaimReadWrite, Description: "books' per-root scan state, written by M6 and the root scanner"},
		)
	}
	return spec
}

func underAny(p string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(q string) bool { return strings.HasPrefix(p, q) })
}

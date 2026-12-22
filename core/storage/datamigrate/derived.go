// file: core/storage/datamigrate/derived.go
// guid: f7abceb7-e1c5-4049-9dd5-fbac58e1b8c1

package datamigrate

import (
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// DerivedBuildSpec and DerivedBuildTask build the rebuild task of a derived
// index (§5S.3.9). They live here, not in storage, because storage (L1)
// cannot name a tasks type (COR3-7); a module may equally build the same
// tasks.Definition with tasks.Task.
type DerivedBuildSpec struct {
	Title     string
	Reads     []entity.Ref             // module resources the rebuild reads (Effects: ReadOnly over them)
	PermStart string                   // the module permission that may start a rebuild by hand
	Manage    rbac.Requirement         // required: who may cancel, discard, decide or approve a rebuild run (tasks.Permissions.Manage); the module's, never a default
	Timeout   time.Duration            // 0 = 24h (library-scale, as Batch)
	Run       func(rc *tasks.RC) error // its library-scale loops declare their tasks.Parallelism (R7)
}

// DefaultDerivedBuildTimeout is DerivedBuildSpec.Timeout when it is zero.
// Name coined by F2-06.
const DefaultDerivedBuildTimeout = 24 * time.Hour

// DerivedBuildSystemStart is every derived build's Perms.SystemStart: the
// kernel's Run step (3a) starts a build as the owning module's system actor
// when the index's record or Load says one is owed (05-storage §5S.3.9), and
// that actor need not hold the PermStart a person needs to start it by hand.
const DerivedBuildSystemStart = "the kernel's start step (3a) rebuilds a derived index whose record or Load owes a build"

// DerivedBuildTask returns the tasks.Definition of kind
// "<module>.derived.<name>.build" (name module-relative, e.g. "hnsw"), with
// Resume set to restart from scratch; Registrar.DerivedIndex takes it (06).
//
// Like every tasks constructor it never panics: a bad module or name, a
// missing Title, Run, PermStart or Manage is one of tasks.Problems(def), which
// registration reports.
//
//tasklint:constructor modules call it and pass the result to Registrar.DerivedIndex (05-storage §5S.3.9); core builds no derived index
func DerivedBuildTask(module, name string, s DerivedBuildSpec) tasks.Definition {
	timeout := s.Timeout
	if timeout == 0 {
		timeout = DefaultDerivedBuildTimeout
	}
	var start rbac.Requirement
	if s.PermStart != "" {
		start = rbac.Need(rbac.Permission(s.PermStart))
	}
	var run func(rc *tasks.RC, _ struct{}) (struct{}, error)
	if r := s.Run; r != nil {
		run = func(rc *tasks.RC, _ struct{}) (struct{}, error) {
			err := r(rc)
			if err == nil {
				rc.SuccessSummary("derived index built")
			}
			return struct{}{}, err
		}
	}
	// The spec is a literal inside the tasks.Task call so that archtest's
	// guards can read its Resume policy (05-tasks §5T.3.6).
	return tasks.Task(tasks.Kind(module+".derived."+name+".build"), tasks.TaskSpec[struct{}, struct{}]{
		Title:   s.Title,
		Effects: tasks.ReadOnly(s.Reads...),
		Perms:   tasks.Permissions{Start: start, Manage: s.Manage, SystemStart: DerivedBuildSystemStart},
		Resume:  tasks.ResumeFromZero,
		Timeout: timeout,
		Run:     run,
	})
}

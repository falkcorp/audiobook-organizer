// file: core/backup/tasks.go
// guid: 5a8d3f71-0b26-4c94-9e1d-2f7c6b0a4e83

package backup

import (
	"errors"
	"fmt"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// The kinds of 05-backup B8. Create, verify, prune and stage-restore share one
// resource and one concurrency key, so the executor never runs two of them at
// once (TestBackupTaskExclusive); the Service refuses the same overlap for a
// direct caller with ErrBackupInProgress.
const (
	KindCreate                tasks.Kind = "core.backup.create"
	KindVerify                tasks.Kind = "core.backup.verify"
	KindPrune                 tasks.Kind = "core.backup.prune"
	KindStageRestoreFromPoint tasks.Kind = "core.backup.stage-restore-from-point"
	KindStageRestore          tasks.Kind = "core.backup.stage-restore"
)

// The schedule keys are backup's own (R2-7): type tasks.ScheduleConfig.
const (
	ScheduleCreateKey = "core.backup.schedules.create"
	ScheduleVerifyKey = "core.backup.schedules.verify"
)

// taskKey is the concurrency key every backup task shares.
const taskKey tasks.Key = "core.backup"

// Resource is the one exclusive backup resource (§5B.6).
func Resource() entity.Ref { return entity.Ref{Module: "core", Kind: "backup", ID: "main"} }

// CreateParams are core.backup.create's parameters.
type CreateParams struct {
	Reason             string `json:"reason,omitempty"`
	IncludeDerived     bool   `json:"include_derived,omitempty"`
	IncludeRecreatable bool   `json:"include_recreatable,omitempty"`
}

// CreateResult is what a create run reports.
type CreateResult struct {
	ArchiveID ArchiveID `json:"archive_id"`
	Name      string    `json:"name"`
	Size      int64     `json:"size"`
	Verified  bool      `json:"verified"`
}

// VerifyTaskResult is what a verify run reports.
type VerifyTaskResult struct {
	Checked   int `json:"checked"`
	Opened    int `json:"opened"`
	Rewrapped int `json:"rewrapped"`
	Failed    int `json:"failed"`
}

// StageParams are core.backup.stage-restore's parameters: the route's body.
type StageParams struct {
	ArchiveID               ArchiveID `json:"archive_id"`
	Verify                  string    `json:"verify,omitempty"` // "checksum", "entries" or "open" (default)
	AllowWeakVerify         bool      `json:"allow_weak_verify,omitempty"`
	Foreign                 bool      `json:"foreign,omitempty"`
	ReplaceConfig           bool      `json:"replace_config,omitempty"`
	AcceptUnreadableSecrets bool      `json:"accept_unreadable_secrets,omitempty"`
	Restart                 bool      `json:"restart,omitempty"`
}

// StageResult is what a stage-restore run reports.
type StageResult struct {
	Pending         PendingRestore `json:"pending"`
	RestartRequired bool           `json:"restart_required"`
}

// RunSummary describes the archive created by a scheduled backup.
func (r CreateResult) RunSummary() string {
	if r.Verified {
		return fmt.Sprintf("%d bytes backed up and verified", r.Size)
	}
	return fmt.Sprintf("%d bytes backed up", r.Size)
}

// RunSummary reports verification separately from opening an archive.
func (r VerifyTaskResult) RunSummary() string {
	if r.Checked == 0 && r.Failed == 0 {
		return "no backups to verify"
	}
	return fmt.Sprintf("%d backups checked, %d opened, %d rewrapped, %d failed", r.Checked, r.Opened, r.Rewrapped, r.Failed)
}

// RunSummary distinguishes staging from a completed restore.
func (StageResult) RunSummary() string { return "restore staged for the next restart" }

// PruneResult counts archive deletions, including failed attempts that
// retention logs and skips.
type PruneResult struct {
	Removed int `json:"removed"`
	Failed  int `json:"failed"`
}

func (r PruneResult) RunSummary() string {
	if r.Removed == 0 && r.Failed == 0 {
		return "no backups due for removal"
	}
	return fmt.Sprintf("%d backups removed, %d failed", r.Removed, r.Failed)
}

// Empty is an empty parameter.
type Empty struct{}

// The four core.backup.* definitions, one constructor each. The kernel passes
// them to Registrar.Tasks at P6 once the app opts into core backup (F8-04);
// until then nothing registers them (ABO keeps its own backup task). Each is
// 05-backup B8's row over s; a nil s yields a definition whose Run is nil,
// which tasks.Problems reports ("Task has no Run"), so registration fails
// closed instead of panicking when a task starts.

// CreateTask is core.backup.create: it writes a verified archive, then applies
// retention, on the app's schedule (ScheduleCreateKey). A run a restart
// interrupted runs again under the same run ID (taskCreate): dropped, it would
// leave the app without a backup until the next schedule, and an app that
// restarts at that hour every day would have none at all.
//
//tasklint:constructor the kernel passes the result to Registrar.Tasks at P6 from F8-04; this package registers nothing
func CreateTask(s *Svc) tasks.Definition {
	return tasks.Task(KindCreate, tasks.TaskSpec[CreateParams, CreateResult]{
		Title: "Back up", Help: "Writes a verified archive of the database, the config file and the modules' own data into the backup directory, then applies retention.",
		Effects: tasks.Writes(Resource()), Perms: scheduledBackups(), Resume: tasks.ResumeContinue, ConcurrencyKey: taskKey, Timeout: 12 * time.Hour,
		Priority: tasks.PrioritySystem, Guaranteed: true, // everything else pauses while it runs (owner, 2026-12-30)
		Schedule: tasks.ScheduleFromConfig(ScheduleCreateKey).Live(), Dedupe: tasks.DedupePolicy{AnyParams: true},
		Run: createRun(s),
	})
}

// createRun is CreateTask's Run, nil for a nil s. It is a function rather than
// a variable so the ResumeContinue guard can follow it to taskCreate's checkpoint.
func createRun(s *Svc) func(*tasks.RC, CreateParams) (CreateResult, error) {
	if s == nil {
		return nil
	}
	return s.taskCreate
}

// VerifyTask is core.backup.verify: it re-verifies the newest archives, opens
// the newest, and re-signs archives made under a retiring key, on the app's
// schedule (ScheduleVerifyKey).
//
//tasklint:constructor the kernel passes the result to Registrar.Tasks at P6 from F8-04; this package registers nothing
func VerifyTask(s *Svc) tasks.Definition {
	var run func(*tasks.RC, Empty) (VerifyTaskResult, error)
	if s != nil {
		run = s.taskVerify
	}
	return tasks.Task(KindVerify, tasks.TaskSpec[Empty, VerifyTaskResult]{
		Title: "Verify backups", Help: "Re-verifies the newest archives, opens the newest one, and re-signs archives made under a derivation key that is being retired.",
		Effects: tasks.Writes(Resource()), Perms: scheduledBackups(), Resume: tasks.ResumeDrop, ConcurrencyKey: taskKey, Timeout: 6 * time.Hour,
		Schedule: tasks.ScheduleFromConfig(ScheduleVerifyKey).Live(),
		Run:      run,
	})
}

// PruneTask is core.backup.prune: it applies the retention bounds.
//
//tasklint:constructor the kernel passes the result to Registrar.Tasks at P6 from F8-04; this package registers nothing
func PruneTask(s *Svc) tasks.Definition {
	var run func(*tasks.RC, Empty) (PruneResult, error)
	if s != nil {
		run = s.taskPrune
	}
	return tasks.Task(KindPrune, tasks.TaskSpec[Empty, PruneResult]{
		Title: "Prune backups", Help: "Applies the retention bounds to the backup directory, never deleting the newest verified archive or one a pending restore needs.",
		Effects: tasks.Writes(Resource()), Perms: manageBackups(), Resume: tasks.ResumeDrop, ConcurrencyKey: taskKey, Timeout: 30 * time.Minute,
		Run: run,
	})
}

// StageRestoreTask is core.backup.stage-restore: it verifies an archive and
// stages it for the next start. 05-backup §5B.3.4 names it "task
// core.backup.stage-restore (POST /api/core/v1/backups/{id}/restore, permission
// core:backup.restore (Sensitive, AuthRequired, 05-rbac), credential-change
// route with owner proof". Start is that permission, and OwnerRouteOnly keeps
// the kind off the generic task API, which would start it without the route's
// interactive and owner guards.
//
// The service refuses every restore that carries no RestoreProof
// (ErrRestoreNotAuthorized), and a task run's context carries none, so a run of
// this kind stages nothing until whoever enqueues it can hand the run an owner
// proof. Today the restore route calls StageRestore itself and enqueues nothing.
//
//tasklint:constructor the kernel passes the result to Registrar.Tasks at P6 from F8-04; this package registers nothing
func StageRestoreTask(s *Svc) tasks.Definition {
	var run func(*tasks.RC, StageParams) (StageResult, error)
	if s != nil {
		run = s.taskStage
	}
	return tasks.Task(KindStageRestore, tasks.TaskSpec[StageParams, StageResult]{
		Title: "Stage a restore", Help: "Verifies an archive and stages it for the next start. The live data is not touched until the service restarts.",
		Effects: tasks.Writes(Resource()), Perms: tasks.Permissions{Start: rbac.Need("core:backup.restore"), Manage: rbac.Need("core:tasks.manage"), OwnerRouteOnly: stageRouteReason}, Resume: tasks.ResumeDrop,
		ConcurrencyKey: taskKey, Timeout: 6 * time.Hour,
		Run: run,
	})
}

// StagePointParams identifies the local snapshot selected by the owner.
type StagePointParams struct {
	Name string `json:"name"`
}

// StageRestoreFromPointTask shares the archive task's exclusion and owner proof.
func StageRestoreFromPointTask(s *Svc) tasks.Definition {
	var run func(*tasks.RC, StagePointParams) (StageResult, error)
	if s != nil {
		run = func(rc *tasks.RC, p StagePointParams) (StageResult, error) {
			pr, err := s.StageRestoreFromPoint(WithProgress(rc.Context(), runProgress{rc}), p.Name, RestoreOptions{Restart: true})
			return StageResult{Pending: pr, RestartRequired: true}, err
		}
	}
	return tasks.Task(KindStageRestoreFromPoint, tasks.TaskSpec[StagePointParams, StageResult]{
		Title: "Restore a local snapshot", Help: "Stages a restore point and requests a restart.",
		Effects: tasks.Writes(Resource()), Perms: tasks.Permissions{Start: rbac.Need(rbac.CoreAdmin), Manage: rbac.Need("core:tasks.manage"), OwnerRouteOnly: stageRouteReason}, Resume: tasks.ResumeDrop,
		ConcurrencyKey: taskKey, Timeout: 6 * time.Hour, Run: run,
	})
}

// stageRouteReason is why core.backup.stage-restore is not startable through
// the generic task API: the restore route (core/internal/backuphttp) requires an
// interactive session and the owner's assurance on top of core:backup.restore
// (05-backup §5B.3.8), which a definition cannot state. The route stages the
// restore itself today; it enqueues no run of this kind.
const stageRouteReason = "a restore needs the restore route's interactive owner proof; the route stages it and enqueues no run of this kind"

// manageBackups is the permission the create, verify and prune tasks start
// with.
func manageBackups() tasks.Permissions {
	return tasks.Permissions{Start: rbac.Need("core:system.manage"), Manage: rbac.Need("core:tasks.manage")}
}

// scheduledStartReason is the reviewed reason core.backup.create and
// core.backup.verify carry (tasks.Permissions.SystemStart): the scheduler's tick
// starts them as core's system actor, which cannot hold core:system.manage
// (AuthRequired). A person's or an API key's start still needs it.
const scheduledStartReason = "started by the scheduler's tick as core's system actor, which cannot hold core:system.manage (AuthRequired); a person's or an API key's start keeps it"

// scheduledBackups is manageBackups for the two kinds the scheduler starts.
func scheduledBackups() tasks.Permissions {
	p := manageBackups()
	p.SystemStart = scheduledStartReason
	return p
}

// createCheckpoint is what an interrupted create run leaves for its next
// attempt.
type createCheckpoint struct {
	// Reason is the first attempt's: a resumed run's trigger is
	// tasks.TriggerResume, which no longer says the schedule started it.
	Reason string `json:"reason"`
	// ArchiveID is the archive the run was about to publish, "" before that.
	ArchiveID ArchiveID `json:"archive_id,omitempty"`
}

// taskCreate makes one archive per run, however many restarts interrupt it. An
// attempt records its archive's ID before it publishes the file, so the next
// one finishes a published archive (sidecars, verification) instead of writing
// a second. An attempt interrupted earlier has published nothing: the next one
// starts over, and create first removes the temporary files it left.
func (s *Svc) taskCreate(rc *tasks.RC, p CreateParams) (CreateResult, error) {
	ctx := WithProgress(rc.Context(), runProgress{rc})
	var ck createCheckpoint
	resumed, err := rc.Restore(&ck)
	if err != nil {
		return CreateResult{}, fmt.Errorf("backup: read the run's checkpoint: %w", err)
	}
	if resumed && ck.ArchiveID != "" {
		a, ok, err := s.finishCreated(ctx, ck.ArchiveID)
		if ok || err != nil {
			return createResult(a), err
		}
	}
	reason := p.Reason
	if reason == "" {
		reason = ck.Reason
	}
	if reason == "" {
		reason = "manual"
		if rc.Trigger() == tasks.TriggerSchedule {
			reason = "schedule"
		}
	}
	save := func(id ArchiveID) error {
		if err := rc.Checkpoint(createCheckpoint{Reason: reason, ArchiveID: id}); err != nil {
			return fmt.Errorf("backup: record the run's checkpoint: %w", err)
		}
		return rc.FlushCheckpoints()
	}
	if err := save(""); err != nil {
		return CreateResult{}, err
	}
	a, err := s.createRun(ctx, CreateOptions{Reason: reason, IncludeDerived: p.IncludeDerived, IncludeRecreatable: p.IncludeRecreatable}, save)
	return createResult(a), err
}

// createResult reports a. A created archive that failed its own verification
// is reported by the run's error, with the archive in the result so the person
// sees which one.
func createResult(a Archive) CreateResult {
	return CreateResult{ArchiveID: a.ID, Name: a.Name, Size: a.Size, Verified: a.Verified != nil && a.Verified.OK}
}

// taskVerify re-verifies the newest VerifyKeep archives at the entries level,
// the newest Own one at the open level, and re-signs every Own archive made
// under a derivation key that is no longer the active one (SEC2-24). Only an
// Own archive is ever opened here: the open level hands the archive's store to
// Pebble, and an archive that is not provably this install's (a Foreign import,
// a legacy file) is opened only when someone asks for that one archive by name.
// Every archive is attempted; any failed verification fails the run, after the
// rest were tried.
func (s *Svc) taskVerify(rc *tasks.RC, _ Empty) (VerifyTaskResult, error) {
	ctx := WithProgress(rc.Context(), runProgress{rc})
	var res VerifyTaskResult
	all, err := s.List(ctx)
	if err != nil {
		return res, err
	}
	keep := max(1, s.o.settings().VerifyKeep)
	var errs []error
	opened := false
	for i, a := range all { // newest first
		if i >= keep {
			break
		}
		if err := ctx.Err(); err != nil {
			return res, err
		}
		level := VerifyEntries
		if !opened && a.Provenance == Own {
			level, opened = VerifyOpen, true
		}
		if _, err := s.Verify(ctx, a.ID, level); err != nil {
			res.Failed++
			errs = append(errs, fmt.Errorf("%s: %w", a.ID, err))
			continue
		}
		res.Checked++
		if level == VerifyOpen {
			res.Opened++
		}
	}
	active := s.o.Keyring.ActiveDeriveID()
	for _, a := range all {
		if a.Provenance != Own || a.Manifest == nil || a.Manifest.Provenance.KeyID == active {
			continue
		}
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if _, err := s.Rewrap(ctx, a.ID); err != nil {
			if errors.Is(err, ErrBackupInProgress) {
				return res, err
			}
			res.Failed++
			errs = append(errs, fmt.Errorf("rewrap %s: %w", a.ID, err))
			continue
		}
		res.Rewrapped++
	}
	return res, errors.Join(errs...)
}

func (s *Svc) taskPrune(rc *tasks.RC, _ Empty) (PruneResult, error) {
	return s.pruneBackups(rc.Context())
}

func (s *Svc) taskStage(rc *tasks.RC, p StageParams) (StageResult, error) {
	level := VerifyInvalid
	switch p.Verify {
	case "":
	case "checksum":
		level = VerifyChecksum
	case "entries":
		level = VerifyEntries
	case "open":
		level = VerifyOpen
	default:
		return StageResult{}, fmt.Errorf("backup: unknown verify level %q", p.Verify)
	}
	pr, err := s.StageRestore(WithProgress(rc.Context(), runProgress{rc}), p.ArchiveID, RestoreOptions{
		Verify: level, AllowWeakVerify: p.AllowWeakVerify, Foreign: p.Foreign, ReplaceConfig: p.ReplaceConfig,
		AcceptUnreadableSecrets: p.AcceptUnreadableSecrets, Restart: p.Restart,
	})
	return StageResult{Pending: pr, RestartRequired: true}, err
}

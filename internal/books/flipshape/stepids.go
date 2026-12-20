// file: internal/books/flipshape/stepids.go
// guid: 359f1b3d-0f5d-41f1-b089-851054b4b811

package flipshape

import (
	"github.com/falkcorp/mediacore/storage"
)

// The step IDs of the R2 cutover (05-storage §5S.3.13 "The list"; 03 §3.8's
// order M1, M7, M2, M3, M4, M5, M6, M8). This file is the one place that
// reserves them: F4-06 (M3), F5-16 (M4), F5-15 (M5), F7-08 (M6) and R3-02's
// UpgradeFloor.Requires take their ID from here and never coin another, and
// nothing in this package spells an ID as a literal. Every ID is
// "<owner>.<name>" with <name> matching [a-z][a-z0-9-]*
// (TestStepIDs_UniqueAndWellFormed). The names are coined by F3-06; the
// spec names none of them.
//
// A flip that adds a step adds its own level constant and level-step ID
// beside the ones below, never editing an earlier level's constant or ID and
// never the M8 ID (D15, F3-04's "Flip mechanism").

// BooksOwner is the storage owner of every step below: books' module ID.
const BooksOwner storage.Owner = "books"

// BooksCutoverLevel is the books reader level M7 raises books to in F3's flip
// (05-storage §5S.3.7): the level M2's RaisesLevel names, the one
// books.level-<n> step raises books to, and the Spec.Level F3-07 declares.
// An earlier build's level is 0.
const BooksCutoverLevel = 1

// BooksCutoverLevelStepID is the ID of books' half of M7 for F3's level
// (03 §3.8 row M7): storage.LevelStepName(BooksOwner, BooksCutoverLevel).
// It names a versioned step, not a data migration, so the step a later one
// runs After is the StepRef {Owner: BooksOwner, Version: <its version>}
// (BooksLevelStepRef); the version is the owner's next contiguous one, which
// F3-07 knows.
const BooksCutoverLevelStepID = "books.level-1"

// BooksIdentityLevel is the books reader level of the identity flip (F4-08):
// the level M3's RaisesLevel names, the one books.level-2 raises books to, and
// the Spec.Level the flip declares once it is on. It is the next level after
// BooksCutoverLevel and leaves that constant, and its step, as they were.
const BooksIdentityLevel = 2

// BooksIdentityLevelStepID is the ID of books' level step for the identity
// flip: storage.LevelStepName(BooksOwner, BooksIdentityLevel). Its version is
// books.level-1's plus one (Flip's contiguous-version rule), so M3 names it
// through BooksLevelStepRef like M2 names books.level-1.
const BooksIdentityLevelStepID = "books.level-2"

// BooksTasksLevel is the books reader level of the tasks flip (F5-18): the
// level M4 and M5 raise books to, the one books.level-3 raises it to, and the
// Spec.Level the flip declares once it is on. It is the next level after
// BooksIdentityLevel and leaves that constant, and its step, as they were. The
// tasks flip rides the identity flip (level 3 is built over level 2: M4 names
// M3 in its After, and a tasks flip without identity is refused by NewFlip).
const BooksTasksLevel = 3

// BooksTasksLevelStepID is the ID of books' level step for the tasks flip:
// storage.LevelStepName(BooksOwner, BooksTasksLevel). Its version is
// books.level-2's plus one (Flip's contiguous-version rule), so M4 and M5 name
// it through BooksLevelStepRef like M3 names books.level-2.
const BooksTasksLevelStepID = "books.level-3"

// BooksIntegrationsLevel is the books reader level of the integrations flip
// (F7-09): the level M6 raises books to, the one books.level-4 raises it to,
// and the Spec.Level the flip declares once it is on. It is the next level
// after BooksTasksLevel and leaves that constant, and its step, as they were.
// The integrations flip rides the tasks flip (level 4 is built over level 3:
// M6 names M5 in its After, and an integrations flip without tasks is refused
// by NewFlip).
const BooksIntegrationsLevel = 4

// BooksIntegrationsLevelStepID is the ID of books' level step for the
// integrations flip: storage.LevelStepName(BooksOwner,
// BooksIntegrationsLevel). Its version is books.level-3's plus one (Flip's
// contiguous-version rule), so M6 names it through BooksLevelStepRef like M4
// and M5 name books.level-3.
const BooksIntegrationsLevelStepID = "books.level-4"

// BooksSideRecordsLevel is the books reader level of the side-records
// retirement (TASK-08i, docs/plans/2026-12-side-records-to-core.md): the level
// books.level-5 raises books to before SideRecordsCutoverID moves the
// taskresult:/taskstate:/tasksummary: families into core's run store and
// retires their claims. It is the next level after BooksIntegrationsLevel and
// leaves that constant, and its step, as they were. A build below it still
// writes those families and writes core rows without rows-by-subject entries,
// so it must refuse a store this level opened.
const BooksSideRecordsLevel = 5

// BooksSideRecordsLevelStepID is the ID of books' level step for the
// side-records retirement: storage.LevelStepName(BooksOwner,
// BooksSideRecordsLevel). Its version is books.level-4's plus one.
const BooksSideRecordsLevelStepID = "books.level-5"

// SideRecordsCutoverID is the side-records step (TASK-08i): the per-run
// families books kept beside core's run records after the tasks flip
// (taskresult:, taskstate:, tasksummary:) converted into core run rows and
// named checkpoints or deleted, the v1 result checkpoints M4 imported
// (head-v1-result:) converted into core run rows, and the rows-by-subject
// index rebuilt. Unlike the R2 IDs below it is not on books' upgrade floor.
const SideRecordsCutoverID = "books.side-records-cutover"

// IDs of the cutover data steps.
const (
	// ConfigCutoverID is M2, config and secrets (03 §3.8 row M2; 05-config
	// §1.12.2): the settings blob's fields into core's config store under
	// canonical keys, the plaintext blob secrets and HEAD's four encrypted
	// rows into core's secrets store.
	ConfigCutoverID = "books.config-cutover"

	// IdentityCutoverID is M3, Identity (03 §3.8 row M3; F4-06): users, OAuth
	// identities, the invite allow-list, API keys and roles into core's auth
	// and rbac stores.
	IdentityCutoverID = "books.identity-cutover"

	// TasksCutoverID is M4, tasks (03 §3.8 row M4; F5-16): runs, schedule
	// clocks, markers and the Requires stamps into core's task store.
	TasksCutoverID = "books.tasks-cutover"

	// TasksActivityRewriteID is M4's second step (05-tasks 5T.8.2; F5-16): the
	// activity feed's HEAD def IDs renamed to the task kinds, in place. It runs
	// after TasksCutoverID, because a repairs row's fixer is named only by the
	// run the first step imported. It is not a Cutover step (the feed stays
	// books' read-write claim), so it is registered beside the list's data
	// steps, not in it (Flip.InPlace).
	TasksActivityRewriteID = "books.tasks-activity-rewrite"

	// LogCutoverID is M5, the system log (03 §3.8 row M5; F5-15): the syslog:
	// rows into core's log journal.
	LogCutoverID = "books.log-cutover"

	// IntegrationsCutoverID is M6, integrations (03 §3.8 row M6; F7-08): the
	// blob's instance fields with their secret refs into core's integrations
	// store, then the blob deleted.
	IntegrationsCutoverID = "books.integrations-cutover"
)

// RewriteID is M8, the store rewrite (03 §3.8 row M8; 05-storage §5S.3.13
// "M8: the rewrite"): the one fixed ID for all of R2 (D15). A later flip
// inserts its steps before M8 and never renames, replaces or removes it.
const RewriteID = "books.rewrite"

// CutoverStepIDs are the R2 cutover's data steps, in the order they ran: the
// steps books' upgrade floor requires done. Their code is deleted (R3-02);
// only these IDs remain.
var CutoverStepIDs = []string{
	ConfigCutoverID,
	IdentityCutoverID,
	TasksCutoverID,
	TasksActivityRewriteID,
	LogCutoverID,
	IntegrationsCutoverID,
}

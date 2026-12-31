// file: internal/taskkit/schedule.go
// guid: 4c1f8b7e-3a52-4d96-8e0b-6f2d9a7c1e43

// Package taskkit holds the one helper every books task constructor shares for
// declaring a schedule: the schedule and the SystemStart reason it needs are
// set in the same statement, so a kind can not carry one without the other.
package taskkit

import (
	"slices"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// ScheduledStartReason is the reviewed reason (tasks.Permissions.SystemStart) of
// every scheduled books kind: the scheduler's tick starts the kind as the books
// system actor, which cannot hold a Start that asks for core:system.manage or
// another AuthRequired scope (the settings.manage expansion does), and the
// schedule's own authority (05-tasks 5T.3.8) is what runs it. A person's or an
// API key's start of the same kind is judged on Start alone.
const ScheduledStartReason = "started by the scheduler's tick as the books system actor, which cannot hold a Start that asks for an AuthRequired scope (core:system.manage in the settings.manage expansion); a person's or an API key's start of the kind keeps Start"

// SetSchedule applies a module's schedule hook to c for kind and, when the hook
// declares a schedule, sets Perms.SystemStart in the same statement. A nil hook
// or a hook that returns nil (the kind is not scheduled) changes nothing, so an
// unscheduled kind never carries the flag.
//
// SetSchedule also applies ScanStartKinds: a kind listed there takes
// books:scan into its Start whether or not this boot schedules it, and keeps
// its Cancel at the Start it had.
func SetSchedule(c *tasks.Common, kind tasks.Kind, sched func(tasks.Kind) *tasks.Schedule) {
	if slices.Contains(ScanStartKinds, kind) {
		// Cancel left zero means Start (05-tasks); pin it to the Start before
		// the scan is added, so stopping a run keeps HEAD's settings.manage
		// gate (DELETE /operations/v2/:id) and only starting asks for scans.
		if c.Perms.Cancel.IsZero() {
			c.Perms.Cancel = c.Perms.Start
		}
		c.Perms.Start = withScan(c.Perms.Start)
	}
	if sched == nil {
		return
	}
	s := sched(kind)
	if s == nil {
		return
	}
	c.Schedule = s
	c.Perms.SystemStart = ScheduledStartReason
}

// Scheduled returns p with Perms.SystemStart set to ScheduledStartReason when
// the kind is scheduled (sched is non-nil), for the constructors that receive
// the schedule itself instead of the hook. An unscheduled kind (nil) is
// returned unchanged.
func Scheduled(p tasks.Permissions, sched *tasks.Schedule) tasks.Permissions {
	if sched != nil {
		p.SystemStart = ScheduledStartReason
	}
	return p
}

// EnqueuedByScheduledReason is the reviewed reason (tasks.Permissions.SystemStart)
// of a kind that only a scheduled kind's run starts, as a child through
// rc.Enqueue: the scheduled parent's run is system-started, so its child is
// judged on the books system actor, which cannot hold a Start that asks for an
// AuthRequired scope (core:system.manage in the settings.manage expansion). The
// grant is not a schedule of its own and opens no other start: a person's or an
// API key's start of the kind keeps Start, and nothing but a system-started run
// of the declaring parent reaches the child as a system start (the parent
// declares it in Enqueues, and core's P7 refuses the flag when it does not).
const EnqueuedByScheduledReason = "started as a child by a run the scheduler's tick started (the parent declares it in Enqueues), as the books system actor, which cannot hold a Start that asks for an AuthRequired scope (core:system.manage in the settings.manage expansion); a person's or an API key's start of the kind keeps Start"

// SetEnqueuedBy sets Perms.SystemStart on c to EnqueuedByScheduledReason when
// the parent kind is scheduled (sched(parent) is non-nil), and changes nothing
// otherwise: a parent that no schedule runs has no system-started run, so its
// child needs no grant and core would refuse one as unused. It does not set a
// schedule on c.
func SetEnqueuedBy(c *tasks.Common, parent tasks.Kind, sched func(tasks.Kind) *tasks.Schedule) {
	if sched == nil || sched(parent) == nil {
		return
	}
	c.Perms.SystemStart = EnqueuedByScheduledReason
}

// DebouncedStartReason is the reviewed reason (tasks.Permissions.SystemStart) of
// a books kind that declares Debounce: each caller's arrival is judged on its own
// Start, and the run the executor's flush later starts for the subjects it held
// belongs to no caller, so it is started as the books system actor from the
// executor's own flush origin (05-tasks, owner item 35). The books system actor
// is also the one arrival that needs no Start of a caller's, as the module adding
// subjects to its own kind. It opens no other start: a person's or an API key's
// arrival keeps Start, the flush's own children are judged on Start too, and
// core's P7 refuses the flag on a kind that neither declares Debounce nor is
// started by one of the other reviewed origins.
const DebouncedStartReason = "the run the executor's debounce flush starts for the subjects the kind held, as the books system actor (no caller owns that run), and the books system actor's own arrival of subjects; a person's or an API key's arrival keeps Start"

// SetDebounce sets Debounce on c and, in the same statement, Perms.SystemStart to
// DebouncedStartReason, so a Debounce kind can not carry one without the other
// (registration refuses a Debounce kind with no SystemStart reason).
func SetDebounce(c *tasks.Common, db *tasks.Debounce) {
	c.Debounce = db
	c.Perms.SystemStart = DebouncedStartReason
}

// ScanScope is the scope HEAD's scan.trigger resolves to (books' atom table).
const ScanScope rbac.Permission = "books:scan"

// ScanStartKinds are the kinds whose Start must carry books:scan itself (F5-18
// start floor, design task-start-app-corequirement-design.md v1.5.1). Each
// declares a Schedule, so P7 row 11 forbids it a start co-requirement floor,
// and its Start, the settings.manage expansion, would otherwise let a
// settings-only holder start it on the generic route:
//
//   - the 8 on-start boot ops, whose HEAD start (v2, POST /operations/v2 and
//     /api/v3/ops) asked scan.trigger beside the definition's settings.manage,
//     so AllOf(Start, books:scan) is HEAD's gate;
//   - the 5 scheduled kinds whose settings-only arm the owner dropped
//     (ruling on items 20/24, 2026-11-28: "require both", settings and trigger
//     scans);
//   - the 2 nightly file checks (missing files, missing hashes), scheduled since
//     2026-12-30, whose HEAD start asked scan.trigger like the boot ops'.
//
// The scheduler's own start is unchanged: a scheduled kind's SystemStart
// exempts the books system actor from Start. books' TestTaskStartCoRequirements
// table names the same 15 kinds under reasonScheduledResidueBooks and
// reasonDroppedArmScheduled, and a books test holds the two lists equal.
var ScanStartKinds = []tasks.Kind{
	"books.maintenance.activity-filter-index-backfill",
	"books.maintenance.book-atpath-index-backfill",
	"books.maintenance.book-hash-index-repair",
	"books.maintenance.external-id-backfill",
	"books.maintenance.malformed-m4b-remux",
	"books.maintenance.malformed-m4b-transcode",
	"books.maintenance.movement-atom-cleanup",
	"books.maintenance.opchange-book-index-rebuild",
	"books.collections.refresh-relative-dynamic",
	"books.dedup.author-scan",
	"books.dedup.series-normalize",
	"books.dedup.series-prune",
	"books.metadata.candidate-fetch",
	"books.maintenance.backfill-file-hashes",
	"books.maintenance.mark-missing-files",
}

// withScan is r with books:scan added to its AllOf. A requirement of any other
// shape becomes the zero requirement, which registration refuses (fail closed),
// rather than a guess at how to combine it.
func withScan(r rbac.Requirement) rbac.Requirement {
	if r.Kind() != rbac.KindAllOf {
		return rbac.Requirement{}
	}
	ps := r.Permissions()
	if slices.Contains(ps, ScanScope) {
		return r
	}
	return rbac.AllOf(append(slices.Clone(ps), ScanScope)...)
}

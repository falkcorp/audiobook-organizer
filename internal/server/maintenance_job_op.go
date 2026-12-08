// file: internal/server/maintenance_job_op.go
// version: 4.0.0
// guid: 7f3a9c21-4b8e-4d56-a123-0e5f6c7d8e9f
// last-edited: 2026-12-07

package server

// HEAD's per-job maintenance op defs moved to maintenance_job_op_head_test.go
// at the tasks flip (F5-18 step 4b): core runs each job's native kind
// (internal/maintenance/jobs/kinds.go), and the run route's start reaches it
// through the registry's forward, which resolves maintenanceOpID's ID.

// maintenanceOpID returns the v2 operation ID for a maintenance job.
//
// Job IDs are kebab-case and contain no ':', the only character RegisterOp
// rejects, so the prefixed form is always a legal op ID. Verified against all 37:
// zero contain ':' and zero collide with the 144 op IDs already registered.
func maintenanceOpID(jobID string) string { return "maintenance." + jobID }

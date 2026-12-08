// file: internal/plugins/dedup/window_index_build_head_test.go
// version: 1.0.0
// guid: e042d1e8-6162-4917-a97b-ef4c5a79cadf
// last-edited: 2026-12-07

package dedup

// windowIndexBuildParams: only the mode. Omitted = preview (owner rule
// 2026-09-25): the preview counts the work and prints the size estimate.
type windowIndexBuildParams struct {
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
}

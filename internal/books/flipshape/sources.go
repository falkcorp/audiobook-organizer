// file: internal/books/flipshape/sources.go
// guid: 134aff2c-339f-4129-802a-d1ebb2bf878e

package flipshape

// The key spaces the R2 cutover drained, as M2..M6 named them. Frozen: the
// steps are gone, and a store at books' upgrade floor has run all of them.

// DrainedSecretKeys are HEAD's four secret settings rows M2 moved into core's
// secret store.
var DrainedSecretKeys = []string{
	"setting:openai_api_key",
	"setting:google_books_api_key",
	"setting:hardcover_api_token",
	"setting:basic_auth_password",
}

// IdentitySourcePrefixes are the identity families M3 imported into core.
var IdentitySourcePrefixes = []string{
	"apikey:", "idx:apikey:", "idx:invite:username:", "idx:oauth:", "idx:role:name:",
	"idx:sess:user:", "idx:user:", "invite:", "inviteallow:", "oauthid:", "role:", "sess:", "u:",
}

// IdentitySourceKeys are HEAD's bootstrap-token rows M3 retired.
var IdentitySourceKeys = []string{
	"setting:bootstrap_token_expires_at",
	"setting:bootstrap_token_hash",
}

// TasksSourcePrefixes are the operation families M4 imported into core tasks.
var TasksSourcePrefixes = []string{
	"op:batch:", "op:completion:", "op:deprev:", "op_result:", "operation:", "operationlog:",
	"opstate:", "opsummary:",
	"opv2:act:", "opv2:def:", "opv2:done:", "opv2:err:", "opv2:log:", "opv2:op:", "opv2:open:",
	"opv2:q:", "opv2:row:", "opv2:rowix:", "opv2:state:", "opv2:strike:", "opv2:wait:",
	"opv3:ckpt:", "opv3:def:", "opv3:evt:", "opv3:intent:", "opv3:item:", "opv3:ix:def:",
	"opv3:ix:done:", "opv3:ix:parent:", "opv3:ix:state:", "opv3:ledger:", "opv3:log:", "opv3:mark:",
	"opv3:meta:", "opv3:prog:", "opv3:q:", "opv3:rowmark:", "opv3:run:", "opv3:sched:", "opv3:snap:",
	"setting:scheduled_task_last_tick.",
}

// TasksSourceKeys are the scheduler and registry rows M4 imported.
var TasksSourceKeys = []string{
	"setting:library_scan_full_last_run",
	"setting:maintenance_window_last_run",
	"setting:registry.operations_paused",
	"setting:registry.scan_standdown",
}

// SideRecordPrefixes are the per-run families the side-records step
// (SideRecordsCutoverID) drains into core's run store: per-book results,
// run state and journals, and run summaries.
var SideRecordPrefixes = []string{"taskresult:", "taskstate:", "tasksummary:"}

// LogSourcePrefix is HEAD's system log M5 moved into core's journal.
const LogSourcePrefix = "syslog:"

// IntegrationsRetiredPrefixes are the AI job, import-path and provider-limit
// families M6 imported into core integrations.
var IntegrationsRetiredPrefixes = []string{
	"aijob:", "aijob_batch:", "aijob_payload:", "import_path:", "provider_daily_budget:", "provider_throttle:",
}

// M6's single-key and nested sources, and the root-scan family it wrote that
// books' root scanner keeps.
const (
	KeyImportCounter = "counter:import_path"
	PrefixDirty      = "idx:sidx:dirty:"
	PrefixRootScan   = "rootscan:"
)

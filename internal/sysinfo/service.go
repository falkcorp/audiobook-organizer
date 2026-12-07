// file: internal/sysinfo/service.go
// version: 1.7.2
// guid: h8i9j0k1-l2m3-n4o5-p6q7-r8s9t0u1v2w3
// last-edited: 2026-12-07

package sysinfo

import (
	"fmt"
	"runtime"
	"sort"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// SystemServiceStore is the narrow slice of database.Store this service uses.
// SystemServiceStore is what this package actually calls, measured by emptying the
// interface and reading the compiler's enumeration: 4 methods. It was a
// pure pass-through of database.* embeds — 45 methods, none of them declared
// here and almost none of them used.
type SystemServiceStore interface {
	GetAllImportPaths() ([]database.ImportPath, error)
	GetDashboardStats() (*database.DashboardStats, error)
	GetOperationLogs(operationID string) ([]database.OperationLog, error)
	ListOperationsV2Since(since time.Time, limit int) ([]database.OperationV2Row, error)

	// GetRecentOperations is the retired v1 reader. It is kept for
	// CollectSystemLogs alone — see the comment at that call site for why
	// repointing it to v2 would not fix anything.
	GetRecentOperations(limit int) ([]database.Operation, error)
}

// Recent operations on the dashboard: Shown is how many are listed, Window how
// many of the newest are read to find them, so a run of operations the caller
// may not read does not leave a short list.
const (
	RecentOperationsShown  = 5
	RecentOperationsWindow = 50
)

// OperationReadCheck reports whether the caller may see an operation row. The
// server passes opaccess.Reader.MayRead, which hides a Repairs operation (its
// plan params, its error text naming a target user, its actor) from a caller
// who may not run its fixer.
type OperationReadCheck func(row *database.OperationV2Row) bool

// LogReadCheck reports whether the caller may read one log entry. The server
// passes a check that refuses an entry naming other users' own data to a caller
// without users.manage (activity.NamesOthersUserLog on its message and details).
type LogReadCheck func(entry SystemLogEntry) bool

// RecentOperations is the dashboard's "Recent Operations" panel, shared by
// GET /system/status and GET /dashboard. This read the v1 `operation:` keyspace
// until 2026-09-07, and nothing has minted a v1 row since that minter was
// retired on 2026-08-23, so the panel had been frozen for two weeks, showing the
// same five pre-retirement runs with nothing to indicate the list was stale.
//
// database.ListRecentOperationsV2 returns what ListOperationsV2Since with a zero
// `since` (all history, started_at DESC NULLS LAST) returns, but reads a small
// recent window instead of decoding every operation row ever written -- which
// is what the zero-since call did on every status request (5.5-6 s on
// production, 2026-10-06). row.DefID is the wire `type` here (unlike the fixed
// constants the reconcile endpoints pass) because the panel displays the def
// name in a chip rather than keying behaviour off it.
//
// Both routes need only library.view, so what they serve is limited to what
// that role may know of an operation: a row mayRead refuses is left out (the
// first RecentOperationsShown readable of the newest RecentOperationsWindow are
// returned), and result_data is dropped for every operation -- it is a
// per-operation payload (a plan, a row-by-row apply report) and the panel shows
// a name, a status and a time; the operation's own result route serves it to
// the callers who may read it. A nil mayRead serves no operations. It never
// returns nil, and a store error serves an empty list.
func RecentOperations(store database.OperationsV2SinceLister, now time.Time, mayRead OperationReadCheck) []database.Operation {
	recent := []database.Operation{}
	if mayRead == nil {
		return recent
	}
	rows, err := database.ListRecentOperationsV2(store, RecentOperationsWindow, now)
	if err != nil {
		return recent
	}
	for i := range rows {
		if len(recent) == RecentOperationsShown {
			break
		}
		if !mayRead(&rows[i]) {
			continue
		}
		op := rows[i].AsLegacyOperation(rows[i].DefID)
		op.ResultData = nil
		recent = append(recent, *op)
	}
	return recent
}

// MergeRecent joins the panel's v2 operations with core's runs (under the tasks
// flip every new run is core's, which the v2 window never holds): newest first,
// at most RecentOperationsShown, result_data dropped as for the v2 rows. The
// caller passes only core runs the asker may view.
func MergeRecent(v2, core []database.Operation) []database.Operation {
	out := make([]database.Operation, 0, len(v2)+len(core))
	out = append(out, v2...)
	for _, op := range core {
		op.ResultData = nil
		out = append(out, op)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if len(out) > RecentOperationsShown {
		out = out[:RecentOperationsShown]
	}
	return out
}

// LibrarySizesFn computes library and import-path disk usage.
type LibrarySizesFn func(rootDir string, importFolders []database.ImportPath) (librarySize, importSize int64)

type SystemService struct {
	db         SystemServiceStore
	version    string
	libSizesFn LibrarySizesFn
	startTime  time.Time
}

// NewSystemService constructs a SystemService.
// version is the application version string (e.g. "1.2.3" or "dev").
// libSizesFn is called to compute library/import disk sizes; if nil a no-op
// implementation is used (both sizes returned as 0).
func NewSystemService(db SystemServiceStore, version string, libSizesFn LibrarySizesFn) *SystemService {
	if libSizesFn == nil {
		libSizesFn = func(_ string, _ []database.ImportPath) (int64, int64) { return 0, 0 }
	}
	return &SystemService{
		db:         db,
		version:    version,
		libSizesFn: libSizesFn,
		startTime:  time.Now(),
	}
}

type SystemStatus struct {
	Status              string               `json:"status"`
	Version             string               `json:"version"`
	LibraryBookCount    int                  `json:"library_book_count"`
	ImportBookCount     int                  `json:"import_book_count"`
	TotalBookCount      int                  `json:"total_book_count"`
	TotalFileCount      int                  `json:"total_file_count"`
	AuthorCount         int                  `json:"author_count"`
	SeriesCount         int                  `json:"series_count"`
	LibrarySizeBytes    int64                `json:"library_size_bytes"`
	ImportSizeBytes     int64                `json:"import_size_bytes"`
	TotalSizeBytes      int64                `json:"total_size_bytes"`
	RootDirectory       string               `json:"root_directory"`
	Library             SystemLibraryStatus  `json:"library"`
	ImportPaths         SystemImportStatus   `json:"import_paths"`
	Memory              SystemMemoryStatus   `json:"memory"`
	Runtime             SystemRuntimeStatus  `json:"runtime"`
	Operations          SystemOperationsInfo `json:"operations"`
	PluginHealth        map[string]string    `json:"plugin_health,omitempty"`
	AppUptimeSeconds    float64              `json:"app_uptime_seconds"`
	SystemUptimeSeconds float64              `json:"system_uptime_seconds"`
	BrokenFileCount     *int                 `json:"broken_file_count,omitempty"`
}

type SystemLibraryStatus struct {
	BookCount   int    `json:"book_count"`
	FolderCount int    `json:"folder_count"`
	TotalSize   int64  `json:"total_size"`
	Path        string `json:"path"`
}

type SystemImportStatus struct {
	BookCount   int   `json:"book_count"`
	FolderCount int   `json:"folder_count"`
	TotalSize   int64 `json:"total_size"`
}

type SystemMemoryStatus struct {
	AllocBytes      uint64 `json:"alloc_bytes"`
	TotalAllocBytes uint64 `json:"total_alloc_bytes"`
	SysBytes        uint64 `json:"sys_bytes"`
	NumGC           uint32 `json:"num_gc"`
	HeapAlloc       uint64 `json:"heap_alloc"`
	HeapSys         uint64 `json:"heap_sys"`
	SystemTotal     uint64 `json:"system_total"`
}

type SystemRuntimeStatus struct {
	GoVersion    string `json:"go_version"`
	NumGoroutine int    `json:"num_goroutine"`
	NumCPU       int    `json:"num_cpu"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
}

type SystemOperationsInfo struct {
	Recent []database.Operation `json:"recent"`
}

type SystemLogEntry struct {
	OperationID string    `json:"operation_id"`
	Timestamp   time.Time `json:"timestamp"`
	Level       string    `json:"level"`
	Message     string    `json:"message"`
	Details     *string   `json:"details,omitempty"`
}

// CollectSystemStatus gathers system status information. mayRead decides which
// recent operations the caller may see (see OperationReadCheck): nil serves
// none, so a caller that forgets to say who is asking gets an empty panel, not
// every operation.
func (ss *SystemService) CollectSystemStatus(mayRead OperationReadCheck) (*SystemStatus, error) {
	if ss.db == nil {
		return nil, fmt.Errorf("database not initialized")
	}

	importFolders, err := ss.db.GetAllImportPaths()
	if err != nil {
		importFolders = []database.ImportPath{}
	}

	rootDir := config.AppConfig.RootDir

	// One cached call covers books, files, authors, series, and size splits.
	dbStats, _ := ss.db.GetDashboardStats()
	if dbStats == nil {
		dbStats = &database.LibraryStats{}
	}

	// The dashboard's "Recent Operations" panel; see RecentOperations for what
	// it reads, why it reads a window, and what it leaves out.
	recentOps := RecentOperations(ss.db, time.Now(), mayRead)

	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)

	// Use the DB-aggregated sizes from LibraryStats (computed in memdb at
	// ComputeLibraryStats time, free as part of the cache). The previous
	// filesystem-walk path took ~28s on cold cache for a 50K-book library
	// and gated the first /system/status request after restart on it.
	// Sonarr/Radarr work the same way: trust DB sizes after the initial
	// scan populates them, refresh on book mutation, never re-walk on read.
	librarySize := dbStats.OrganizedSize
	importSize := dbStats.UnorganizedSize
	totalSize := librarySize + importSize
	_ = importFolders // libSizesFn dependency now unused; kept on the type for backwards compat (tests, callers)
	_ = ss.libSizesFn

	brokenFiles := dbStats.BrokenFiles
	status := &SystemStatus{
		Status:           "running",
		Version:          ss.version,
		LibraryBookCount: dbStats.OrganizedBooks,
		ImportBookCount:  dbStats.UnorganizedBooks,
		TotalBookCount:   dbStats.TotalBooks,
		TotalFileCount:   dbStats.TotalFiles,
		AuthorCount:      dbStats.TotalAuthors,
		SeriesCount:      dbStats.TotalSeries,
		BrokenFileCount:  &brokenFiles,
		LibrarySizeBytes: librarySize,
		ImportSizeBytes:  importSize,
		TotalSizeBytes:   totalSize,
		RootDirectory:    rootDir,
		Library: SystemLibraryStatus{
			BookCount:   dbStats.OrganizedBooks,
			FolderCount: 1,
			TotalSize:   librarySize,
			Path:        rootDir,
		},
		ImportPaths: SystemImportStatus{
			BookCount:   dbStats.UnorganizedBooks,
			FolderCount: len(importFolders),
			TotalSize:   importSize,
		},
		Memory: SystemMemoryStatus{
			AllocBytes:      memStats.Alloc,
			TotalAllocBytes: memStats.TotalAlloc,
			SysBytes:        memStats.Sys,
			NumGC:           memStats.NumGC,
			HeapAlloc:       memStats.HeapAlloc,
			HeapSys:         memStats.HeapSys,
			SystemTotal:     GetTotalMemory(),
		},
		Runtime: SystemRuntimeStatus{
			GoVersion:    runtime.Version(),
			NumGoroutine: runtime.NumGoroutine(),
			NumCPU:       runtime.NumCPU(),
			OS:           runtime.GOOS,
			Arch:         runtime.GOARCH,
		},
		Operations: SystemOperationsInfo{
			Recent: recentOps,
		},
		AppUptimeSeconds:    time.Since(ss.startTime).Seconds(),
		SystemUptimeSeconds: GetSystemUptimeSeconds(),
	}

	return status, nil
}

// FilterLogsBySearch filters logs by search term (case-insensitive)
func (ss *SystemService) FilterLogsBySearch(logs []database.OperationLog, searchTerm string) []database.OperationLog {
	if searchTerm == "" {
		return logs
	}

	searchLower := strings.ToLower(searchTerm)
	filtered := make([]database.OperationLog, 0)

	for _, log := range logs {
		if strings.Contains(strings.ToLower(log.Message), searchLower) {
			filtered = append(filtered, log)
		}
	}

	return filtered
}

// SortLogsByTimestamp sorts logs by timestamp (descending)
func (ss *SystemService) SortLogsByTimestamp(logs []database.OperationLog) []database.OperationLog {
	sorted := make([]database.OperationLog, len(logs))
	copy(sorted, logs)

	// Bubble sort for small sets
	for i := range sorted {
		for j := 0; j < len(sorted)-1-i; j++ {
			if sorted[j].CreatedAt.Before(sorted[j+1].CreatedAt) {
				sorted[j], sorted[j+1] = sorted[j+1], sorted[j]
			}
		}
	}

	return sorted
}

// PaginateLogs returns a subset of logs for the given page
func (ss *SystemService) PaginateLogs(logs []database.OperationLog, page, pageSize int) []database.OperationLog {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}

	start := (page - 1) * pageSize
	if start >= len(logs) {
		return []database.OperationLog{}
	}

	end := min(start+pageSize, len(logs))

	return logs[start:end]
}

// GetFormattedUptime returns uptime as a formatted string
func (ss *SystemService) GetFormattedUptime(startTime time.Time) string {
	return time.Since(startTime).String()
}

// CollectSystemLogs gathers logs for recent operations with filtering and
// pagination. mayRead decides which entries the caller may read: it is applied
// before the entries are counted and sliced, so total and the page agree with
// what the caller sees. A nil mayRead serves none, so a caller that forgets to
// say who is asking gets an empty list, not every line.
func (ss *SystemService) CollectSystemLogs(level, search string, limit, offset int, mayRead LogReadCheck) ([]SystemLogEntry, int, error) {
	if ss.db == nil {
		return nil, 0, fmt.Errorf("database not initialized")
	}

	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}

	// ⚠️ DELIBERATELY STILL ON THE v1 READER. Repointing this to v2 would look
	// like a fix and change nothing, so it is left alone until the real fix.
	//
	// This walks operation ids only to call GetOperationLogs(op.ID), which reads
	// the `operationlog:` keyspace. That keyspace has no writer: AddOperationLog
	// was called only from logger.OperationLogger, which was only constructed by
	// logger.ForOperation, and ForOperation had zero production callers (the
	// logger package deleted both on 2026-10-18). Ops log through the activity
	// store instead (see the note at server/batch_save_op.go:99, which spells
	// out that the two are different keyspaces). Verified against production
	// 2026-09-07: GET /system/logs returns {"logs":null,"total":0}.
	//
	// So the System Logs page is already empty, and it is empty for a reason
	// that has nothing to do with which keyspace supplies the ids. Feeding it
	// fresh v2 ids would return logs for none of them either. The real fix is
	// to source this endpoint from the activity store; filed separately.
	operations, err := ss.db.GetRecentOperations(50)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to fetch operations")
	}

	var allLogs []SystemLogEntry
	searchLower := strings.ToLower(search)

	for _, op := range operations {
		logs, err := ss.db.GetOperationLogs(op.ID)
		if err != nil {
			continue
		}

		for _, logEntry := range logs {
			if level != "" && logEntry.Level != level {
				continue
			}

			if searchLower != "" {
				found := strings.Contains(strings.ToLower(logEntry.Message), searchLower)
				if !found && logEntry.Details != nil {
					found = strings.Contains(strings.ToLower(*logEntry.Details), searchLower)
				}
				if !found {
					continue
				}
			}

			entry := SystemLogEntry{
				OperationID: op.ID,
				Timestamp:   logEntry.CreatedAt,
				Level:       logEntry.Level,
				Message:     logEntry.Message,
				Details:     logEntry.Details,
			}
			if mayRead == nil || !mayRead(entry) {
				continue
			}
			allLogs = append(allLogs, entry)
		}
	}

	// Newest first. This runs over the FULL collected set before the
	// offset/limit slice below, so it sorts the whole collected population
	// rather than one page. That population is bounded -- GetRecentOperations
	// caps it at 50 operations above -- but each operation contributes all of
	// its log entries, so the set being sorted is much larger than 50 and is not
	// bounded by the caller's page size.
	sort.SliceStable(allLogs, func(a, b int) bool {
		return allLogs[a].Timestamp.After(allLogs[b].Timestamp)
	})

	total := len(allLogs)
	start := offset
	end := offset + limit
	if start > total {
		start = total
	}
	if end > total {
		end = total
	}

	return allLogs[start:end], total, nil
}

// file: internal/sysinfo/service.go
// guid: h8i9j0k1-l2m3-n4o5-p6q7-r8s9t0u1v2w3

package sysinfo

import (
	"fmt"
	"runtime"
	"sort"
	"strings"
	"time"

	"context"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
)

// SystemServiceStore is the narrow slice of database.Store this service uses.
// SystemServiceStore is what this package actually calls, measured by emptying the
// interface and reading the compiler's enumeration: 4 methods. It was a
// pure pass-through of database.* embeds — 45 methods, none of them declared
// here and almost none of them used.
type SystemServiceStore interface {
	GetDashboardStats() (*database.DashboardStats, error)
}

// RecentOperationsShown is how many operations the dashboard lists.
const RecentOperationsShown = 5

// RecentOperations is the dashboard's "Recent Operations" panel, shared by
// GET /system/status and GET /dashboard: runs newest first, at most
// RecentOperationsShown. The caller passes only runs the asker may view. Both
// routes need only library.view, so result_data is dropped: it is a
// per-operation payload the run's own result route serves to the callers who
// may read it. It never returns nil.
func RecentOperations(runs []database.Operation) []database.Operation {
	out := make([]database.Operation, 0, len(runs))
	for _, op := range runs {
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
type LibrarySizesFn func(rootDir string, importFolders []roots.ImportRoot) (librarySize, importSize int64)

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
		libSizesFn = func(_ string, _ []roots.ImportRoot) (int64, int64) { return 0, 0 }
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

// CollectSystemStatus gathers system status information. Operations.Recent is
// empty: the route fills it with what its caller may view (RecentOperations).
func (ss *SystemService) CollectSystemStatus() (*SystemStatus, error) {
	if ss.db == nil {
		return nil, fmt.Errorf("database not initialized")
	}

	importFolders, err := roots.Installed().List(context.Background())
	if err != nil {
		importFolders = []roots.ImportRoot{}
	}

	rootDir := libroot.Dir()

	// One cached call covers books, files, authors, series, and size splits.
	dbStats, _ := ss.db.GetDashboardStats()
	if dbStats == nil {
		dbStats = &database.LibraryStats{}
	}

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
			Recent: []database.Operation{},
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

// file: internal/server/wire_system_routes.go
// version: 1.8.0
// guid: a7b8c9d0-e1f2-3456-abcd-789012345678
// last-edited: 2026-12-07

package server

import (
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	system "github.com/falkcorp/audiobook-organizer/internal/server/handlers/system"
	"github.com/gin-gonic/gin"
	"net/http"
)

// wireSystemRoutes registers the system domain routes on the protected group.
// Handler instantiation stays in wireHandlers.
func (s *Server) wireSystemRoutes(
	protected *gin.RouterGroup,
	systemH *system.Handler,
) {
	// System domain (migrated from server_lifecycle.go). Paths + permission
	// guards copied verbatim. The public /health (x3) and /api/events routes stay
	// in setupRoutes — they are registered on s.router BEFORE the /api/* redirect
	// middleware, so re-registering them here would change their middleware
	// ordering; they delegate to systemH via closures instead.
	protected.GET("/policy/tags", s.perm(auth.PermLibraryView), systemH.HandlePolicyTags)
	protected.GET("/system/status", s.perm(auth.PermSettingsManage), systemH.GetSystemStatus)
	protected.GET("/system/announcements", s.perm(auth.PermSettingsManage), systemH.GetSystemAnnouncements)
	protected.GET("/system/storage", s.perm(auth.PermSettingsManage), systemH.GetSystemStorage)
	// Under the tasks flip GET /api/core/v1/system/logs (the core log journal)
	// replaces it (routesDeletedAtTheTasksFlip).
	if !s.deletedAtTheFlip(http.MethodGet, "/api/v1/system/logs") {
		protected.GET("/system/logs", s.perm(auth.PermSettingsManage), systemH.GetSystemLogs)
	}
	protected.GET("/system/activity-log", s.perm(auth.PermSettingsManage), systemH.GetSystemActivityLog)
	// POST /system/reset and /system/factory-reset are gone: the reset runs only
	// offline, through `audiobook-organizer storage reset`, with the service stopped.
	protected.GET("/config", s.perm(auth.PermSettingsManage), systemH.GetConfig)
	protected.PUT("/config", s.perm(auth.PermSettingsManage), systemH.UpdateConfig)
	// Setup-wizard OpenAI key check (SEC-9). Registered next to /config because
	// that is the sibling endpoint the same wizard step already calls to SAVE
	// the key -- so the wizard is necessarily past auth by the time it can reach
	// this, and PermSettingsManage cannot break the flow. There is no
	// per-endpoint rate limiter on the siblings; the whole /api/v1 group runs
	// behind the IP rate limiter wired in server_lifecycle.go.
	protected.POST("/setup/validate-openai-key", s.perm(auth.PermSettingsManage), handlers.ValidateOpenAIKey)
	protected.GET("/dashboard", s.perm(auth.PermLibraryView), systemH.GetDashboard)
	protected.POST("/backup/create", s.perm(auth.PermSettingsManage), systemH.CreateBackup)
	protected.GET("/backup/list", s.perm(auth.PermSettingsManage), systemH.ListBackups)
	// s.credRoute: a restore replaces every user, password hash and session
	// with the backup's, so it is a credential change; and the restored
	// settings can predate owner_email, so it is owner-only while an owner
	// is set (ownerGateWhenOwnerSet; plan D15).
	s.ownerCredRoute(protected, http.MethodPost, "/backup/restore", s.perm(auth.PermSettingsManage), systemH.RestoreBackup)
	protected.DELETE("/backup/:filename", s.perm(auth.PermSettingsManage), systemH.DeleteBackup)
	protected.GET("/library/quick-queries", s.perm(auth.PermLibraryView), systemH.GetQuickQueries)
	protected.GET("/maintenance/transcribe-stats", s.perm(auth.PermLibraryView), systemH.GetTranscribeStats)
	protected.GET("/maintenance/file-intro-stats", s.perm(auth.PermLibraryView), systemH.GetFileIntroStats)
	protected.GET("/blocked-hashes", s.perm(auth.PermLibraryView), systemH.ListBlockedHashes)
	protected.POST("/blocked-hashes", s.perm(auth.PermLibraryEditMetadata), systemH.AddBlockedHash)
	protected.DELETE("/blocked-hashes/:hash", s.perm(auth.PermLibraryDelete), systemH.RemoveBlockedHash)
	protected.GET("/preferences/:key", s.perm(auth.PermLibraryView), systemH.GetUserPreference)
	protected.PUT("/preferences/:key", s.perm(auth.PermLibraryEditMetadata), systemH.SetUserPreference)
	protected.DELETE("/preferences/:key", s.perm(auth.PermLibraryDelete), systemH.DeleteUserPreference)
}

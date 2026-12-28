// file: internal/server/handlers/maintenance_window.go
// guid: c8cffbf7-1356-4211-ad0e-28307563161b

package handlers

import (
	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
)

// UpdateMaintenanceWindowConfig persists maintenance window schedule settings.
// Implements PUT /maintenance-window/config.
func UpdateMaintenanceWindowConfig(c *gin.Context) {
	var req MaintenanceWindowConfigReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	if req.WindowStart < 0 || req.WindowStart > 23 || req.WindowEnd < 0 || req.WindowEnd > 23 {
		httputil.RespondWithBadRequest(c, "window_start and window_end must be 0-23")
		return
	}
	if err := config.MutateChecked(func(c *config.Config) {
		c.Maintenance.Enabled = req.Enabled
		c.Maintenance.WindowStart = req.WindowStart
		c.Maintenance.WindowEnd = req.WindowEnd
	}); err != nil {
		httputil.InternalError(c, "failed to save maintenance window config", err)
		return
	}
	httputil.RespondWithOK(c, gin.H{"ok": true})
}

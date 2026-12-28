// file: internal/server/handlers/operations.go
// guid: e5f6a7b8-c9d0-1234-efab-234567890123

package handlers

// MaintenanceWindowConfigReq is the JSON body for the maintenance window config endpoint.
type MaintenanceWindowConfigReq struct {
	Enabled     bool `json:"enabled"`
	WindowStart int  `json:"window_start"`
	WindowEnd   int  `json:"window_end"`
}

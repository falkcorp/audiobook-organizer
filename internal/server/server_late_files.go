// file: internal/server/server_late_files.go
// guid: 50596e95-d639-4e2b-8629-5e86bdb7d332

package server

import (
	"context"
	"errors"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
)

// *Server implements maintenance.LateFileAdder over the organize service that
// the post-scan pass uses.

var errNoOrganizeService = errors.New("organize service is not wired")

// PlanLateFiles implements maintenance.LateFileAdder.
func (s *Server) PlanLateFiles(ctx context.Context, sourceID string) (*organizer.LateFiles, error) {
	if s.organizeService == nil {
		return nil, errNoOrganizeService
	}
	return s.organizeService.PlanLateFiles(ctx, sourceID)
}

// AddLateFiles implements maintenance.LateFileAdder.
func (s *Server) AddLateFiles(ctx context.Context, sourceID string) (int, error) {
	if s.organizeService == nil {
		return 0, errNoOrganizeService
	}
	return s.organizeService.AddLateFiles(ctx, sourceID, logger.New("server.late-files"))
}

// file: internal/server/metadata_candidate_op_log_head_test.go
// guid: 3b8610fc-13e9-4e8a-8cb8-0fb609393766

package server

import (
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"
)

// logCandidateOutcome writes one book's outcome line to the op log.
func logCandidateOutcome(reporter taskkit.Reporter, r CandidateResult) {
	logCandidateOutcomeVia(func(level slog.Level, msg string, attrs ...slog.Attr) {
		_ = reporter.Log(level, msg, attrs...)
	}, r)
}

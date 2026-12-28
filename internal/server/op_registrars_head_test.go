// file: internal/server/op_registrars_head_test.go
// guid: 590542dd-f534-468e-a06f-fcdf08334ab7

package server

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/stretchr/testify/require"
)

// opRegistrar adds run shells (headops) of a server's jobs to a set.
type opRegistrar func(s *Server, reg *headops.Registry) error

// opRegistrars is every shell registrar of this package's test files
// (head_op_registrars_test.go, maintenance_plugin_head_test.go,
// maintenance_job_op_head_test.go).
var opRegistrars []opRegistrar

// addOpRegistrar appends a registration function to the global slice.
func addOpRegistrar(fn opRegistrar) {
	opRegistrars = append(opRegistrars, fn)
}

// headShells is every run shell of srv.
func headShells(t *testing.T, srv *Server) *headops.Registry {
	t.Helper()
	reg := headops.New()
	for _, register := range opRegistrars {
		require.NoError(t, register(srv, reg))
	}
	return reg
}

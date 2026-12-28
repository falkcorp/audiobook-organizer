// file: internal/server/enqueue_op_helper_test.go
// guid: 2f4b2ad8-d3b8-4201-9913-a573dc9cc4a9

package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// enqueueOpJSON starts a registered op with params given as JSON, the way a
// caller's request body reaches it, and returns the operation id.
func enqueueOpJSON(t *testing.T, srv *Server, defID, params string) string {
	t.Helper()
	require.NotNil(t, srv.opRegistry)
	id, err := srv.opRegistry.EnqueueOp(context.Background(), defID, json.RawMessage(params))
	require.NoError(t, err)
	require.NotEmpty(t, id)
	return id
}

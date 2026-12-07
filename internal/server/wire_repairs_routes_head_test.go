// file: internal/server/wire_repairs_routes_head_test.go
// version: 1.0.0
// guid: ecbf9fd8-3e4a-41e8-811f-610713212832
// last-edited: 2026-12-07

package server

import (
	"context"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// opActorHolds is a snapshot of what the account that queued operation opID
// may do, for a job that runs after its request is gone: the permissions
// opActorPermissions resolves, read once, from the actor stamped on the op row,
// never from the job's params (params can be set by any caller of the generic
// start routes, the stamped actor cannot). It fails closed: an op with no actor
// (started through a route that does not stamp one), an actor that no longer
// exists, holds no role or is disabled, or a store failure, holds nothing, so
// every Repairs op and every user-data result is refused. Auth disabled, and a
// first run with no users yet, hold everything, as permHolds does.
//
// Under core identity neither bypass applies. There is no first run (HEAD's
// read books' user count, which M3 drains, so it held on every migrated
// install), and books' EnableAuth is not core's mode. The actor is resolved
// through core (opActorPermissionsCore), and a job it cannot be resolved for
// (no actor: with core's auth off a request binds no user; or an actor that
// does not stand) is an error, so the job fails visibly instead of finishing
// with an empty result. Off core identity the error is always nil.
func (s *Server) opActorHolds(ctx context.Context, opID string) (func(auth.Permission) bool, error) {
	store := s.storeForWiring()
	if s.identity == nil {
		all := func(auth.Permission) bool { return true }
		if !config.Snapshot().EnableAuth {
			return all, nil
		}
		if n, err := store.CountUsers(); err == nil && n == 0 {
			return all, nil
		}
		row, err := store.GetOperationV2(opID)
		if err != nil {
			row = nil
		}
		held := s.opActorPermissions(ctx, row)
		return func(p auth.Permission) bool { return held[p] }, nil
	}
	row, err := store.GetOperationV2(opID)
	if err != nil {
		return nil, fmt.Errorf("read operation %s: %w", opID, err)
	}
	held, err := s.opActorPermissionsCore(ctx, row)
	if err != nil {
		return nil, err
	}
	return func(p auth.Permission) bool { return held[p] }, nil
}

// file: internal/operations/registry/bubble_test.go
// guid: 4f1d40f5-a1c9-432e-adb0-5a05476b49b4

package registry_test

import (
	"context"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// shutdownInBubble stops a registry started inside a synctest bubble. The bubble
// cannot return while the dispatcher, watchdog or a worker is still alive, so
// every bubbled test that calls Start registers this with t.Cleanup. The minute
// is fake time; a second Shutdown of an already drained registry is a no-op.
func shutdownInBubble(r *registry.Registry) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = r.Shutdown(ctx)
}

// file: internal/books/cutover/m3/unbound_test.go
// version: 1.0.0
// guid: 77ca48e3-8216-4869-9b9b-940d27daedf4
// last-edited: 2026-11-28

package m3

import (
	"context"
	"errors"
	"testing"
)

// TestUnboundLegacy_IsATypedErrorNotAPanic: with Config.Legacy handing out no
// reader (an opener that did not bind the importers' Legacy), every read of the
// legacy range returns ErrLegacyUnbound, and DeleteBlocker refuses before it
// stages anything (the batch is nil here, so a staged row would panic too).
// Before the guard each of these dereferenced a nil Reader.
func TestUnboundLegacy_IsATypedErrorNotAPanic(t *testing.T) {
	m := testMigration(t) // Legacy returns nil
	ctx := context.Background()
	for _, key := range []string{"u:01M7BATGIRL0000000000000Q", "apikey:01M7ORACLE00000000000000Q", "oauthid:01M7NIGHTWING00000000000Q"} {
		if _, err := m.DeleteBlocker(ctx, nil, []byte(key)); !errors.Is(err, ErrLegacyUnbound) {
			t.Errorf("DeleteBlocker(%s) = %v, want ErrLegacyUnbound", key, err)
		}
	}
	if _, err := m.scan(ctx, prefixUser); !errors.Is(err, ErrLegacyUnbound) {
		t.Errorf("scan = %v, want ErrLegacyUnbound", err)
	}
	if _, err := m.get(ctx, prefixUser+"01M7BATGIRL0000000000000Q"); !errors.Is(err, ErrLegacyUnbound) {
		t.Errorf("get = %v, want ErrLegacyUnbound", err)
	}
	if _, err := scanRows(ctx, nil, prefixUser); !errors.Is(err, ErrLegacyUnbound) {
		t.Errorf("scanRows(nil reader) = %v, want ErrLegacyUnbound", err)
	}
}

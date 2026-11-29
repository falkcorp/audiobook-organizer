// file: cmd/offline_cutover_blockers_delete_test.go
// version: 1.0.0
// guid: 07825557-241c-4152-93fa-fd6e34415657
// last-edited: 2026-11-28

package cmd

import (
	"encoding/hex"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// TestCutoverBlockers_OnAPreFlipServedStore_DeleteThroughTheRealOpen: the
// owner's deploy-day delete, through the real cobra wrapper with books' real
// offline options, on a store the pre-flip release served. M3's DeleteBlocker
// reads the rows that go with the one it deletes through Importers.Legacy, and
// the real open (kernel.OpenCutoverBlockers, which core/app calls with no Bind)
// did not bind it: every real delete dereferenced a nil reader. A user row and
// an API-key row that do not decode are each deleted here; the list afterwards
// is clean, both rows are gone, each delete left its record, and nothing
// identity-shaped was written.
func TestCutoverBlockers_OnAPreFlipServedStore_DeleteThroughTheRealOpen(t *testing.T) {
	const (
		userID = "01M7PENGVIN00000000000000Q"
		keyID  = "01M7RIDDLER00000000000000Q"
	)
	_, dbPath := preFlipStore(t)
	s, err := database.OpenStandalone(dbPath, database.StandaloneOptions{})
	if err != nil {
		t.Fatalf("open the HEAD store: %v", err)
	}
	for key, id := range map[string]string{"u:" + userID: userID, "apikey:" + keyID: keyID} {
		if err := s.SetRaw(key, []byte(`{"id": "`+id+`", "user_id": `)); err != nil {
			t.Fatalf("plant the corrupt row %s: %v", key, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	before := rawKeys(t, dbPath)

	userHex, keyHex := hex.EncodeToString([]byte("u:"+userID)), hex.EncodeToString([]byte("apikey:"+keyID))
	out, err := offlineRun(t, dbPath, "storage", "cutover-blockers", "list")
	if err != nil {
		t.Fatalf("cutover-blockers list = %v\n%s", err, out)
	}
	for _, h := range []string{userHex, keyHex} {
		if !strings.Contains(out, "keyhex="+h) {
			t.Fatalf("list does not name keyhex=%s:\n%s", h, out)
		}
	}
	for _, h := range []string{userHex, keyHex} {
		if out, err := offlineRun(t, dbPath, "storage", "cutover-blockers", "delete", "hex:"+h, "--confirm"); err != nil {
			t.Fatalf("cutover-blockers delete hex:%s = %v\n%s", h, err, out)
		}
	}
	if out, err := offlineRun(t, dbPath, "storage", "cutover-blockers", "list"); err != nil || !strings.Contains(out, "No blocking rows") {
		t.Fatalf("after the deletes, list = %v\n%s", err, out)
	}

	after := rawKeys(t, dbPath)
	for _, k := range []string{"u:" + userID, "apikey:" + keyID} {
		if _, ok := after[k]; ok {
			t.Errorf("the deleted row %s is still in the store", k)
		}
	}
	added := newKeys(before, after)
	records := 0
	for _, k := range added {
		if strings.HasPrefix(k, "c/storage/cutover/") {
			records++
		}
	}
	if records < 2 {
		t.Errorf("want a cutover-blocker record for each of the 2 deletes under c/storage/cutover/, found %d among %v", records, added)
	}
	if bad := identityShaped(added); len(bad) != 0 {
		t.Errorf("the deletes wrote into the identity owners' keyspaces on a pre-flip store: %v", bad)
	}
}

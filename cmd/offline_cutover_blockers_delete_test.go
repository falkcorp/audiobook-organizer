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
	// Core storage joins key parts with NUL 0x01: c/storage/cutover, blockers,
	// <step>, <record id>. Each delete also writes one core.audit record.
	const blockerRecord = "c/storage/cutover\x00\x01blockers\x00\x01books.identity-cutover\x00\x01"
	records, audits := 0, 0
	for _, k := range added {
		switch {
		case strings.HasPrefix(k, blockerRecord):
			records++
		case strings.HasPrefix(k, "c/audit/rec"):
			audits++
		}
	}
	if records != 2 || audits != 2 {
		t.Errorf("want one cutover-blocker record and one audit record for each of the 2 deletes, found %d and %d among %q", records, audits, added)
	}
	if bad := identityShaped(added); len(bad) != 0 {
		t.Errorf("the deletes wrote into the identity owners' keyspaces on a pre-flip store: %v", bad)
	}
}

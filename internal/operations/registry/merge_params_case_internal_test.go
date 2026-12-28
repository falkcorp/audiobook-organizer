// file: internal/operations/registry/merge_params_case_internal_test.go
// guid: 0efd597d-59d9-4509-9a93-bd9796f1efc5

package registry

import (
	"encoding/json"
	"strings"
	"testing"
)

// A checkpoint's keys replace the params' however the two spell them, so a
// base key spelled in another case cannot sit beside the overlay's and turn
// the merged object into a pair that decodes by sort order.
func TestMergeJSONParams_OverlayReplacesACaseVariantBaseKey(t *testing.T) {
	merged, err := mergeJSONParams([]byte(`{"RENAME":false,"book_ids":["b1","b2"]}`), []byte(`{"rename":true,"book_ids":["b2"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(merged), "RENAME") {
		t.Fatalf("the base key survived beside the overlay's: %s", merged)
	}
	var got struct {
		Rename  *bool    `json:"rename"`
		BookIDs []string `json:"book_ids"`
	}
	if err := json.Unmarshal(merged, &got); err != nil {
		t.Fatal(err)
	}
	if got.Rename == nil || !*got.Rename || len(got.BookIDs) != 1 || got.BookIDs[0] != "b2" {
		t.Errorf("merged = %s", merged)
	}
}

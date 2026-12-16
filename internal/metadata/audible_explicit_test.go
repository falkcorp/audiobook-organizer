// file: internal/metadata/audible_explicit_test.go
// guid: 0b7e6a52-31d4-4f8c-9a6e-5d2c8b17f4e9

package metadata

import (
	"encoding/json"
	"testing"
)

// Audible's is_adult_product becomes BookMetadata.Explicit, tri-state: a
// product that does not report it must stay nil (unknown), never false.
func TestAudibleProductExplicit(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want *bool
	}{
		{"adult", `{"asin":"B1","title":"T","is_adult_product":true}`, new(true)},
		{"not adult", `{"asin":"B1","title":"T","is_adult_product":false}`, new(false)},
		{"not reported", `{"asin":"B1","title":"T"}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p audibleProduct
			if err := json.Unmarshal([]byte(tc.raw), &p); err != nil {
				t.Fatal(err)
			}
			got := (&AudibleClient{}).productToMetadata(&p).Explicit
			switch {
			case tc.want == nil && got != nil:
				t.Fatalf("Explicit = %v, want nil (not reported)", *got)
			case tc.want != nil && (got == nil || *got != *tc.want):
				t.Fatalf("Explicit = %v, want %v", got, *tc.want)
			}
		})
	}
}

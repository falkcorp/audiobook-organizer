// file: internal/metadata/audible_other_stores_test.go
// guid: b207d196-eff5-4651-90a4-b1e0a041a867

package metadata

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLookupIdentityInOtherStores(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		title := ""
		if strings.HasPrefix(r.URL.Path, "/ca/") {
			title = `,"title":"Eminence"`
		}
		_, _ = w.Write([]byte(`{"product":{"asin":"B0BKMSB254"` + title + `}}`))
	}))
	defer srv.Close()
	c := &AudibleClient{httpClient: srv.Client(), baseURL: srv.URL, otherStores: []string{srv.URL + "/uk", srv.URL + "/ca", srv.URL + "/au"}}
	id, err := c.LookupIdentityInOtherStores(t.Context(), "B0BKMSB254")
	require.NoError(t, err)
	require.Equal(t, "Eminence", id.Title)
	require.Equal(t, []string{"/uk/catalog/products/B0BKMSB254", "/ca/catalog/products/B0BKMSB254"}, asked, "it stops at the first store that has it")

	// A mirror has no other stores to ask.
	asked = nil
	id, err = NewAudibleClientFrom(srv.Client(), srv.URL).LookupIdentityInOtherStores(t.Context(), "B0BKMSB254")
	require.NoError(t, err)
	require.Nil(t, id)
	require.Empty(t, asked)
}

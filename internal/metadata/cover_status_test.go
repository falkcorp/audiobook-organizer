// file: internal/metadata/cover_status_test.go
// guid: ab2cd0a7-6715-4bb0-a6ce-075ae770dac8

package metadata

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// Both cover downloads report a non-200 as a typed status error naming the
// host only, and tell a dead link from a failing host.
func TestCoverDownloads_NonOKStatus(t *testing.T) {
	for _, status := range []int{404, 410, 429, 503} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "<html>page</html>", status)
		}))
		defer srv.Close()
		url := srv.URL + "/secret-path.jpg?token=abc"

		_, fetchErr := fetchCoverImageWithClient(context.Background(), testClient(), url)
		_, replaceErr := replaceCoverArtWithClient(testClient(), url, t.TempDir(), "b1")
		for _, err := range []error{fetchErr, replaceErr} {
			se, ok := errors.AsType[*ProviderStatusError](err)
			require.True(t, ok, "status %d: %v", status, err)
			require.Equal(t, status, se.Status)
			require.NotContains(t, err.Error(), "secret-path")
			require.NotContains(t, err.Error(), "html")
			require.Equal(t, status == 404 || status == 410, errors.Is(err, ErrCoverNotFound), "status %d", status)
		}
	}
}

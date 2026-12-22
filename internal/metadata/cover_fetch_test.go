// file: internal/metadata/cover_fetch_test.go
// guid: 199840ac-d36c-46d6-a91f-eaccc28c5b44

package metadata

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func coverServer(t *testing.T, contentType string, body []byte) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/c.jpg"
}

func jpegOf(t *testing.T, side int) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, side, side)), nil))
	return buf.Bytes()
}

func TestFetchCoverImage_ReturnsTheImage(t *testing.T) {
	data := jpegOf(t, 500)
	img, err := fetchCoverImageWithClient(context.Background(), testClient(), coverServer(t, "image/jpeg", data))
	require.NoError(t, err)
	require.Equal(t, data, img.Data)
	require.Equal(t, ".jpg", img.Ext)
}

// A 1x1 or thumbnail-size answer is a provider's "no image" placeholder.
func TestFetchCoverImage_RefusesPlaceholdersAndNonImages(t *testing.T) {
	_, err := fetchCoverImageWithClient(context.Background(), testClient(), coverServer(t, "image/jpeg", jpegOf(t, 20)))
	require.ErrorIs(t, err, ErrCoverTooSmall)
	_, err = fetchCoverImageWithClient(context.Background(), testClient(), coverServer(t, "text/html", []byte("<html>")))
	require.ErrorContains(t, err, "content type")
	_, err = fetchCoverImageWithClient(context.Background(), testClient(), coverServer(t, "image/jpeg", []byte("not an image")))
	require.Error(t, err)
}

func TestFetchCoverImage_RefusesPrivateAddresses(t *testing.T) {
	_, err := FetchCoverImage(context.Background(), coverServer(t, "image/jpeg", jpegOf(t, 500)))
	require.ErrorIs(t, err, ErrSSRFBlocked)
}

func TestProductToIdentity_CarriesTheLargestCover(t *testing.T) {
	id := productToIdentity(&audibleProduct{ASIN: "B1", ProductImages: map[string]string{"252": "https://x/252.jpg", "500": "https://x/500.jpg"}})
	require.Equal(t, "https://x/500.jpg", id.CoverURL)
	require.Contains(t, audibleIdentityResponseGroups, "media", "product_images comes with the media group")
}

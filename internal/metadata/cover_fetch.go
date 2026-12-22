// file: internal/metadata/cover_fetch.go
// guid: 6590909a-a4fa-4578-bdd2-b3cf229c2a84

package metadata

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"net/http"
	"strings"

	safehttp "github.com/falkcorp/mediacore/integrations/providerhttp"
)

const (
	// coverFetchMaxBytes bounds one downloaded cover.
	coverFetchMaxBytes = 10 << 20
	// coverFetchMinSide is the smallest side of a usable cover. Image hosts
	// answer a product without artwork with a tiny placeholder.
	coverFetchMinSide = 100
)

// ErrCoverTooSmall is FetchCoverImage's answer for an image too small to be a
// cover (a provider's "no image" placeholder).
var ErrCoverTooSmall = errors.New("image is too small to be a cover")

// FetchCoverImage downloads coverURL and returns it in stored form, without
// writing anything: StoreCoverImage keeps it under its content hash, so a
// caller that only fills missing covers can never overwrite the id-named cover
// file a user uploaded meanwhile (ReplaceCoverArt does). It goes through the
// same SSRF-guarded client as ReplaceCoverArt.
func FetchCoverImage(ctx context.Context, coverURL string) (CoverImage, error) {
	return fetchCoverImageWithClient(ctx, coverClient(), coverURL)
}

func fetchCoverImageWithClient(ctx context.Context, client *http.Client, coverURL string) (CoverImage, error) {
	if err := safehttp.ValidateURL(coverURL); err != nil {
		return CoverImage{}, fmt.Errorf("cover URL rejected: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, coverURL, nil)
	if err != nil {
		return CoverImage{}, fmt.Errorf("cover request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return CoverImage{}, fmt.Errorf("failed to download cover: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return CoverImage{}, fmt.Errorf("cover download returned status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "image/") {
		return CoverImage{}, fmt.Errorf("unexpected content type: %s", ct)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, coverFetchMaxBytes+1))
	if err != nil {
		return CoverImage{}, fmt.Errorf("read cover: %w", err)
	}
	if len(data) > coverFetchMaxBytes {
		return CoverImage{}, fmt.Errorf("cover is larger than %d bytes", coverFetchMaxBytes)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return CoverImage{}, fmt.Errorf("not a readable image: %w", err)
	}
	if min(cfg.Width, cfg.Height) < coverFetchMinSide {
		return CoverImage{}, fmt.Errorf("%w: %dx%d", ErrCoverTooSmall, cfg.Width, cfg.Height)
	}
	return NormalizeCoverBytes(data)
}

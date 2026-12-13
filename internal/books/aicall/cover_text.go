// file: internal/books/aicall/cover_text.go
// guid: c1470ef4-3772-4ae4-8e7c-0d7d1cb3fabc

package aicall

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/aiprompts"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	"github.com/falkcorp/mediacore/integrations/ai"
)

// CoverTextAttemptTimeout bounds one cover-text read on one endpoint: a local
// vision model on a slow GPU can take minutes on a large cover (HEAD's value).
const CoverTextAttemptTimeout = 180 * time.Second

// errNoCoverText is a cover-text reply with no text: the endpoint answered,
// so it is a quality failure, not an endpoint failure.
var errNoCoverText = errors.New("cover text: no text in reply")

// coverTextRequest is the cover-text read of one image: HEAD's prompt, plain
// text output (the reply parser is lenient about fences and prose), and
// temperature 0.
func coverTextRequest(image []byte, mimeType string) ai.TextRequest {
	zero := 0.0
	return ai.TextRequest{
		System: aiprompts.CoverTextSystem,
		Messages: []ai.Message{{Role: ai.RoleUser, Parts: []ai.Part{
			{Image: &ai.Image{MIME: mimeType, Data: image}}, {Text: aiprompts.CoverTextUserText},
		}}},
		MaxOutputTokens: aiprompts.CoverTextMaxTokens,
		Temperature:     &zero,
	}
}

// CoverTextCapacity is how many cover-text reads can run at once right now:
// the local endpoints' free slots, or the cloud's when no local endpoint can
// serve (ReadCoverText tries local first). Zero when nothing serves
// books.cover_art_vision.
func (l *Layer) CoverTextCapacity() int {
	if l == nil {
		return 0
	}
	if c := l.r.Capacity(l.caps.CoverArtVision, ai.WithLocalOnly()); c > 0 {
		return c
	}
	return l.r.Capacity(l.caps.CoverArtVision, ai.WithCloudOnly())
}

// ReadCoverText reads the text printed on one cover image
// (books.cover_art_vision). Local endpoints first, always, whatever their
// priorities say: the cloud is a fallback, tried only when no local endpoint
// can serve or every local attempt failed at the endpoint, and that pass is
// cloud-only so a hung local node is not waited on twice. A reply that arrived
// but could not be used is a quality failure (ai.Quality) and is never
// re-asked of the cloud.
func (l *Layer) ReadCoverText(ctx context.Context, image []byte, mimeType string) (*aitypes.CoverTextResult, error) {
	if l == nil {
		return nil, ai.ErrNoCapableEndpoint
	}
	if len(image) == 0 {
		return nil, errors.New("cover text: empty image")
	}
	if mimeType == "" {
		mimeType = "image/jpeg"
	}
	res, err := l.readCoverText(ctx, image, mimeType, ai.WithLocalOnly())
	if err == nil || ctx.Err() != nil {
		return res, err
	}
	if _, ok := errors.AsType[*ai.QualityError](err); ok {
		return nil, err
	}
	return l.readCoverText(ctx, image, mimeType, ai.WithCloudOnly())
}

// readCoverText is one routed pass over the endpoints opt admits.
func (l *Layer) readCoverText(ctx context.Context, image []byte, mimeType string, opt ai.CallOption) (*aitypes.CoverTextResult, error) {
	resp, err := l.r.Generate(ctx, l.caps.CoverArtVision, coverTextRequest(image, mimeType),
		opt, ai.WithAttemptTimeout(CoverTextAttemptTimeout))
	if err != nil {
		return nil, err
	}
	if resp.Text == "" {
		return nil, ai.Quality(aitypes.NewReplyParseError(errNoCoverText, ""))
	}
	text, err := aitypes.ParseCoverTextReply(resp.Text)
	if err != nil {
		return nil, ai.Quality(fmt.Errorf("cover text on %s: %w", resp.Served.Endpoint, err))
	}
	return &aitypes.CoverTextResult{Text: text, Raw: resp.Text, Model: resp.Served.Model, EndpointID: resp.Served.Endpoint.String()}, nil
}

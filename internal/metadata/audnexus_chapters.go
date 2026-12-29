// file: internal/metadata/audnexus_chapters.go
// guid: 8fd73fdb-b345-4fcf-9516-3cbc6f2e86cc

package metadata

import (
	"context"
	"net/url"
	"strings"
)

// ChapterList is a provider's chapter list for one ASIN, on the timeline of the
// provider's own recording.
type ChapterList struct {
	// ASIN and Region are what was asked, and the store that answered.
	ASIN, Region string
	// Accurate is the provider's own flag. It is recorded, never decided on: the
	// audio check decides.
	Accurate bool
	// RuntimeSec is the length of the recording, brand intro and outro included.
	RuntimeSec float64
	// IntroSec and OutroSec are the store's own jingle before and after the
	// book, which a copy of the book may have lost. Zero when not reported.
	IntroSec, OutroSec float64
	Chapters           []ListedChapter
}

// ListedChapter is one chapter of a ChapterList.
type ListedChapter struct {
	StartSec float64
	Title    string
}

// audnexusChapters is GET /books/{asin}/chapters. The offsets are milliseconds.
type audnexusChapters struct {
	ASIN                 string  `json:"asin"`
	BrandIntroDurationMs float64 `json:"brandIntroDurationMs"`
	BrandOutroDurationMs float64 `json:"brandOutroDurationMs"`
	IsAccurate           bool    `json:"isAccurate"`
	RuntimeLengthMs      float64 `json:"runtimeLengthMs"`
	Chapters             []struct {
		StartOffsetMs float64 `json:"startOffsetMs"`
		Title         string  `json:"title"`
	} `json:"chapters"`
}

// audnexusChapterRegions are the stores asked for a chapter list: the
// English-language ones, the default first. A list that is in none of them costs
// one request each, and a library-wide run asks for thousands of books.
var audnexusChapterRegions = []string{"us", "uk", "au", "ca"}

// ChaptersByASIN fetches the chapter list of the book asin. A book no store has
// a list for is a not-found error (IsNotFound); a value that is not an ASIN is
// ErrBadASIN and is not sent.
func (c *AudnexusClient) ChaptersByASIN(ctx context.Context, asin string) (*ChapterList, error) {
	return walkAudnexusRegions(ctx, asin, audnexusChapterRegions, c.chaptersInRegion)
}

func (c *AudnexusClient) chaptersInRegion(ctx context.Context, asin, region string) (*ChapterList, error) {
	var raw audnexusChapters
	if err := c.getInRegion(ctx, "/books/"+url.PathEscape(asin)+"/chapters", region, &raw); err != nil {
		return nil, err
	}
	out := &ChapterList{
		ASIN: asin, Region: region, Accurate: raw.IsAccurate,
		RuntimeSec: raw.RuntimeLengthMs / 1000,
		IntroSec:   raw.BrandIntroDurationMs / 1000,
		OutroSec:   raw.BrandOutroDurationMs / 1000,
		Chapters:   make([]ListedChapter, len(raw.Chapters)),
	}
	for i, ch := range raw.Chapters {
		out.Chapters[i] = ListedChapter{StartSec: ch.StartOffsetMs / 1000, Title: strings.TrimSpace(ch.Title)}
	}
	return out, nil
}

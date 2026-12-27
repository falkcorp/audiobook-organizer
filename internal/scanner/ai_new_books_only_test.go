// file: internal/scanner/ai_new_books_only_test.go
// guid: 859be262-164f-4a68-bbc6-bb6165b486c7

package scanner

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
)

// answeringParser answers every filename with a narrator and a publisher.
type answeringParser struct {
	mu    sync.Mutex
	asked []string
}

func (p *answeringParser) IsEnabled() bool { return true }

func (p *answeringParser) ParseBatch(_ context.Context, names []string) ([]*aitypes.ParsedMetadata, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, names...)
	out := make([]*aitypes.ParsedMetadata, len(names))
	for i := range out {
		out[i] = &aitypes.ParsedMetadata{Narrator: "Junk Narrator", Publisher: "Junk House", Confidence: "low"}
	}
	return out, nil
}

// The AI name step asks about the books a scan creates, once. Reading a stored
// book again asks nothing and leaves its blanks blank, whether its path is its
// folder (several files) or its one file.
func TestAIParseAsksOnlyAboutNewBooks(t *testing.T) {
	chapters := tideFiles("%02d - part.mp3", 6, 300, nil) // named by its folder, no series
	single := []layoutFile{{path: "Mara Quill/Low Water/Low Water.m4b", title: "Low Water", artist: "Mara Quill", sec: 20000}}
	for _, c := range []struct {
		name  string
		files []layoutFile
	}{{"several files", chapters}, {"one file", single}} {
		bothScans(t, c.name, func(t *testing.T, perFolder bool) {
			li := newLayoutImport(t)
			li.add(c.files...)
			li.scan(perFolder) // stored without the AI step
			ids := li.bookIDs()
			require.Len(t, ids, 1)
			before, err := li.store.GetBookByID(ids[0])
			require.NoError(t, err)
			require.NotEmpty(t, before.Title)
			require.NotNil(t, before.AuthorID)

			p := &answeringParser{}
			SetAIParser(p)
			t.Cleanup(func() { SetAIParser(nil) })
			li.scan(perFolder)
			require.Empty(t, p.asked, "a stored book was sent to the AI")
			after, err := li.store.GetBookByID(ids[0])
			require.NoError(t, err)
			require.Equal(t, before.Narrator, after.Narrator)
			require.Equal(t, before.Publisher, after.Publisher)

			li.add(layoutFile{path: "Mara Quill/Spring Flood/Spring Flood.m4b", title: "Spring Flood", artist: "Mara Quill", sec: 21000})
			li.scan(perFolder)
			require.Equal(t, []string{"Spring Flood.m4b"}, p.asked, "a new book is still asked about")
		})
	}
}

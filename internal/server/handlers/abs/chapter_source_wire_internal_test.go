// file: internal/server/handlers/abs/chapter_source_wire_internal_test.go
// version: 1.0.0
// guid: 17d3b8e6-4c09-4a52-8f7a-e0b5c2d91a48
// last-edited: 2026-12-03

package abs

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
)

type fixedChapterStore struct{ chapters []database.Chapter }

func (f fixedChapterStore) GetChaptersForBook(string) ([]database.Chapter, error) {
	return f.chapters, nil
}

// TestStoredChapterSource_NeverReachesTheWire pins that the provenance recorded on
// a stored chapter set is NOT part of the ABS item response. AudioBooth and Lissen
// parse chapters[] as exactly id/start/end/title; a fifth key is a change to a
// protocol surface, and the stored Source field must stay an internal fact.
func TestStoredChapterSource_NeverReachesTheWire(t *testing.T) {
	for _, source := range []string{chaptersource.Embedded, chaptersource.Detected, chaptersource.Synthesized, chaptersource.Provider("audnexus"), ""} {
		h := &Handler{chapters: fixedChapterStore{chapters: []database.Chapter{
			{ID: 0, StartSec: 0, EndSec: 600, Title: "Year One", Source: source},
			{ID: 1, StartSec: 600, EndSec: 1500, Title: "The Long Halloween", Source: source},
		}}}
		chapters := h.loadChapters("bk-1", nil)
		if len(chapters) != 2 {
			t.Fatalf("source %q: loadChapters returned %d chapters, want the 2 stored ones", source, len(chapters))
		}
		raw, err := json.Marshal(chapterDTOs(chapters))
		if err != nil {
			t.Fatal(err)
		}
		var decoded []map[string]any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		for i, ch := range decoded {
			keys := make([]string, 0, len(ch))
			for k := range ch {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			if got := strings.Join(keys, ","); got != "end,id,start,title" {
				t.Fatalf("source %q: chapters[%d] keys = %s, want exactly end,id,start,title (%s)", source, i, got, raw)
			}
		}
	}
}

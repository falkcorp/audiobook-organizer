// file: internal/server/handlers/chapters/copy_test.go
// guid: 161d0ba1-dbfa-4fa7-97f0-91dbca11a387

package chaptershandler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/audioutil"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptercopy"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
	"github.com/gin-gonic/gin"
)

type copyFake struct {
	files map[string][]database.BookFile
	sets  map[string][]database.Chapter
	saved int
}

func (f *copyFake) GetBookByID(id string) (*database.Book, error) {
	if _, ok := f.files[id]; !ok {
		return nil, nil
	}
	return &database.Book{ID: id}, nil
}

func (f *copyFake) GetBookFiles(id string) ([]database.BookFile, error) {
	var live []database.BookFile
	for _, bf := range f.files[id] {
		if !bf.Retired {
			live = append(live, bf)
		}
	}
	return live, nil
}

func (f *copyFake) GetBookFilesIncludingRetired(id string) ([]database.BookFile, error) {
	return f.files[id], nil
}

func (f *copyFake) GetChaptersForBook(id string) ([]database.Chapter, error) { return f.sets[id], nil }

func (f *copyFake) SaveChaptersForBook(id string, chs []database.Chapter) error {
	f.sets[id] = chs
	f.saved++
	return nil
}

func touch(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func runCopy(t *testing.T, h *CopyHandler, id, body string) (*httptest.ResponseRecorder, copyResponse) {
	t.Helper()
	r := gin.New()
	r.POST("/audiobooks/:id/chapters/copy-from", h.CopyFrom)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/audiobooks/"+id+"/chapters/copy-from", strings.NewReader(body)))
	var resp copyResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w, resp
}

func TestCopyFrom(t *testing.T) {
	dir := t.TempDir()
	kept := touch(t, dir, "kept.mp4")
	merged := touch(t, dir, "merged.m4b")
	two := []database.BookFile{{FilePath: touch(t, dir, "a.mp3")}, {FilePath: touch(t, dir, "b.mp3")}}
	match := func(context.Context, chaptercopy.Tools, string, string) (chaptercopy.Verdict, error) {
		return chaptercopy.Verdict{Match: true, TargetSec: 100, SourceSec: 100, Chapters: []audioutil.Chapter{
			{ID: 0, StartSec: 0, EndSec: 40, Title: "One"}, {ID: 1, StartSec: 40, EndSec: 100.5, Title: "Two"}}}, nil
	}
	mismatch := func(context.Context, chaptercopy.Tools, string, string) (chaptercopy.Verdict, error) {
		return chaptercopy.Verdict{Reason: chaptercopy.ReasonOpening}, nil
	}
	setup := func() (*copyFake, *CopyHandler) {
		f := &copyFake{files: map[string][]database.BookFile{
			"kept": {{FilePath: kept}}, "gone": {{FilePath: merged, Retired: true}}, "two": two,
		}, sets: map[string][]database.Chapter{}}
		h := NewCopy(f)
		h.compare = match
		return f, h
	}

	t.Run("dry run reports and writes nothing", func(t *testing.T) {
		f, h := setup()
		w, resp := runCopy(t, h, "kept", `{"source_book_id":"gone"}`)
		if w.Code != http.StatusOK || !resp.Verdict.Match || resp.Applied || f.saved != 0 || resp.SourcePath != merged {
			t.Fatalf("%d %s saved=%d", w.Code, w.Body, f.saved)
		}
	})
	t.Run("apply copies onto the book, clipped to its length, marked copied", func(t *testing.T) {
		f, h := setup()
		w, resp := runCopy(t, h, "kept", `{"source_book_id":"gone","apply":true}`)
		if w.Code != http.StatusOK || !resp.Applied || f.saved != 1 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		got := f.sets["kept"]
		if len(got) != 2 || got[1].EndSec != 100 || database.ChapterSetSource(got) != chaptersource.Copied {
			t.Fatalf("saved %+v", got)
		}
	})
	t.Run("a mismatch writes nothing even with apply", func(t *testing.T) {
		f, h := setup()
		h.compare = mismatch
		w, resp := runCopy(t, h, "kept", `{"source_book_id":"gone","apply":true}`)
		if w.Code != http.StatusOK || resp.Applied || f.saved != 0 || resp.Verdict.Reason != chaptercopy.ReasonOpening {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
	t.Run("a book with a real stored set is refused", func(t *testing.T) {
		f, h := setup()
		f.sets["kept"] = []database.Chapter{{StartSec: 0, EndSec: 50, Source: chaptersource.Embedded}, {StartSec: 50, EndSec: 100, Source: chaptersource.Embedded}}
		if w, _ := runCopy(t, h, "kept", `{"source_book_id":"gone","apply":true}`); w.Code != http.StatusConflict || f.saved != 0 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
	t.Run("a target with two files is refused", func(t *testing.T) {
		f, h := setup()
		if w, _ := runCopy(t, h, "two", `{"source_book_id":"gone","apply":true}`); w.Code != http.StatusBadRequest || f.saved != 0 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
	t.Run("a retired target is not a target", func(t *testing.T) {
		f, h := setup()
		if w, _ := runCopy(t, h, "gone", `{"source_book_id":"kept","apply":true}`); w.Code != http.StatusBadRequest || f.saved != 0 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
	t.Run("a path is not a source", func(t *testing.T) {
		_, h := setup()
		if w, _ := runCopy(t, h, "kept", `{"source_path":"`+merged+`"}`); w.Code != http.StatusBadRequest {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
}

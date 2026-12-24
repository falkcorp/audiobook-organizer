// file: internal/plugins/maintenance/junk_title_chapters.go
// guid: bd0ac292-cb13-41b3-b5af-8469327c86b7

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// givenChapterNames are the file titles a person chose for one book. Players
// show them as the book's chapter names. Applying a match wrote
// "Book - 1_59" over them until 2026-12-24 and kept no record of the old ones,
// so a list, read from the files' own tags, is the way back.
type givenChapterNames struct {
	BookID string         `json:"book_id"`
	Files  []givenChapter `json:"files"`
}

// givenChapter is one file title. From is the stored title the person saw.
type givenChapter struct {
	FileID string `json:"file_id"`
	From   string `json:"from"`
	To     string `json:"to"`
}

// parseGivenChapters returns the given chapter names in list order, nil when
// the params name none.
func parseGivenChapters(raw json.RawMessage) ([]givenChapterNames, error) {
	if s := strings.TrimSpace(string(raw)); s == "" || s == "null" {
		return nil, nil
	}
	var p junkTitleParams
	if err := decodeStrictParams(raw, &p); err != nil {
		return nil, fmt.Errorf("%s: %w", junkTitlesFixerID, err)
	}
	if len(p.Chapters) > 0 && len(p.Titles) > 0 {
		return nil, fmt.Errorf("%s: give titles or chapters, not both", junkTitlesFixerID)
	}
	books, files := map[string]bool{}, map[string]bool{}
	for i, g := range p.Chapters {
		if g.BookID == "" || len(g.Files) == 0 {
			return nil, fmt.Errorf("%s: chapters[%d] needs book_id and files", junkTitlesFixerID, i)
		}
		if books[g.BookID] {
			return nil, fmt.Errorf("%s: book %s is listed twice", junkTitlesFixerID, g.BookID)
		}
		books[g.BookID] = true
		for _, c := range g.Files {
			switch {
			case c.FileID == "" || strings.TrimSpace(c.To) == "" || c.From == c.To:
				return nil, fmt.Errorf("%s: a file of book %s needs file_id and a new title", junkTitlesFixerID, g.BookID)
			case files[c.FileID]:
				return nil, fmt.Errorf("%s: file %s is listed twice", junkTitlesFixerID, c.FileID)
			}
			files[c.FileID] = true
		}
	}
	return p.Chapters, nil
}

// planGivenChapters builds one row per listed book, in list order. A list is
// what a person can read, so the reads are a plain loop.
func (f *junkTitleFixer) planGivenChapters(ctx context.Context, given []givenChapterNames) ([]repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	rows := make([]repairs.Row, 0, len(given))
	for _, g := range given {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		r, err := f.evaluateGivenChapters(st, g)
		if err != nil {
			r = repairs.Row{RowID: g.BookID, BookIDs: []string{g.BookID},
				Skipped: "error", SkipReason: err.Error(), Reason: err.Error(), Risk: repairs.RiskReview}
			r.Fingerprint = junkFingerprint(r, "")
		}
		rows = append(rows, r)
	}
	return rows, nil
}

// evaluateGivenChapters decides one listed book: all its listed files or none.
// Each must still belong to the book and hold the title the person saw. One
// that already holds the new title is done, which is how an interrupted apply
// goes on: the fingerprint covers the list, not how much of it is written.
func (f *junkTitleFixer) evaluateGivenChapters(st FixerStores, g givenChapterNames) (repairs.Row, error) {
	store := st.OpsStore()
	if store == nil {
		return repairs.Row{}, fmt.Errorf("database not initialized")
	}
	r := repairs.Row{RowID: g.BookID, BookIDs: []string{g.BookID}, Risk: repairs.RiskLow}
	skip := func(kind, why string) (repairs.Row, error) {
		r.Skipped, r.SkipReason, r.Reason, r.Risk = kind, why, why, repairs.RiskReview
		r.Fingerprint = junkFingerprint(r, why)
		return r, nil
	}
	b, err := store.GetBookByID(g.BookID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read book %s: %w", g.BookID, err)
	}
	if b == nil || b.IsSoftDeleted() {
		return skip(junkSkipGone, "the book no longer exists")
	}
	r.Title = b.Title
	files, err := store.GetBookFiles(g.BookID)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read the files of %s: %w", g.BookID, err)
	}
	stored := make(map[string]string, len(files))
	for i := range files {
		stored[files[i].ID] = files[i].Title
	}
	left := []givenChapter{}
	from, to := make([]string, len(g.Files)), make([]string, len(g.Files))
	for i, c := range g.Files {
		from[i], to[i] = c.From, c.To
		switch cur, ok := stored[c.FileID]; {
		case !ok:
			return skip(junkSkipGone, fmt.Sprintf("file %s is no longer a file of this book", c.FileID))
		case cur == c.To:
		case cur != c.From:
			return skip(junkSkipTitleMoved, fmt.Sprintf("file %s is now titled %q, not %q", c.FileID, cur, c.From))
		default:
			left = append(left, c)
		}
	}
	if len(left) == 0 {
		return skip(junkSkipNotJunk, "every listed file already has its title")
	}
	list, err := json.Marshal(g.Files)
	if err != nil {
		return repairs.Row{}, err
	}
	r.Current = map[string]string{"chapters": strings.Join(from, "\n")}
	r.Proposed = map[string]string{"chapters": strings.Join(to, "\n")}
	r.Reason = fmt.Sprintf("names for %d files given by a person", len(g.Files))
	r.Detail = &junkDecision{bookID: b.ID, chapters: left}
	r.Fingerprint = junkFingerprint(r, "chapters\n"+string(list))
	return r, nil
}

// applyGivenChapters names the files one by one, each journaled, so the
// operation's revert puts every title back. No tag and no file is written.
func applyGivenChapters(w *repairs.Writer, d *junkDecision) error {
	for i, c := range d.chapters {
		err := w.SetFileTitle(d.bookID, c.FileID, c.From, c.To)
		switch {
		case err == nil:
		case i > 0 && errors.Is(err, repairs.ErrChangedSincePlan):
			return fmt.Errorf("%w: book %s: %d of %d files named: %w", repairs.ErrPartiallyApplied, d.bookID, i, len(d.chapters), err)
		default:
			return err
		}
	}
	return nil
}

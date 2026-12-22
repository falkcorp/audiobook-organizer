// file: internal/server/handlers/dedup/keep_choice.go
// guid: dcbbf580-6318-408d-9614-34822bc05344

package deduphandler

import (
	"context"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/gin-gonic/gin"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

// Which book of a Dupes pair to keep.
//
// The owner, 2026-12-21: "dupes needs to check for chapters in its choice which
// to keep". Before this the Dupes lane had two pickers and neither looked at
// chapters: the web's ★ chip (and the m key) scored metadata only
// (keepDecision.ts), and a merge sent without a keep id (Merge selected, Merge
// everything matching) fell to merge.ElectPrimary, which ranks curation, m4b,
// bitrate and size. A pair of a 24-chapter m4b and a chapterless rip of the
// same book could keep the chapterless one.
//
// The library already has ONE rule for which copy of a book is the primary:
// versionprimary (owner direction 2026-09-24): an m4b with chapters beats an
// m4b without, which beats every other format; metadata decides only between
// copies of the same kind; only an organized library copy with its files
// present is crowned, and a better copy outside the library holds the choice
// for the owner. The Dupes lane now asks that rule, so the card's pick, the m
// key and every keep-id-less merge agree with each other and with the
// version-group primary repair.
//
// Chapter counts come from the chapter table that scan-time persistence and
// the chapters backfill write; there is no ffprobe here, so a page of cards
// does not probe a file per book. A single m4b with no table row is reported
// as "chapter count unknown" and ranks as an m4b without chapters, as
// versionprimary documents.

// keepSideFacts is what the card shows about one side.
type keepSideFacts struct {
	// Content is versionprimary's tier name.
	Content string `json:"content"`
	// Chapters is the chapter count (meaningful for a single m4b only).
	Chapters int `json:"chapters"`
	// ChapterSource is "table", "unknown" or "n/a".
	ChapterSource string `json:"chapter_source"`
	// Files is the number of present (not Missing) file rows.
	Files int `json:"files"`
	// InLibrary: an organized copy with every file present under the library root.
	InLibrary bool `json:"in_library"`
	// NotInLibrary says why InLibrary is false ("" when it is true).
	NotInLibrary string `json:"not_in_library,omitempty"`
	// Summary is the side in words ("one m4b with 24 chapters").
	Summary string `json:"summary"`
}

// keepChoice is the server's pick for one pair, sent as the list row's
// "keep" key.
type keepChoice struct {
	// KeepID is the book to keep. Empty when Held.
	KeepID string `json:"keep_id,omitempty"`
	// Side is "a" or "b", empty when Held.
	Side string `json:"side,omitempty"`
	// Held: no safe pick (the better copy is not in the library, one side is
	// a fragment, or DifferentBooks), so the reviewer picks.
	Held bool `json:"held,omitempty"`
	// DifferentBooks: held because the files say the two are not one book.
	DifferentBooks bool `json:"different_books,omitempty"`
	// Why is the reason, as a sentence the card shows.
	Why string        `json:"why"`
	A   keepSideFacts `json:"a"`
	B   keepSideFacts `json:"b"`
}

// SetChapterReader wires the chapter table the keep choice reads. Unset, every
// single m4b reads as "chapter count unknown".
func (h *Handler) SetChapterReader(r database.ChapterReader) { h.chapters = r }

// noChapters is the chapter reader when none is wired: no rows, no error.
type noChapters struct{}

func (noChapters) GetChaptersForBook(string) ([]database.Chapter, error) { return nil, nil }

func (h *Handler) keepLoader() versionprimary.Loader {
	var ch database.ChapterReader = noChapters{}
	if h.chapters != nil {
		ch = h.chapters
	}
	return versionprimary.Loader{Files: h.store, Chapters: ch, RootDir: libroot.Dir()}
}

// recommendKeep decides which of a pair's two books to keep. lookup is the
// caller's memoised book read (nil reads the store). An error means a book's
// files or chapter table could not be read: the caller must not guess.
func (h *Handler) recommendKeep(ctx context.Context, cand database.DedupCandidate, lookup func(string) (*database.Book, error)) (keepChoice, error) {
	if lookup == nil {
		lookup = newBookLookup(h.store, 2).get
	}
	a, err := lookup(cand.EntityAID)
	if err != nil {
		return keepChoice{}, err
	}
	b, err := lookup(cand.EntityBID)
	if err != nil {
		return keepChoice{}, err
	}
	if a == nil || b == nil {
		return keepChoice{}, fmt.Errorf("pair %d: a book no longer exists", cand.ID)
	}
	alive := func(id string) bool {
		x, lerr := lookup(id)
		if lerr != nil {
			return true // unknown is treated as alive: the loser stays unelectable
		}
		return x != nil && !x.IsSoftDeleted()
	}
	ms, err := h.keepLoader().LoadMembers(ctx, []database.Book{*a, *b}, alive)
	if err != nil {
		return keepChoice{}, err
	}
	return decideKeep(cand, ms), nil
}

// decideKeep is recommendKeep's pure half: ms are the pair's two members,
// A first.
func decideKeep(cand database.DedupCandidate, ms []versionprimary.Member) keepChoice {
	d := versionprimary.Elect(ms)
	evalOf := func(id string) versionprimary.MemberEval {
		for _, e := range d.Members {
			if e.BookID == id {
				return e
			}
		}
		return versionprimary.MemberEval{}
	}
	ea, eb := evalOf(cand.EntityAID), evalOf(cand.EntityBID)
	out := keepChoice{A: sideFacts(ea), B: sideFacts(eb)}
	if why := fragmentHold(cand, ms); why != "" {
		out.Held, out.Why = true, why
		return out
	}
	if why := differentBooksHold(cand, ms); why != "" {
		out.Held, out.DifferentBooks, out.Why = true, true, why
		return out
	}

	sideOf := func(id string) string {
		if id == cand.EntityAID {
			return "a"
		}
		return "b"
	}
	winnerID := d.WinnerID
	neitherInLibrary := false
	switch {
	case d.Kind == versionprimary.DecisionHeld && d.HoldReason == versionprimary.HoldBetterCopyNotInLibrary:
		// The owner's rule: never crown the worse copy over a better one
		// that sits outside the library. Say which is which and let him pick.
		better, lib := ea, eb
		if eb.Tier > ea.Tier {
			better, lib = eb, ea
		}
		bs, ls := strings.ToUpper(sideOf(better.BookID)), strings.ToUpper(sideOf(lib.BookID))
		out.Held = true
		out.Why = fmt.Sprintf("Pick by hand: %s has the better audio (%s) but is not a library copy (%s); %s is the library copy (%s). Organize %s first, or keep %s knowing it is the weaker copy.",
			bs, sideFacts(better).Summary, notInLibraryText(better.Ineligible), ls, sideFacts(lib).Summary, bs, ls)
		return out
	case d.Kind == versionprimary.DecisionHeld:
		best, ok := versionprimary.BestLive(ms)
		if !ok {
			out.Held = true
			out.Why = "Pick by hand: neither book is live."
			return out
		}
		winnerID, neitherInLibrary = best.BookID, true
	}

	win, lose := ea, eb
	if winnerID == cand.EntityBID {
		win, lose = eb, ea
	}
	out.KeepID, out.Side = win.BookID, sideOf(win.BookID)
	ws, lsd := strings.ToUpper(out.Side), strings.ToUpper(sideOf(lose.BookID))
	wf, lf := sideFacts(win), sideFacts(lose)
	kinds := "both are " + wf.Summary
	if wf.Summary != lf.Summary {
		kinds = fmt.Sprintf("%s is %s and %s is %s", ws, wf.Summary, lsd, lf.Summary)
	}
	switch {
	case win.Tier != lose.Tier:
		out.Why = fmt.Sprintf("Keep %s: it is %s; %s is %s.", ws, wf.Summary, lsd, lf.Summary)
	case win.Eligible && !lose.Eligible:
		out.Why = fmt.Sprintf("Keep %s: %s, and %s is the library copy (%s is %s).", ws, kinds, ws, lsd, notInLibraryText(lose.Ineligible))
	case win.MetadataScore != lose.MetadataScore:
		out.Why = fmt.Sprintf("Keep %s: %s; %s has fuller metadata.", ws, kinds, ws)
	default:
		out.Why = fmt.Sprintf("Keep %s: %s, with the same metadata; %s wins on runtime, bitrate or being the older record.", ws, kinds, ws)
	}
	if neitherInLibrary {
		out.Why += " Neither copy is an organized library copy yet."
	}
	return out
}

// fragmentHold is why a pair is held because one side has lost most of its
// files, or "". Such a side can still rank higher (one surviving m4b beats a
// complete mp3 set), and what it does hold may be missing from the other side,
// so neither a pick nor a bulk merge is safe.
func fragmentHold(cand database.DedupCandidate, ms []versionprimary.Member) string {
	a, b := pairSignals(cand, ms)
	part, whole, ps, ws := a, b, "A", "B"
	switch {
	case a.LostMostOf(b) || isFragment(cand.EntityAID, ms):
	case b.LostMostOf(a) || isFragment(cand.EntityBID, ms):
		part, whole, ps, ws = b, a, "B", "A"
	default:
		return ""
	}
	lost := fmt.Sprintf("%s has %d of its %d files left", ps, part.ActiveFiles, part.ActiveFiles+part.FilesLost)
	if part.PresentSec > 0 && whole.PresentSec > 0 {
		return fmt.Sprintf("Pick by hand: %s, %s of audio against %s in %s, so it looks like a fragment. Check that %s has everything in it before keeping %s.",
			lost, hoursMinutes(part.PresentSec), hoursMinutes(whole.PresentSec), ws, ws, ws)
	}
	return fmt.Sprintf("Pick by hand: %s, and the lengths are not all known, so it may be a fragment of %s.", lost, ws)
}

// isFragment is the election's own verdict on book id among ms.
func isFragment(id string, ms []versionprimary.Member) bool {
	for _, e := range versionprimary.Elect(ms).Members {
		if e.BookID == id {
			return e.FragmentOf != ""
		}
	}
	return false
}

func pairSignals(cand database.DedupCandidate, ms []versionprimary.Member) (a, b versionprimary.Signals) {
	for _, m := range ms {
		switch {
		case m.Book == nil:
		case m.Book.ID == cand.EntityAID:
			a = m.Signals
		case m.Book.ID == cand.EntityBID:
			b = m.Signals
		}
	}
	return a, b
}

// differentBooksHold is why a pair is held because the two sides do not hold
// the same audio, or "". The rank rule only says which copy is the better
// format; it would crown a side holding another book, or a catch-all row whose
// folder holds an author's whole shelf.
//
// The lengths are summed from the file rows, never read from Book.Duration: a
// 617-file catch-all was stored at one book's 15h 54m while its rows held
// 1,110 hours, so its card showed two books of about the same length. A length
// 2 to 4 times the other is one book counted twice (pairReason.ts), unless the
// longer side names several whole books.
func differentBooksHold(cand database.DedupCandidate, ms []versionprimary.Member) string {
	a, b := pairSignals(cand, ms)
	long, short, ls, ss := a, b, "A", "B"
	if b.AudioSec > a.AudioSec {
		long, short, ls, ss = b, a, "B", "A"
	}
	lengthsAgree := short.AudioSec > 0 && short.AudioSec*5 >= long.AudioSec*4
	if lengthsAgree {
		return ""
	}
	severalText := func(side string, n int) string {
		return fmt.Sprintf("Pick by hand: %s holds %d different books, so it is not a copy of the other side. Split %s before merging anything into it.", side, n, side)
	}
	switch {
	case long.SeparateBooks >= 2 && short.SeparateBooks != long.SeparateBooks:
		return severalText(ls, long.SeparateBooks)
	case short.SeparateBooks >= 2 && short.SeparateBooks != long.SeparateBooks:
		return severalText(ss, short.SeparateBooks)
	case short.AudioSec == 0 || (!long.AudioPartial && !short.AudioPartial && versionprimary.WholeMultiple(short.AudioSec, long.AudioSec)):
		return ""
	}
	return fmt.Sprintf("Pick by hand: %s holds %s of audio and %s holds %s, so they look like different books or recordings, not two copies of one.",
		ls, audioLength(long), ss, audioLength(short))
}

func audioLength(s versionprimary.Signals) string {
	if s.AudioPartial {
		return "at least " + hoursMinutes(s.AudioSec)
	}
	return hoursMinutes(s.AudioSec)
}

func hoursMinutes(sec int) string { return fmt.Sprintf("%dh %02dm", sec/3600, sec%3600/60) }

func sideFacts(e versionprimary.MemberEval) keepSideFacts {
	f := keepSideFacts{
		Content:       versionprimary.TierName(e.Tier),
		Chapters:      e.Chapters,
		ChapterSource: string(e.ChapterSource),
		Files:         e.ActiveFiles,
		InLibrary:     e.Eligible,
		NotInLibrary:  e.Ineligible,
	}
	switch e.Tier {
	case versionprimary.TierM4BChapters:
		f.Summary = fmt.Sprintf("one m4b with %d chapters", e.Chapters)
	case versionprimary.TierM4BNoChapters:
		if e.ChapterSource == versionprimary.ChapterSourceUnknown {
			f.Summary = "one m4b, chapter count unknown"
		} else {
			f.Summary = "one m4b with no chapters"
		}
	case versionprimary.TierOther:
		if e.ActiveFiles == 1 {
			f.Summary = "one file that is not an m4b"
		} else {
			f.Summary = fmt.Sprintf("%d separate files", e.ActiveFiles)
		}
	default:
		if e.FilesMissing > 0 {
			f.Summary = "files missing on disk"
		} else {
			f.Summary = "no audio files"
		}
	}
	return f
}

func notInLibraryText(reason string) string {
	switch reason {
	case versionprimary.IneligibleNotLive:
		return "deleted or merged away"
	case versionprimary.IneligibleNotOrganized:
		return "not organized"
	case versionprimary.IneligibleNoActiveFiles:
		return "has no audio files"
	case versionprimary.IneligibleFilesMissing:
		return "has files missing on disk"
	case versionprimary.IneligibleOutsideLibrary:
		return "has files outside the library folder"
	}
	return reason
}

// keepForMerge is the book a keep-id-less merge keeps: the reviewer's side
// when one was given, else the recommendation. A held pair is refused with the
// card's reason: merging it would let the merge crown either copy.
func (h *Handler) keepForMerge(ctx context.Context, cand database.DedupCandidate, side string) (keepID, refusal string, err error) {
	if id := keepIDFor(cand, side); id != "" || cand.EntityType != "book" {
		return id, "", nil
	}
	kc, err := h.recommendKeep(ctx, cand, nil)
	if err != nil {
		return "", "", err
	}
	if kc.Held {
		return "", "held for a manual pick: " + kc.Why, nil
	}
	return kc.KeepID, "", nil
}

// attachKeepChoices sets each book row's "keep" (keepChoice) in place. It runs
// on the page being returned, after both_unmatched's slice, so a file stat per
// book is paid only for rows on screen. A row whose books' files or chapter
// table cannot be read gets no "keep": the card shows no pick, and a merge sent
// without a keep id re-decides on the server.
func (h *Handler) attachKeepChoices(ctx context.Context, items []gin.H, lookup func(string) (*database.Book, error)) {
	for _, row := range items {
		if et, _ := row["entity_type"].(string); et != "book" {
			continue
		}
		cand := database.DedupCandidate{EntityType: "book"}
		cand.ID, _ = row["id"].(int64)
		cand.EntityAID, _ = row["entity_a_id"].(string)
		cand.EntityBID, _ = row["entity_b_id"].(string)
		kc, err := h.recommendKeep(ctx, cand, lookup)
		if err != nil {
			keepLog.Warn("keep choice for pair %d unavailable: %v", cand.ID, err)
			continue
		}
		row["keep"] = kc
	}
}

var keepLog = logger.New("dedup.keep-choice")

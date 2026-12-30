// file: internal/metabatch/search_ladder.go
// guid: 6f1d0b5a-2c3e-4a77-9b81-5d4e7a9c2f13
//
// The batch candidate fetch's ordered search stand-ins (owner ruling
// 2026-11-29): a trusted transcribed title is the PRIMARY query, then the
// book's own title, the work folder's name and the first file's stem.

package metabatch

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/authority"
	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// SearchQuerySourceFileStem is the first present file's name without its
// extension, the ladder's last stand-in.
const SearchQuerySourceFileStem = "file_stem"

// The runtime switches of the transcript-first ladder. They are settings, not
// config.Config keys, so a flip needs no config-schema change; an unset
// setting means the default below.
const (
	// SettingTranscriptFirstSearch is the rollback flag. Unset (the default)
	// or any value but "false"/"0"/"off"/"no" means ON; off restores the
	// own-title-first resolver (ResolveCandidateSearchQueryMemo).
	SettingTranscriptFirstSearch = "metadata_transcript_first_search"
	// SettingTranscriptReaskPerTick caps the books one scheduled candidate
	// fetch tick selects ONLY because their primary query changed to a
	// transcript. Unset means DefaultTranscriptReaskPerTick; 0 means no cap.
	SettingTranscriptReaskPerTick = "metadata_transcript_reask_per_tick"
	// DefaultTranscriptReaskPerTick is the cap when the setting is unset.
	DefaultTranscriptReaskPerTick = 200
)

// SettingReader is the one store method the switches need.
type SettingReader interface {
	GetSetting(key string) (*database.Setting, error)
}

// TranscriptFirstSearchEnabled reports the rollback flag (default ON). A read
// fault leaves it ON: the flag exists to turn the feature OFF on purpose.
func TranscriptFirstSearchEnabled(r SettingReader) bool {
	if r == nil {
		return true
	}
	s, err := r.GetSetting(SettingTranscriptFirstSearch)
	if err != nil || s == nil {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(s.Value)) {
	case "false", "0", "off", "no":
		return false
	}
	return true
}

// TranscriptReaskPerTick returns the per-tick cap on primary-changed
// re-asks, 0 = unlimited. It is read on every tick, so an owner can ramp it
// without a restart.
func TranscriptReaskPerTick(r SettingReader) int {
	if r == nil {
		return DefaultTranscriptReaskPerTick
	}
	s, err := r.GetSetting(SettingTranscriptReaskPerTick)
	if err != nil || s == nil || strings.TrimSpace(s.Value) == "" {
		return DefaultTranscriptReaskPerTick
	}
	n, perr := strconv.Atoi(strings.TrimSpace(s.Value))
	if perr != nil || n < 0 {
		return DefaultTranscriptReaskPerTick
	}
	return n
}

// SearchRung is one stand-in of the ladder.
type SearchRung struct {
	// Title is what the providers are asked.
	Title string
	// Source is a SearchQuerySource* value.
	Source string
	// Author is the author the rung asks with when it has its own: the
	// transcription's author for the transcript rung. "" means the book's
	// tag author, which is what every other rung asks.
	Author string
	// Volume is set on the series rung alone (WithSeriesRung): Title is then
	// a series name, and only this volume of it answers.
	Volume string
}

// SearchLadder is the ordered stand-ins for one book. Rungs is empty when
// the book is not searchable; SkipKind then names a refusal the title alone
// does not explain (as CandidateSearchQuery.SkipKind).
type SearchLadder struct {
	Rungs    []SearchRung
	SkipKind string
}

// Primary returns the ladder's first rung as the single-query shape the
// older callers use.
func (l SearchLadder) Primary() CandidateSearchQuery {
	if len(l.Rungs) == 0 {
		return CandidateSearchQuery{SkipKind: l.SkipKind}
	}
	r := l.Rungs[0]
	q := CandidateSearchQuery{Title: r.Title, Source: r.Source, Usable: true}
	if IsTranscribedSource(r.Source) {
		q.Author = r.Author
	}
	return q
}

// minTranscriptConfidence is the floor for a stored transcript to be the
// primary query. ClassifyIntro has no threshold of its own: a Credits
// verdict is returned whenever the announcement grammar and the title shape
// pass, with confidence 0.55 (a bare "<title> by <author>" with no credit
// verb and no "presents", which the classifier itself calls "plausible, not
// corroborated"), 0.60 with "presents", 0.75 with a credit verb, 0.95 with
// an explicit narrator. The floor sits between the first two outcomes, so
// only the uncorroborated bare-"by" shape is refused. The classify tests
// pin ordering and range only (classify_test.go), no absolute value.
const minTranscriptConfidence = 0.58

// publisherTitleRe: a "title" that is the label heard in the clip's
// jingle, not a book.
var publisherTitleRe = regexp.MustCompile(`(?i)^(?:audible(?:\s+(?:studios|originals?|inc))?|brilliance(?:\s+audio)?|recorded\s+books|tantor(?:\s+audio)?|blackstone(?:\s+(?:audio|publishing))?|(?:hachette|penguin|macmillan|podium|harpercollins|bbc)\s+audio(?:books?)?|simon\s*(?:&|and)\s*schuster(?:\s+audio)?|graphicaudio|audiogo)$`)

// heardQuestion is the title and author a book's (or its first file's) spoken
// introduction gives to search by, "" when it gives none worth asking first.
//
// When the transcript text is on hand, it is what decides: the title is the one
// the classifier parses from it today, in a confident book-opening announcement
// (minTranscriptConfidence). The stored title may come from an older parser and
// still hold the label ("Macmillan Audio presents ...") or a credit verb ("...
// written"); refusing such a book for the difference, as this did until
// 2026-12-30, cost it its best question. A stored title that agrees is returned
// as stored, with its stored author, so the question does not change.
//
// With no transcript text the stored title cannot be re-checked, so it is
// trusted only as a stand-in for a title the book lacks (standIn: the book has
// no searchable title of its own; the earlier resolver used it then, the same
// way). Requiring the text there was considered (2026-12) and turned down: such
// a book would lose its best question and keep only the folder name, which the
// ladder asks next anyway, and the apply gate still judges what is found.
//
// A label ("Audible Studios") or a person's name is never a title.
func (j *titleJudge) heardQuestion(storedTitle, storedAuthor, rawTranscript *string, standIn bool) (title, author string) {
	title, author = j.usableTitle(storedTitle), trimmed(storedAuthor)
	if rawTranscript == nil || strings.TrimSpace(*rawTranscript) == "" {
		if !standIn {
			return "", ""
		}
	} else {
		c := transcribe.ClassifyIntro(*rawTranscript, transcribe.UnknownPosition)
		if c.Kind != transcribe.IntroKindCredits || c.Confidence < minTranscriptConfidence {
			return "", ""
		}
		if title == "" || authority.Fold(c.Fields.Title) != authority.Fold(title) {
			title, author = j.usableTitle(&c.Fields.Title), strings.TrimSpace(c.Fields.Author)
		}
	}
	if title == "" || publisherTitleRe.MatchString(title) || (j.files != nil && j.knownPerson(title)) {
		return "", ""
	}
	return title, author
}

// stemTitle returns the first present file's name, track number and
// extension removed, when it reads as a title; "" otherwise.
func (j *titleJudge) stemTitle() string {
	var p string
	if present := j.presentFiles(); len(present) > 0 {
		p = present[0].FilePath
	} else if metadata.IsFileExt(filepath.Ext(j.bookPath)) {
		p = j.bookPath
	}
	if p == "" {
		return ""
	}
	stem := strings.TrimSuffix(filepath.Base(filepath.ToSlash(p)), filepath.Ext(p))
	stem = strings.TrimSpace(trackPrefixRe.ReplaceAllString(strings.NewReplacer("_", " ").Replace(stem), ""))
	if len([]rune(stem)) < 4 || authorname.IsPlaceholderTitle(stem) || genericStem(stem) {
		return ""
	}
	t, ok := j.ownTitle(stem)
	if !ok {
		return ""
	}
	return t
}

// genericStemWords are the words a ripper or tagger names a file with when it
// knows nothing: a stem made only of these (and digits) is not a title.
var genericStemWords = map[string]bool{
	"book": true, "audio": true, "audiobook": true, "track": true, "part": true, "disc": true, "disk": true,
	"chapter": true, "title": true, "unknown": true, "recording": true, "file": true, "full": true,
	"unabridged": true, "abridged": true, "cd": true, "mp3": true, "m4b": true, "of": true, "the": true,
}

func genericStem(stem string) bool {
	words := strings.FieldsFunc(strings.ToLower(stem), func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')
	})
	for _, w := range words {
		if genericStemWords[w] {
			continue
		}
		if _, err := strconv.Atoi(w); err == nil {
			continue
		}
		return false
	}
	return true
}

var trackPrefixRe = regexp.MustCompile(`^\d+\s*[-.)]*\s*`)

// ResolveBatchSearchLadder returns the ordered stand-ins the batch candidate
// fetch asks providers for book, de-duplicated by folded text:
//
//  1. the trusted transcribed title (the book's, else the first file's) with
//     the transcribed author, when transcriptFirst;
//  2. the book's own title (its person-title folder variant when that
//     applies, as ResolveCandidateSearchQueryMemo);
//  3. the work folder's name, first with the volume a title like "Book 3"
//     gives;
//  4. the first file's stem.
//
// Refusals stay ahead of every rung: a part row (partRowRefused) or an
// unsearchable-title part in a rip-detail folder gets no rung at all, so a
// fragment is never searched by its set's transcription.
//
// With transcriptFirst false the ladder is the single query
// ResolveCandidateSearchQueryMemo gives, so the rollback restores the old
// behaviour exactly.
func ResolveBatchSearchLadder(files SearchQueryReader, book *database.Book, memo *FolderMemo, transcriptFirst bool) SearchLadder {
	if book == nil {
		return SearchLadder{}
	}
	if !transcriptFirst {
		q := ResolveCandidateSearchQueryMemo(files, book, memo)
		if !q.Usable {
			return SearchLadder{SkipKind: q.SkipKind}
		}
		return SearchLadder{Rungs: []SearchRung{{Title: q.Title, Source: q.Source, Author: q.Author}}}
	}
	j := &titleJudge{files: files, book: book, bookID: book.ID, bookPath: book.FilePath, memo: memo}
	if kind := j.partRowRefused(book.Title); kind != "" {
		return SearchLadder{SkipKind: kind}
	}
	own, ownOK := j.ownTitle(book.Title)
	if !ownOK && j.ripFolderPartRow() {
		return SearchLadder{SkipKind: SkipKindSiblingPart}
	}
	var rungs []SearchRung
	seen := map[string]bool{}
	add := func(r SearchRung) {
		k := authority.Fold(r.Title)
		if k == "" || seen[k] {
			return
		}
		seen[k] = true
		rungs = append(rungs, r)
	}
	if t, author := j.heardQuestion(book.TranscribedTitle, book.TranscribedAuthor, book.IntroTranscription, !ownOK); t != "" {
		add(SearchRung{Title: t, Source: SearchQuerySourceTranscribedTitle, Author: author})
	} else if present := j.presentFiles(); len(present) > 0 {
		f := &present[0]
		if t, author := j.heardQuestion(f.TranscribedTitle, f.TranscribedAuthor, f.IntroTranscription, !ownOK); t != "" {
			add(SearchRung{Title: t, Source: SearchQuerySourceFileTranscribedText, Author: author})
		}
	}
	if ownOK {
		if ft, ok := j.folderStandInForPersonTitle(own, book.FilePath); ok {
			add(SearchRung{Title: ft, Source: SearchQuerySourceFolderPersonTitle})
		} else {
			add(SearchRung{Title: own, Source: SearchQuerySourceTitle})
		}
	}
	ft, refused := j.folderTitle(book.FilePath)
	if ft != "" {
		if v := j.withVolume(ft); v != "" {
			add(SearchRung{Title: v, Source: SearchQuerySourceFolderVolume})
		}
		add(SearchRung{Title: ft, Source: SearchQuerySourceFolderTitle})
	}
	if st := j.stemTitle(); st != "" {
		add(SearchRung{Title: st, Source: SearchQuerySourceFileStem})
	}
	if len(rungs) == 0 && refused {
		return SearchLadder{SkipKind: SkipKindSiblingPart}
	}
	return SearchLadder{Rungs: rungs}
}

// ResolveBatchSearchQueryMemo is the primary rung of
// ResolveBatchSearchLadder in the single-query shape: the question the
// candidate cache row of a batch fetch is hashed under, and so the one the
// batch verdict, the selection and the apply gate recompute.
func ResolveBatchSearchQueryMemo(files SearchQueryReader, book *database.Book, memo *FolderMemo, transcriptFirst bool) CandidateSearchQuery {
	return ResolveBatchSearchLadder(files, book, memo, transcriptFirst).Primary()
}

// OwnTitleSearchable reports whether the book's own stored title is one a
// provider would be asked as-is (not empty, a placeholder, a chapter number
// or a part fragment). It is the fact the apply gate keys the transcript
// lift on: a book that HAS a searchable title of its own never has a title
// check refused against it lifted by a transcription.
func OwnTitleSearchable(files SearchQueryReader, book *database.Book, memo *FolderMemo) bool {
	if book == nil {
		return false
	}
	j := &titleJudge{files: files, book: book, bookID: book.ID, bookPath: book.FilePath, memo: memo}
	if j.partRowRefused(book.Title) != "" {
		return false
	}
	_, ok := j.ownTitle(book.Title)
	return ok
}

// TranscriptDisagreesWithTitle reports whether the transcript stand-in names
// a different work than the book's own searchable title: neither title
// agrees with the other under the shared title matcher. A file filed under
// another book's title shows up this way; the candidates its rung finds are
// marked and stay review-only.
func TranscriptDisagreesWithTitle(ownTitle, transcriptTitle string) bool {
	if strings.TrimSpace(ownTitle) == "" || strings.TrimSpace(transcriptTitle) == "" {
		return false
	}
	return !util.TitleAgrees(ownTitle, "", transcriptTitle) && !util.TitleAgrees(transcriptTitle, "", ownTitle)
}

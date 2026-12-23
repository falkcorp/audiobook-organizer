// file: internal/metabatch/search_query.go
// guid: e0ed5705-b771-4cc2-9c8c-bca9f78ead8b
//
// Resolves the title a metadata search asks providers for a book.

package metabatch

import (
	"path/filepath"
	"regexp"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/authority"
	"github.com/falkcorp/audiobook-organizer/internal/authorjunk"
	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// Sources of a candidate search title, recorded on CandidateResult.SearchQuerySource
// and in the op log so a match can be traced to the text that produced it.
const (
	SearchQuerySourceTitle               = "title"
	SearchQuerySourceTranscribedTitle    = "transcribed_title"
	SearchQuerySourceFileTranscribedText = "file_transcribed_title"
	// SearchQuerySourceFolderTitle is the name of the folder holding the
	// book's files (metadata.ChapterTitleFromDirectory), used when neither
	// the title nor any transcription names the book.
	SearchQuerySourceFolderTitle = "folder_title"
	// SearchQuerySourceFolderVolume is the folder's name with the volume the
	// book's own title gives ("The Paper Garden Book 3"). It is asked before
	// the plain name and has its own value because a rung is skipped once its
	// source has an answer on the row (metafetch.RungAnswered).
	SearchQuerySourceFolderVolume = "folder_volume"
	// SearchQuerySourceFolderPersonTitle is the same folder name used by the
	// folder-parse variant: the book's stored title is a person's name or its
	// own author (folderStandInForPersonTitle), so the folder is asked instead.
	// It is its own value, not folder_title, so the apply path can tell the
	// variant (which an owner's review row may apply, and which a setting
	// switches) from the stand-in for a title with nothing to search by.
	SearchQuerySourceFolderPersonTitle = "folder_person_title"
)

// IsTranscribedSource reports whether source names a title heard in the
// book's audio (book- or file-level transcription), as opposed to one read
// from the book row or its path.
func IsTranscribedSource(source string) bool {
	return source == SearchQuerySourceTranscribedTitle || source == SearchQuerySourceFileTranscribedText
}

// SkipReasonNoUsableTitle is the skip reason for a book that has no title
// worth searching: its own title is unsearchable (metadata.IsUnsearchableTitle)
// and neither a transcription nor its folder offers one.
const SkipReasonNoUsableTitle = "no usable title"

// SkipDetailNoUsableTitle spells SkipReasonNoUsableTitle out for a per-book
// log line: what was tried, so the reader knows the skip is not a bug.
const SkipDetailNoUsableTitle = SkipReasonNoUsableTitle +
	" (title is empty, a placeholder or a chapter number, and no transcribed title or folder name offers one)"

// SkipKindSiblingPart names why a book with a title was not searched: it is
// one file of a set the scanner filed as separate book rows in one folder
// ("98" or "06 Chapter 6" beside other chapter rows, "Cobra 100 of 151" beside
// "Cobra 099 of 151", "The Sunrise Lands 1" beside its stem siblings, a folder
// name carrying rip details beside other rows), so any title it could be searched
// by names the whole work, and a whole-book candidate attached to one file's
// row would stamp the book's metadata onto a chapter.
const SkipKindSiblingPart = "one file of several book rows in its folder"

// SkipKindCousinPart names why a book with a title was not searched: it is
// one short file of a set filed one file per folder, each folder named like
// its file ("Great Sky River 18 6/Great Sky River 18 6.mp3" beside "Great Sky
// River 18 5/..."), found through those sibling folders (titleJudge
// cousinPart) rather than rows in its own folder.
const SkipKindCousinPart = "one file of a set filed one-per-folder beside its sibling folders"

// CandidateSearchQuery is the title a metadata search asks providers for a
// book and where it came from. Usable is false when the book has no title
// worth searching; the caller must then skip the book rather than search.
//
// Title is ONLY a search query. No caller writes it onto the book: a
// fallback title that finds the right record is confirmed by that record,
// and one that finds the wrong record must not have already renamed the book.
type CandidateSearchQuery struct {
	Title  string
	Source string
	// Author is the author heard in the same transcription as Title (the
	// book's or the first file's TranscribedAuthor), "" for any other
	// source. The certainty gate requires a transcribed-title candidate to
	// match it too (util.MainTranscriptionMatch), so "X, by A" never
	// vouches for a candidate "X" by B.
	Author string
	Usable bool
	// SkipKind, when not Usable, names a refusal the title alone does not
	// explain (SkipKindSiblingPart); "" when the title's own kind does.
	SkipKind string
}

// ResolveCandidateSearchQueryMemo picks the title a metadata search asks
// providers for book.
//
// The book's own title wins unless it is unsearchable
// (metadata.IsUnsearchableTitle): empty, a system placeholder ("Unknown
// Title", "read by narrator"), a bare chapter number ("Chapter 3", "03") or a
// chapter fragment ("06 Chapter 6"). Searching a catalog for any of those
// returns whatever the provider ranks first: on 2026-09-27 two books titled
// "" "matched" Audible's "Bad in Bed" while their intro transcription said
// "Marvel's Planet Hulk". A section heading in words or a front-matter name
// ("Book Two", "Prologue") is unsearchable only when the book's files
// corroborate it (titleJudge): alone it is some real book's title.
//
// For such a book the fallbacks are tried in order, each itself refused when
// unsearchable:
//
//  1. the book-level transcribed title (the audio intro);
//  2. the transcribed title of the book's FIRST present file (lowest disc,
//     then track; sortByPosition) -- that file only. A later file's
//     transcription is mid-book narration or another work's intro on a
//     mis-merged book, not the book's title, so there is no fall-through;
//  3. the folder holding the book's files (metadata.ChapterTitleFromDirectory:
//     "Eldest/98.mp3" -> "Eldest" for a lone row, one disc/part folder
//     skipped), from the first present file, then from the book's own path.
//
// If none is usable the result is not Usable and the book must be skipped
// with SkipReasonNoUsableTitle -- never searched.
//
// A row that is one file of a set filed as separate book rows in one folder
// (titleJudge.partRowRefused, part_rows.go: "06 Chapter 6" or "98" beside
// other chapter rows, "Elantris_copy179", "Cobra 100 of 151" or "The Sunrise
// Lands 1" beside chapter siblings, a rip-detail folder name beside other
// rows) is refused OUTRIGHT, with SkipKindSiblingPart: no stand-in is tried.
// Every stand-in -- the intro transcription, the folder name -- names the
// whole work, and a fragment must be skipped, not cleaned into its parent's
// title: on 2026-09-30 65 such rows were handed a whole book's candidate.
// Until then a plain-number chapter row borrowed its folder's title
// ("Eldest/98.mp3" beside 01-97 searched "Eldest"); the owner ruled on
// 2026-09-30 that it is skipped too. A file alone in a folder named for it
// ("Great Sky River 18 6/Great Sky River 18 6.mp3") finds its set in the
// like-named folders beside its own (titleJudge.cousinPaths), and is refused
// with SkipKindCousinPart -- but only when its trusted duration is under 30
// min and the cousins carry a set signal a shelf of whole books lacks
// (titleJudge.cousinPart). Only a lone row -- no other row in its folder and
// no such cousin set -- keeps the stand-ins. A row that holds the whole work (two or more
// present files, or one file running at least the chapter-consolidation
// threshold) is never a part row, so "Cobra 001 of 151" on a merged book
// still falls back to its folder.
//
// A title or folder name carrying rip details ("American Gods [64k
// 20;57;42 577MB]"; metadata.StripRipJunk) is searched without them when the
// row is not such a part row.
//
// A GetBookFiles error is treated as "no file rows": the file-level steps are
// skipped and only the book's own path is tried, which is the safe direction.
//
// memo is a FolderMemo shared across the rows of one pass (a fetch op, a stale
// scan): each folder is listed once, and the memo's library and import roots
// are never listed at all. memo may be nil.
func ResolveCandidateSearchQueryMemo(files SearchQueryReader, book *database.Book, memo *FolderMemo) CandidateSearchQuery {
	if book == nil {
		return CandidateSearchQuery{}
	}
	j := &titleJudge{files: files, book: book, bookID: book.ID, bookPath: book.FilePath, memo: memo}
	if kind := j.partRowRefused(book.Title); kind != "" {
		return CandidateSearchQuery{SkipKind: kind}
	}
	if t, ok := j.ownTitle(book.Title); ok {
		// A title that is a person's name, or the book's own author, is
		// searchable (a biography titled by its subject is a real title) but
		// rarely the book's: the folder holding the files often names it.
		// The folder is then the question, a new one (its own cache key).
		if ft, ok := j.folderStandInForPersonTitle(t, book.FilePath); ok {
			return CandidateSearchQuery{Title: ft, Source: SearchQuerySourceFolderPersonTitle, Usable: true}
		}
		return CandidateSearchQuery{Title: t, Source: SearchQuerySourceTitle, Usable: true}
	}
	// A part row in a rip-detail folder is refused before any transcription:
	// its one file is mid-book, and every stand-in names the whole work.
	if j.ripFolderPartRow() {
		return CandidateSearchQuery{SkipKind: SkipKindSiblingPart}
	}
	if t := j.usableTitle(book.TranscribedTitle); t != "" {
		return CandidateSearchQuery{Title: t, Source: SearchQuerySourceTranscribedTitle,
			Author: trimmed(book.TranscribedAuthor), Usable: true}
	}
	present := j.presentFiles()
	if len(present) > 0 {
		if t := j.usableTitle(present[0].TranscribedTitle); t != "" {
			return CandidateSearchQuery{Title: t, Source: SearchQuerySourceFileTranscribedText,
				Author: trimmed(present[0].TranscribedAuthor), Usable: true}
		}
	}
	t, refused := j.folderTitle(book.FilePath)
	if v := j.withVolume(t); v != "" {
		return CandidateSearchQuery{Title: v, Source: SearchQuerySourceFolderVolume, Usable: true}
	}
	if t != "" {
		return CandidateSearchQuery{Title: t, Source: SearchQuerySourceFolderTitle, Usable: true}
	}
	if refused {
		return CandidateSearchQuery{SkipKind: SkipKindSiblingPart}
	}
	return CandidateSearchQuery{}
}

// lastFirstRe is a "Last, First" person folder ("Example, Jane").
var lastFirstRe = regexp.MustCompile(`^\p{Lu}[\pL'’-]+,\s+\p{Lu}[\pL.'’ -]*$`)

// climbPoisonedFolder returns the folder above path's work folder when that
// work folder carries one of the system's placeholder titles ("read by
// narrator", "Unknown Title"): the organizer once named a book's folder from
// its bad title, so the folder is as junk as the title, and the one above it
// names the book (".../Glass Orchard/read by narrator/read by
// narrator.mp3"). One level only, as maintenance.deriveJunkTitleReplacement
// climbs: further up is the author or a library root. A folder's leading
// dash ("- The Quiet Field", an empty field the template dropped) is
// trimmed. A person's folder above ("Example, Jane", or a name the
// authority lists know) is no title, and the caller then has none.
func (j *titleJudge) climbPoisonedFolder(path string) (string, bool) {
	p := filepath.ToSlash(strings.TrimSpace(path))
	dir := p
	if metadata.IsFileExt(filepath.Ext(p)) {
		dir = filepath.Dir(p)
	}
	if !authorname.IsPlaceholderTitle(filepath.Base(dir)) {
		return "", false
	}
	t, ok := metadata.WorkFolderTitle(filepath.Dir(dir))
	t = strings.TrimSpace(strings.TrimLeft(t, "-–— "))
	if !ok || t == "" || authorname.IsPlaceholderTitle(t) || authorname.IsPlaceholderAuthor(t) {
		return "", false
	}
	if lastFirstRe.MatchString(t) || (j.files != nil && j.knownPerson(t)) {
		return "", false
	}
	return t, true
}

// ownTitle returns the book's own title to search by and true, or false when
// it is unsearchable. Rip details are cleaned off first (metadata.StripRipJunk);
// the caller has already refused a part row (partRowRefused).
func (j *titleJudge) ownTitle(title string) (string, bool) {
	if cleaned, had := metadata.StripRipJunk(title); had {
		if !hasLetterRe.MatchString(cleaned) || j.unsearchable(cleaned) {
			return "", false
		}
		return cleaned, true
	}
	if j.unsearchable(title) {
		return "", false
	}
	return title, true
}

// hasLetterRe: a title must hold a letter to be one.
var hasLetterRe = regexp.MustCompile(`\pL`)

// titleJudge decides whether a title is worth searching for one book. Most
// of that is metadata.IsUnsearchableTitle, which needs nothing but the text.
// A section heading in words or a roman numeral, or a front-matter name
// ("Book Two", "Prologue"; metadata.IsSectionHeadingTitle), is also some real
// book's title, so it is refused only when the book's files corroborate that
// it names a part (headingCorroborated). The files are read at most once,
// and only when a title needs them or a file-level fallback is reached.
type titleJudge struct {
	files    SearchQueryReader
	book     *database.Book
	bookID   string
	bookPath string
	loaded   bool
	present  []database.BookFile
	// authorsLoaded/authors: the book's live author names plus its snapshot
	// Book.Author, read once and only when a heading reaches the folder test.
	authorsLoaded bool
	authorsErr    error
	authors       []string
	// siblingsLoaded/siblings: the other live rows directly in this
	// single-file row's folder (siblingPaths), read once and only when a
	// title's shape needs them.
	siblingsLoaded bool
	siblings       []string
	// siblingsFailed: the folder listing failed, so neither its siblings
	// nor any cousins are evidence.
	siblingsFailed bool
	// cousinsLoaded/cousins: for a folder-wrapped row with no siblings, one
	// row per other wrapped folder beside its own (cousinPaths), read once
	// and only when a title's shape needs them.
	cousinsLoaded bool
	cousins       []string
	// memo shares folder listings and the import-root set across rows; nil
	// lists through files directly.
	memo *FolderMemo
	// personMemo caches namesAPerson's authority answers for this book.
	personMemo map[string]bool
	// rootsLoaded/roots: the import-root set read from files, once, when
	// there is no memo (titleJudge.importRoots).
	rootsLoaded bool
	roots       map[string]bool
}

// SearchQueryReader is what ResolveCandidateSearchQueryMemo reads: the book's
// files (fallback titles, heading corroboration), its authors (a folder
// named for the author is not a work folder) and the other book rows in its
// folder (a file of a set filed as separate rows; titleJudge.siblingPaths),
// and the import paths (a folder that is an import root is never listed;
// titleJudge.isRootDir), and the authority lists (authority.Reader: a title
// that is a known person's name is no title; titleJudge.namesAPerson).
type SearchQueryReader interface {
	BookFilesGetter
	database.BookAuthorReader
	database.BookDirLister
	authority.Reader
}

// presentFiles returns the book's present files in play order
// (sortByPosition). A GetBookFiles error is treated as "no file rows": the
// file-level steps are skipped and a heading is not corroborated, so it is
// searched as-is -- a real title is never refused on a read fault.
func (j *titleJudge) presentFiles() []database.BookFile {
	if j.loaded {
		return j.present
	}
	j.loaded = true
	if j.files == nil {
		return nil
	}
	present, err := presentFilesInPlayOrder(j.files, j.bookID)
	if err != nil {
		return nil
	}
	j.present = present
	return j.present
}

// presentFilesInPlayOrder reads bookID's book_file rows and returns the
// present ones in play order (sortByPosition).
func presentFilesInPlayOrder(files BookFilesGetter, bookID string) ([]database.BookFile, error) {
	bookFiles, err := files.GetBookFiles(bookID)
	if err != nil {
		return nil, err
	}
	var present []database.BookFile
	for i := range bookFiles {
		if !bookFiles[i].Missing {
			present = append(present, bookFiles[i])
		}
	}
	sortByPosition(present)
	return present, nil
}

// FirstPresentFilePath returns the path of bookID's first present file in
// play order (lowest disc, then track; the file ResolveCandidateSearchQueryMemo
// takes a file-level transcription and a folder title from), or "" when the
// book has none. The certainty gate reads the book's work folder from it
// (applygate.TranscribedSearch.FirstFilePath): a multi-file book's own
// FilePath is a directory.
func FirstPresentFilePath(files BookFilesGetter, bookID string) (string, error) {
	if files == nil {
		return "", nil
	}
	present, err := presentFilesInPlayOrder(files, bookID)
	if err != nil || len(present) == 0 {
		return "", err
	}
	return present[0].FilePath, nil
}

// unsearchable reports whether t is no title to search this book by.
func (j *titleJudge) unsearchable(t string) bool {
	if metadata.IsUnsearchableTitle(t) || j.namesAPerson(t) {
		return true
	}
	return metadata.IsSectionHeadingTitle(t) && headingCorroborated(j.presentFiles(), j.bookPath, t, j.bookAuthors)
}

// slugSepRe joins the words of a slug ("brandon_sanderson", "Brandon-Sanderson").
var slugSepRe = regexp.MustCompile(`[_\-.]+`)

// namesAPerson reports whether t is a person's name rather than a title: the
// organizer or a tagger put the author (or narrator) in the title field
// ("Brandon Sanderson", "brandon_sanderson"). Searching a catalog by a name
// answers with that person's books in catalog order, never this one, so the
// title is refused and the transcribed title or the folder stands in.
//
// Three things must hold:
//   - the name, or its de-slugged form, is person-shaped
//     (metadata.LooksLikeAuthorSegment, two or more words, no digits);
//   - the authority lists (internal/authority) know it as an author or a
//     narrator;
//   - it names one of the book's own people (its live authors, its snapshot
//     author or its narrator; authorjunk.SamePersonName), or the book has no
//     real author at all.
//
// The last leg keeps a biography titled by its subject searchable: "Ada
// Penn" by Gene Holt is a book about a known writer, not a misfiled credit.
// Shape alone is never enough either -- "Hammer Fall Rising" reads like a
// name -- and a title equal to a junk AUTHOR ("Hammer Fall Rising" by
// "Hammer Fall Rising", with no authority entry) is the author's problem,
// which the search drops (metafetch resolveSearchInputs). A read fault is no
// evidence: the title is searched as written.
func (j *titleJudge) namesAPerson(t string) bool {
	if j.files == nil {
		return false
	}
	name, shaped := personShapedName(t)
	if !shaped {
		return false
	}
	if j.personMemo == nil {
		j.personMemo = map[string]bool{}
	}
	if v, ok := j.personMemo[name]; ok {
		return v
	}
	verdict := j.knownPerson(name) && j.namesOwnPersonOrNoAuthor(name)
	j.personMemo[name] = verdict
	return verdict
}

// personShapedName returns t with a slug's separators read as spaces, and
// whether the result is shaped like a person's name: two or more words, no
// digits, each capitalised (metadata.LooksLikeAuthorSegment).
func personShapedName(t string) (string, bool) {
	name := strings.TrimSpace(t)
	if !strings.Contains(name, " ") && slugSepRe.MatchString(name) {
		name = strings.Join(strings.Fields(slugSepRe.ReplaceAllString(name, " ")), " ")
	}
	if strings.ContainsAny(name, "0123456789") || len(strings.Fields(name)) < 2 ||
		!metadata.LooksLikeAuthorSegment(titleCaseIfLower(name)) {
		return name, false
	}
	return name, true
}

// folderStandInForPersonTitle returns the work folder's name to search by
// instead of title t, when t is a person's name or the book's own author and
// the folder offers a real title (the census bucket "author equals title").
// t is a person's name when it is person-shaped (or "Last, First") and the
// authority lists know it as an author or narrator (whether or not it is one
// of THIS book's people: a title that is another person's name is the
// folder's to correct too); it is the book's author when it names one of the
// book's LIVE authors (database.LiveBookAuthorNames, never the Book.Author
// snapshot, which can hold a junk credit the search drops).
//
// No stand-in when the folder offers no title, is the title itself, or is
// itself a person ("Last, First", a known person, a live author): then the
// title stays the question. A part row never gets here (partRowRefused).
// metadata_fetch.folder_parse_person_title off switches the whole variant off.
//
// The candidate pass runs this for every book, so a book it cannot change
// costs nothing, and the checks run cheapest first: the string test that the
// folder of the book's own path already names the title (almost every book;
// one titled like its author goes on, as the folder above may name it:
// climbEmptyFolder);
// the setting; the string test that the title could be a person at all
// (person-shaped, "Last, First", or the row's own author snapshot); and only
// then the reads -- the book's files, the authority lists, the book's authors.
func (j *titleJudge) folderStandInForPersonTitle(t, bookPath string) (string, bool) {
	if j.files == nil || j.book == nil {
		return "", false
	}
	snapshotAuthor := j.book.Author != nil && authorjunk.SamePersonName(j.book.Author.Name, t)
	if wf, ok := metadata.WorkFolderTitle(bookPath); ok && authorjunk.FoldKey(wf) == authorjunk.FoldKey(t) && !snapshotAuthor {
		return "", false
	}
	if !config.Snapshot().MetadataFetch.FolderParsePersonTitle {
		return "", false
	}
	_, shaped := personShapedName(t)
	if !shaped && !snapshotAuthor && !lastFirstRe.MatchString(strings.TrimSpace(t)) {
		return "", false
	}
	ft, _ := j.folderTitle(bookPath)
	if ft == "" || authorjunk.FoldKey(ft) == authorjunk.FoldKey(t) {
		return "", false
	}
	live, err := database.LiveBookAuthorNames(j.files, j.book)
	if err != nil {
		return "", false // a read fault is no evidence: the title is searched
	}
	namesLive := func(name string) bool {
		for _, a := range live {
			if authorjunk.SamePersonName(a, name) {
				return true
			}
		}
		return false
	}
	isPerson := func(name string) bool {
		if shaped, ok := personShapedName(name); ok && j.knownPerson(shaped) {
			return true
		}
		return lastFirstRe.MatchString(strings.TrimSpace(name))
	}
	// The title must be a person (or the book's author), and the folder must
	// not be.
	if (!namesLive(t) && !isPerson(t)) || namesLive(ft) || isPerson(ft) {
		return "", false
	}
	return ft, true
}

// knownPerson reports whether the authority lists know name as an author or
// a narrator.
func (j *titleJudge) knownPerson(name string) bool {
	idx := authority.NewIndex(j.files)
	if ok, err := idx.IsKnownPerson(name, authority.RoleAuthor); err == nil && ok {
		return true
	}
	ok, err := idx.IsKnownPerson(name, authority.RoleNarrator)
	return err == nil && ok
}

// namesOwnPersonOrNoAuthor reports whether name is one of the book's own
// people, or the book has no real author (none, or only a placeholder). An
// author read fault answers false: the title is searched.
func (j *titleJudge) namesOwnPersonOrNoAuthor(name string) bool {
	authors, err := j.bookAuthors()
	if err != nil {
		return false
	}
	real := 0
	for _, a := range authors {
		if strings.TrimSpace(a) == "" || authorname.IsPlaceholderAuthor(a) {
			continue
		}
		real++
		if authorjunk.SamePersonName(a, name) {
			return true
		}
	}
	if j.book != nil && j.book.Narrator != nil && authorjunk.SamePersonName(*j.book.Narrator, name) {
		return true
	}
	return real == 0
}

// titleCaseIfLower capitalises each word of an all-lower-case slug, so the
// person-shape test (capitalised words) reads "brandon sanderson" as it reads
// "Brandon Sanderson".
func titleCaseIfLower(s string) string {
	if strings.ToLower(s) != s {
		return s
	}
	words := strings.Fields(s)
	for i, w := range words {
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(words, " ")
}

// bookAuthors returns the book's live author names (database.LiveBookAuthorNames)
// plus its snapshot Book.Author name, read at most once.
func (j *titleJudge) bookAuthors() ([]string, error) {
	if j.authorsLoaded {
		return j.authors, j.authorsErr
	}
	j.authorsLoaded = true
	if j.files == nil || j.book == nil {
		return nil, nil
	}
	live, err := database.LiveBookAuthorNames(j.files, j.book)
	if err != nil {
		j.authorsErr = err
		return nil, err
	}
	j.authors = live
	if j.book.Author != nil && strings.TrimSpace(j.book.Author.Name) != "" {
		j.authors = append(j.authors, j.book.Author.Name)
	}
	return j.authors, nil
}

// headingCorroborated reports whether a book's files say a section-heading
// title names a part of something rather than a whole book. Two facts count:
//
//   - a present file's own Title tag is the title: a chapter file's tag
//     promoted to the book ("Chapter One" on a book whose files are tagged
//     "Chapter One", "Book Two");
//   - the book's work folder (metadata.WorkFolderTitle, from the first present
//     file, else the book's own path) names something else: "Prologue" in
//     ".../Paolini/Eldest/" is Eldest's prologue.
//
// The number of files is NOT evidence: a multi-file "Act One" or "Forward"
// in a folder of that name is a real book in chapters. A work folder that
// names nothing (a placeholder or chapter folder, metadata.IsUnsearchableTitle)
// is no evidence either way, and neither is a folder named for one of the
// book's authors (authorjunk.SamePersonName): ".../Anne Roiphe/Epilogue.m4b"
// is a book called Epilogue filed under its author, whenever the author
// folder's own parent is not one of the generic roots WorkFolderTitle already
// skips.
//
// authors is called only when the folder test is reached, so a file-tag
// answer never waits on, or is lost to, an author read. An author read fault
// leaves the folder unproven -- no evidence -- so the title is searched
// as-is: a real title is never refused on a read fault.
func headingCorroborated(present []database.BookFile, bookPath, title string, authors func() ([]string, error)) bool {
	t := normTitle(title)
	for _, f := range present {
		if normTitle(f.Title) == t {
			return true
		}
	}
	path := bookPath
	if len(present) > 0 {
		path = present[0].FilePath
	}
	folder, ok := metadata.WorkFolderTitle(path)
	if !ok || metadata.IsUnsearchableTitle(folder) {
		return false
	}
	nf := normTitle(folder)
	if nf == t {
		return false
	}
	names, err := authors()
	if err != nil {
		return false
	}
	for _, a := range names {
		if authorjunk.SamePersonName(a, folder) {
			return false
		}
	}
	return true
}

// normTitle lowercases a title and collapses its whitespace.
func normTitle(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

// sortByPosition orders a book's files as they play: disc, then track, then
// path. A file with no disc or track number sorts as 0 (first), where a
// single-file book's only file belongs. Stable, so equal positions keep the
// store's order.
func sortByPosition(files []database.BookFile) {
	database.SortBookFilesForPlay(files)
}

// trimmed dereferences p and trims it, "" for nil.
func trimmed(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

// usableTitle returns the trimmed title, or "" when it is absent or itself
// unsearchable for this book (titleJudge.unsearchable: a lone "Prologue"
// transcription on a single-file book is still a usable stand-in).
func (j *titleJudge) usableTitle(p *string) string {
	if p == nil {
		return ""
	}
	t, ok := j.ownTitle(strings.TrimSpace(*p))
	if !ok {
		return ""
	}
	return t
}

// folderTitle returns the work folder's name for a book with no title of its
// own, or "": metadata.WorkFolderTitle of the first present file's path, then
// of the book's own path (a directory for a multi-file book). The organizer
// files such books under "Unknown Title" folders, so the answer is run back
// through titleJudge.unsearchable. A folder name carrying rip details
// ("2002 - Neil Gaiman - American Gods [64k 20;57;42 577MB]") is cleaned
// (metadata.StripRipJunk). A folder that only repeats a position or the
// author gives way to the one above it (climbEmptyFolder). No folder is
// offered when this row is one file of several rows in a rip-detail folder;
// refused is then true when the row is a part by duration (ripShapePart).
func (j *titleJudge) folderTitle(bookPath string) (title string, refused bool) {
	var paths []string
	if present := j.presentFiles(); len(present) > 0 {
		paths = append(paths, present[0].FilePath)
	}
	paths = append(paths, bookPath)
	for _, p := range paths {
		t, ok := metadata.WorkFolderTitle(p)
		if ok && authorname.IsPlaceholderTitle(t) {
			t, ok = j.climbPoisonedFolder(p)
		} else if ok {
			if up, climbed := j.climbEmptyFolder(p, t); climbed {
				t = up
			}
		}
		if !ok {
			continue
		}
		if _, had := metadata.StripRipJunk(t); had && j.isPartRow() {
			// The folder names the set, not this row: never offered. It is
			// a sibling-part skip only when the row is a part by duration
			// (ripShapePart); a whole book there (a box set's 10 h file)
			// is just untitled.
			return "", j.ripShapePart()
		}
		if t, ok := j.ownTitle(t); ok {
			return t, false
		}
	}
	return "", false
}

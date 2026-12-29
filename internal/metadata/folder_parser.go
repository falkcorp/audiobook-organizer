// file: internal/metadata/folder_parser.go
// guid: f1e2d3c4-b5a6-7890-abcd-ef1234567890

package metadata

import (
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/falkcorp/audiobook-organizer/internal/authorjunk"
	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
)

// folderParserLog is the folder parser's logger. The path it parses is
// caller-chosen (the folder import takes it from a request), so its lines go
// through logger.Logger and not log/slog, and every value that comes from the
// path is wrapped in logger.SanitizeLogValue as well.
var folderParserLog = logger.New("folder-parser")

// FieldConfidence describes how confident we are about a parsed field.
type FieldConfidence int

const (
	// ConfidenceNone means the field was not found.
	ConfidenceNone FieldConfidence = 0
	// ConfidenceLow means the field was guessed from a weak signal.
	ConfidenceLow FieldConfidence = 1
	// ConfidenceMedium means the field was found in a plausible location.
	ConfidenceMedium FieldConfidence = 2
	// ConfidenceHigh means the field was found with a strong structural pattern.
	ConfidenceHigh FieldConfidence = 3
)

// FolderMetadata holds metadata parsed from the directory hierarchy.
type FolderMetadata struct {
	Authors        []string // Split on " & " and "; "
	SeriesName     string
	SeriesPosition int // 0 if not found
	Title          string
	Narrator       string
	AuthorConf     FieldConfidence
	SeriesConf     FieldConfidence
	TitleConf      FieldConfidence
	NarratorConf   FieldConfidence

	// frozenNames keeps LegacyFolderParse on the author shape of its time,
	// which knew only words starting with A to Z.
	frozenNames bool
}

// folderAuthor is looksLikeFolderAuthor for the parse fm belongs to.
func (fm *FolderMetadata) folderAuthor(s string) bool {
	return looksLikeFolderAuthor(s) && (!fm.frozenNames || looksLikeLatinAuthorSegment(s))
}

// Precompiled patterns — package-level to avoid per-call recompilation.
var (
	// Matches "(Series Name NN)" or "(Series Name, Book NN)" at start of a folder segment.
	// Examples:
	//   (Long Earth 05)
	//   (Discworld, Book 1)
	//   (Wheel of Time 14)
	reSeriesPrefix = regexp.MustCompile(`(?i)^\(([^)]+?)\s+(\d+(?:\.\d+)?)\)`)

	// Matches "(Series Name)" with no number — series only, no position.
	reSeriesNoNum = regexp.MustCompile(`(?i)^\(([^)]+?)\)`)

	// Matches narrator patterns at end of a path segment.
	// Examples:
	//   read by Michael Fenton Stevens
	//   narrated by John Smith
	//   narrator: Jane Doe
	reNarratorSuffix = regexp.MustCompile(
		`(?i)(?:[-–,]\s*)?(?:read\s+by|narrated\s+by|narrator[:\s]+)\s*(.+)$`,
	)

	// Matches a plain "Part N of M" filename (case-insensitive).
	// Used to detect whether a filename is a useless part number.
	rePartOfN = regexp.MustCompile(`(?i)^\d+\s+part\s+\d+\s+of\s+\d+`)

	// Matches leading track numbers: "01 ", "001 ", "01. ", "01 - ".
	reLeadingTrackNum = regexp.MustCompile(`^\d{1,3}(?:\.|-)?\s+`)
)

// narratorCreditRe is a narrator credit that stands on its own at the end of a
// name: at its start, or set off by a dash, a comma or a bracket. "The Book
// Read by Everyone" is a title.
var narratorCreditRe = regexp.MustCompile(`(?i)(?:^|\s*[-–—,_(\[]\s*)(?:read|narrated)\s+by[\s:]+([^()\[\]]+?)\s*[)\]]?\s*$`)

// SplitNarratorCredit takes a trailing narrator credit off a file name or a
// title: "Dune - Frank Herbert - read by Scott Brick" is "Dune - Frank Herbert"
// and "Scott Brick". rest is "" when the credit is all there is. narrator is ""
// when the credit names nobody: "read by the author", or the placeholder an
// unfilled naming pattern leaves ("read by narrator").
func SplitNarratorCredit(name string) (rest, narrator string, ok bool) {
	m := narratorCreditRe.FindStringSubmatchIndex(name)
	if m == nil {
		return name, "", false
	}
	narrator = cleanNarratorValue(strings.TrimSpace(name[m[2]:m[3]]))
	switch strings.ToLower(narrator) {
	case "narrator", "unknown", "unknown narrator", "author", "the author":
		narrator = ""
	}
	return strings.TrimSpace(name[:m[0]]), narrator, true
}

// ExtractMetadataFromFolderWith parses a directory path hierarchy to extract book metadata.
// dirPath should be the directory containing the audio files (or the audio file path itself;
// the function will walk up the path components).
//
// Example path:
//
//	/mnt/bigdata/books/Terry Pratchett & Stephen Baxter/(Long Earth 05) The Long Cosmos/
//	  (Long Earth 05) The Long Cosmos - Terry Pratchett & Stephen Baxter - read by Michael Fenton Stevens/
//
// evidence carries person and series evidence for the title shapes
// (ParseBookName): the authority lists (IsKnownAuthor), the library's author
// rows (IsAuthorRow) and series rows (IsKnownSeries). They decide whether a
// segment repeating its folder's name ("Brandon Sanderson - Elantris" in
// "Brandon Sanderson/") is the author or the series
// (NameEvidence.folderLeadKind). Path and FolderName are set here.
//
// Returns FolderMetadata with best-effort values and per-field confidence scores.
func ExtractMetadataFromFolderWith(dirPath string, evidence NameEvidence) (*FolderMetadata, error) {
	// Normalise: if dirPath points to a file, use its parent directory.
	// We operate on path components, not the filesystem.
	segments := splitPathSegments(dirPath)

	fm := &FolderMetadata{}
	folderParserLog.Debug("folder_parser parsing path segments for %s: %d segments", logger.SanitizeLogValue(dirPath), len(segments))

	// Walk segments from innermost outward. The innermost segment (segments[last])
	// is the deepest directory (closest to the files); outermost is the root.
	//
	// Convention observed in well-organised audiobook libraries:
	//   segments[-1]: narrator detail dir  e.g. "Title - Author - read by Narrator"
	//   segments[-2]: series + title dir   e.g. "(Series NN) Title"
	//   segments[-3]: author dir           e.g. "First Last & Co Author"

	n := len(segments)
	if n == 0 {
		return fm, nil
	}

	// The title shapes (ParseBookName) may check a segment against the
	// author-shaped folders above it, and read any author-shaped trailing
	// segment as the "<title> - <author>" folder convention.
	ev := evidence
	ev.Path, ev.FolderName = dirPath, true

	// --- Pass 1: scan innermost segment for narrator and full metadata ---
	innermost := segments[n-1]
	parseInnermostSegment(innermost, fm, ev)

	// --- Pass 2: scan second-from-innermost for series + title ---
	if n >= 2 {
		parseSeriesTitleSegment(segments[n-2], fm, ev)
	}

	// --- Pass 3: scan further-out segments for author ---
	// Try up to 3 levels out from innermost.
	for i := n - 3; i >= 0 && i >= n-5; i-- {
		seg := segments[i]
		if tryParseAuthorSegment(seg, fm) {
			break
		}
		// A segment that is author-SHAPED but work-NAMED ("The Stormlight
		// Archive") is a SERIES folder. Record it, then look exactly ONE step
		// further out: in the common "<author>/<series>/<title>/<disc>" layout
		// that is the author ("Stephen King/The Dark Tower/The Gunslinger/
		// Disc 1"), and it is the only author source for an untagged book. It
		// is accepted only when person-shaped AND not a genre or container
		// folder, because "/mnt/Science Fiction/The Stormlight Archive/..." has
		// the same shape and walking on unchecked credited "Science Fiction".
		// The walk stops after that step whatever it finds.
		if looksLikeAuthorSegment(seg) && personname.LooksLikeWorkTitle(seg) {
			if fm.SeriesConf == ConfidenceNone {
				fm.SeriesName = seg
				fm.SeriesConf = ConfidenceLow
			}
			if i-1 >= 0 {
				outer := strings.TrimSpace(segments[i-1])
				if looksLikeFolderAuthor(outer) {
					fm.Authors = splitMultipleAuthors(outer)
					fm.AuthorConf = ConfidenceMedium
				}
			}
			break
		}
	}

	// --- Pass 4: if author still not found, try the innermost segment's dash-split ---
	// Not when the segment leads with its series folder's name ("Jack
	// Reacher/Jack Reacher - Killing Floor"): its last field is the title,
	// however person-shaped.
	if fm.AuthorConf == ConfidenceNone && fm.Title != "" && !ParseBookName(innermost, ev).Has(ShapeLeadingFolder) {
		tryExtractAuthorFromDashSplit(innermost, fm)
	}

	folderParserLog.Debug("folder_parser result: authors=%s series=%s seriesPos=%d title=%s narrator=%s",
		logger.SanitizeLogValue(strings.Join(fm.Authors, "; ")), logger.SanitizeLogValue(fm.SeriesName), fm.SeriesPosition,
		logger.SanitizeLogValue(fm.Title), logger.SanitizeLogValue(fm.Narrator))
	return fm, nil
}

// splitPathSegments splits a path into its directory components, filtering empty strings
// and common library root names that would never be author/title/series.
func splitPathSegments(path string) []string {
	// Normalise separators
	path = filepath.ToSlash(path)
	parts := strings.Split(path, "/")

	// Filter noise
	skipSegments := map[string]bool{
		// The organizer's own placeholder directory. Without this entry the
		// layout the organizer ITSELF writes -- <root>/Unknown Author/<title>/
		// -- reads the placeholder back as a real author, and this parser hands
		// it out at ConfidenceHigh. Nothing downstream catches it: scanner.go
		// assigns bm.PrimaryAuthor() to book.Author, whose recovery guard is
		// `Author == ""`, so a non-empty placeholder SKIPS the guard whose
		// defer would have cleared it, and resolveAuthorIDs then creates or
		// attaches a real "Unknown Author" row.
		//
		// This parser was missed when the same guard was added to the two
		// parsers now in internal/authorname -- three copies, not two. Measured
		// 2026-09-01 by driving ExtractMetadataFromFolder (since deleted) over organizer-layout
		// paths; see folder_parser_placeholder_test.go.
		strings.ToLower(authorname.Placeholder): true,

		"":                    true,
		".":                   true,
		"audiobooks":          true,
		"audiobook":           true,
		"books":               true,
		"library":             true,
		"media":               true,
		"audio":               true,
		"imports":             true,
		"import":              true,
		"downloads":           true,
		"organized":           true,
		"newbooks":            true,
		"collection":          true,
		"mnt":                 true,
		"bigdata":             true,
		"audiobook-organizer": true,
	}

	var segs []string
	for _, p := range parts {
		lower := strings.ToLower(strings.TrimSpace(p))
		if !skipSegments[lower] && p != "" {
			segs = append(segs, p)
		}
	}
	return segs
}

// parseInnermostSegment extracts narrator (and optionally title/author) from the
// deepest directory name. The innermost dir often has the pattern:
//
//	"Title - Author - read by Narrator"
//	"(Series NN) Title - Author - read by Narrator"
func parseInnermostSegment(seg string, fm *FolderMetadata, ev NameEvidence) {
	// Extract narrator first, then work on the remainder.
	remainder := seg
	if m := reNarratorSuffix.FindStringSubmatchIndex(seg); m != nil {
		narratorRaw := strings.TrimSpace(seg[m[2]:m[3]])
		fm.Narrator = cleanNarratorValue(narratorRaw)
		fm.NarratorConf = ConfidenceHigh
		// Strip narrator portion from remainder for further parsing.
		remainder = strings.TrimSpace(seg[:m[0]])
		remainder = strings.TrimSuffix(remainder, " -")
		remainder = strings.TrimSuffix(remainder, "-")
		remainder = strings.TrimSpace(remainder)
	}

	// If title not yet set, try to parse series+title from remainder.
	if fm.TitleConf == ConfidenceNone {
		parseSeriesTitleSegment(remainder, fm, ev)
	}
}

// parseSeriesTitleSegment parses a segment that typically looks like:
//
//	"(Long Earth 05) The Long Cosmos"
//	"(Discworld, Book 01) Guards! Guards!"
//	"The Long Cosmos"           ← no series prefix
//
// It sets fm.SeriesName, fm.SeriesPosition, fm.Title, and their confidences.
// The title part is read by ParseBookName, the parser the metadata search
// uses too: rip details, a leading release year ("2018 - Blueshift"), an
// author segment, a series slot ("Discworld 24 - The Fifth Elephant") and a
// track suffix ("... - 01") are removed, and a trailing author-shaped segment
// is the author (ev.FolderName). Until 2026-10-05 the title was
// the text before the FIRST " - " (stripTrailingDashAuthor), so "2018 -
// Blueshift" was titled "2018" and "Discworld 24 - The Fifth Elephant - 01"
// "Discworld 24".
func parseSeriesTitleSegment(seg string, fm *FolderMetadata, ev NameEvidence) {
	seg = strings.TrimSpace(seg)
	if seg == "" {
		return
	}

	// Try "(Series NN) Title" pattern.
	if m := reSeriesPrefix.FindStringSubmatchIndex(seg); m != nil {
		rawSeries := strings.TrimSpace(seg[m[2]:m[3]])
		rawPos := strings.TrimSpace(seg[m[4]:m[5]])
		pos, _ := strconv.Atoi(strings.Split(rawPos, ".")[0]) // handle "05.1" -> 5
		titlePart := strings.TrimSpace(seg[m[1]:])            // everything after the "(…)" prefix

		// Title may repeat the series prefix; strip it.
		if strings.HasPrefix(strings.ToLower(titlePart), strings.ToLower(rawSeries)) {
			titlePart = strings.TrimSpace(titlePart[len(rawSeries):])
			titlePart = strings.TrimPrefix(titlePart, ",")
			titlePart = strings.TrimSpace(titlePart)
		}

		if fm.SeriesConf < ConfidenceHigh {
			fm.SeriesName = rawSeries
			fm.SeriesPosition = pos
			fm.SeriesConf = ConfidenceHigh
		}
		if fm.TitleConf < ConfidenceMedium && titlePart != "" {
			fm.Title = folderBookName(titlePart, fm, ev)
			fm.TitleConf = ConfidenceMedium
		}
		return
	}

	// Try "(Series Name)" with no number.
	if m := reSeriesNoNum.FindStringSubmatchIndex(seg); m != nil {
		rawSeries := strings.TrimSpace(seg[m[2]:m[3]])
		titlePart := strings.TrimSpace(seg[m[1]:])
		if fm.SeriesConf < ConfidenceMedium {
			fm.SeriesName = rawSeries
			fm.SeriesConf = ConfidenceMedium
		}
		if fm.TitleConf < ConfidenceLow && titlePart != "" {
			fm.Title = folderBookName(titlePart, fm, ev)
			fm.TitleConf = ConfidenceLow
		}
		return
	}

	// No series prefix — the segment itself may be the title.
	if fm.TitleConf < ConfidenceLow {
		if titleCandidate := folderBookName(seg, fm, ev); titleCandidate != "" {
			fm.Title = titleCandidate
			fm.TitleConf = ConfidenceLow
		}
	}
}

// folderBookName reads a folder segment's title part with ParseBookName and
// returns the book's own name. A series slot it reads ("Discworld 24 - The
// Fifth Elephant") fills the series when nothing better has, and a credit it
// reads (a leading author segment named by an ancestor folder, a trailing
// author-shaped one) fills the author at medium confidence when no author
// was found yet -- the outer author folder, read later at high confidence,
// still wins.
func folderBookName(s string, fm *FolderMetadata, ev NameEvidence) string {
	b := ParseBookName(s, ev)
	if b.Series != "" && b.Position != "" && fm.SeriesConf < ConfidenceMedium {
		if pos, err := strconv.Atoi(strings.Split(b.Position, ".")[0]); err == nil {
			fm.SeriesName = b.Series
			fm.SeriesPosition = pos
			fm.SeriesConf = ConfidenceMedium
		}
	} else if b.Series != "" && b.Position == "" && b.Has(ShapeLeadingAuthor) && fm.SeriesConf < ConfidenceLow {
		// "Agatha Christie - Poirot - The ABC Murders": the field between the
		// author and the title is the series, with no position.
		fm.SeriesName = b.Series
		fm.SeriesConf = ConfidenceLow
	}
	// A first field that only repeated an ancestor folder ("Star Wars/Star
	// Wars - Thrawn") is the series, with no position.
	if b.Series != "" && b.Position == "" && b.Has(ShapeLeadingFolder) && fm.SeriesConf == ConfidenceNone {
		fm.SeriesName = b.Series
		fm.SeriesConf = ConfidenceLow
	}
	if b.Author != "" && fm.AuthorConf == ConfidenceNone && looksLikeFolderAuthor(b.Author) {
		fm.Authors = splitMultipleAuthors(b.Author)
		fm.AuthorConf = ConfidenceMedium
	}
	if b.Narrator != "" && fm.NarratorConf == ConfidenceNone {
		fm.Narrator = cleanNarratorValue(b.Narrator)
		fm.NarratorConf = ConfidenceMedium
	}
	if b.Name != "" {
		return strings.TrimSpace(b.Name)
	}
	// "23 - The Example": a number in front of a name is the book's place in
	// its series, never its title. A year in front is already gone, and in
	// "300 - A LitRPG Adventure" the number is all the name there is.
	if num, rest, ok := strings.Cut(b.Title, " - "); ok {
		rest = strings.TrimSpace(rest)
		if m := bareNumberSegRe.FindStringSubmatch(strings.TrimSpace(num)); m != nil && bookNameLetterRe.MatchString(rest) &&
			!IsUnsearchableTitle(rest) && !authorjunk.IsGenreTagline(rest) {
			if pos, err := strconv.Atoi(strings.Split(m[1], ".")[0]); err == nil && fm.SeriesPosition == 0 {
				fm.SeriesPosition = pos
			}
			return folderBookName(rest, fm, ev)
		}
	}
	// No book name behind a slot: the folder convention "<title> - <more>"
	// keeps its first field, as before ParseBookName ("'Salem's Lot - 4" is
	// part 4 of 'Salem's Lot, "Dungeon World 2 - A Dungeon Core Experience"
	// ends in a tagline). The parse has already removed what a first field
	// must never be: a release year, an author, a placeholder.
	// Split at a spaced HYPHEN only, as that rule always did: an en or em
	// dash in a folder name ("His – Er ist der Meine") is the title's own.
	if head, _, ok := strings.Cut(b.Title, " - "); ok && strings.TrimSpace(head) != "" {
		return strings.TrimSpace(head)
	}
	return strings.TrimSpace(b.Title)
}

// tryParseAuthorSegment attempts to interpret a path segment as an author name.
// Returns true if an author was found and stored in fm.
//
// Author segments look like:
//
//	"Terry Pratchett"
//	"Terry Pratchett & Stephen Baxter"
//	"Tolkien, J. R. R."
func tryParseAuthorSegment(seg string, fm *FolderMetadata) bool {
	seg = strings.TrimSpace(seg)
	if seg == "" {
		return false
	}

	// Skip segments that look like titles (contain series prefix notation).
	if reSeriesPrefix.MatchString(seg) || reSeriesNoNum.MatchString(seg) {
		return false
	}

	// Skip segments that look like file listing noise.
	lower := strings.ToLower(seg)
	noiseWords := []string{"audiobooks", "audio books", "books", "library", "collection", "ebooks"}
	if slices.Contains(noiseWords, lower) {
		return false
	}

	// If segment contains " - ", the first part is likely the author in "Author - Title" patterns.
	if strings.Contains(seg, " - ") {
		parts := strings.SplitN(seg, " - ", 2)
		candidate := strings.TrimSpace(parts[0])
		if fm.folderAuthor(candidate) {
			fm.Authors = splitMultipleAuthors(candidate)
			fm.AuthorConf = ConfidenceMedium
			return true
		}
		return false
	}

	// Plain segment: treat whole thing as author if it looks like one.
	if fm.folderAuthor(seg) {
		fm.Authors = splitMultipleAuthors(seg)
		fm.AuthorConf = ConfidenceHigh
		return true
	}

	return false
}

// tryExtractAuthorFromDashSplit tries to find an author embedded in innermost segment
// using " - Author" patterns after narrator is already stripped.
func tryExtractAuthorFromDashSplit(seg string, fm *FolderMetadata) {
	// Remove narrator portion again if still present.
	if m := reNarratorSuffix.FindStringIndex(seg); m != nil {
		seg = strings.TrimSpace(seg[:m[0]])
	}

	parts := strings.Split(seg, " - ")
	// With "(Series) Title - Author - read by Narrator" → after stripping narrator:
	// "(Series) Title - Author"
	// parts = ["(Series) Title", "Author"]
	if len(parts) >= 2 {
		candidate := strings.TrimSpace(parts[len(parts)-1])
		if fm.folderAuthor(candidate) && fm.AuthorConf == ConfidenceNone {
			fm.Authors = splitMultipleAuthors(candidate)
			fm.AuthorConf = ConfidenceMedium
		}
	}
}

// Genre and container folder names are authorname.IsGenreFolder and
// authorname.IsGenericFolder, shared with the author-from-directory fallback so
// both refuse the same set.

// looksLikeFolderAuthor is the gate this parser's three author assignments
// use: author-SHAPED (looksLikeAuthorSegment) and not work-NAMED
// (personname.LooksLikeWorkTitle). The veto covers every accepting branch of
// the shape test, including its early " & ", "." and "," returns, which skip
// the word checks. In a <series>/<title>/<disc> layout the series folder sits
// where Pass 3 looks for the author, so "The Stormlight Archive" was taken as
// the author at HIGH confidence. It only removes authors; the wider predicate
// divergence from personname is still tracked in
// todo.d/20260901-folder-parser-shape-predicate-diverges.md.
//
// The veto is deliberately NOT inside looksLikeAuthorSegment: that function is
// exported as LooksLikeAuthorSegment to maintenance.author-path-link, which
// takes a shape-passing folder as a candidate and then classifies a
// leading-article name ("The Messenger") as suspect-non-person for owner
// review. Vetoing there would silently drop those rows from its report.
func looksLikeFolderAuthor(s string) bool {
	if authorname.IsGenreFolder(s) || authorname.IsGenericFolder(s) {
		// "/srv/Science Fiction/Mistborn/The Final Empire" credited the genre
		// folder at HIGH confidence on the ordinary walk, not only past a
		// series folder.
		return false
	}
	return looksLikeAuthorSegment(s) && !personname.LooksLikeWorkTitle(s)
}

// looksLikeAuthorSegment returns true when s looks like a person name or multi-author string.
// Accepts:
//
//	"Terry Pratchett"
//	"Terry Pratchett & Stephen Baxter"
//	"J. R. R. Tolkien"
//	"Tolkien, J. R. R."
//	"Émile Zola", "Александр Пушкин", "村上 春樹"
//
// A word that starts outside ASCII is read by the shared predicate
// (personname.LooksLikePersonName), which knows every script's letters.
func looksLikeAuthorSegment(s string) bool {
	return looksLikeLatinAuthorSegment(s) ||
		slices.ContainsFunc(strings.Fields(s), func(w string) bool { return w[0] >= utf8.RuneSelf }) && personname.LooksLikePersonName(s)
}

// looksLikeLatinAuthorSegment is looksLikeAuthorSegment for words that start
// with A to Z.
func looksLikeLatinAuthorSegment(s string) bool {
	if len(s) < 3 {
		return false
	}
	// Any multi-author " & " makes this very likely an author segment.
	if strings.Contains(s, " & ") {
		return true
	}
	// Has a period (initials pattern) and capital letters.
	if strings.Contains(s, ".") {
		upperCount := 0
		for _, r := range s {
			if r >= 'A' && r <= 'Z' {
				upperCount++
			}
		}
		if upperCount >= 2 {
			return true
		}
	}
	// 2-4 capitalised words (Firstname Lastname or Firstname Middle Lastname).
	words := strings.Fields(s)
	if len(words) < 2 || len(words) > 5 {
		return false
	}
	// Allow last-name-first: "Smith, John"
	if strings.Contains(s, ",") {
		return true
	}
	for _, w := range words {
		if len(w) == 0 {
			return false
		}
		if w[0] < 'A' || w[0] > 'Z' {
			return false
		}
	}
	return true
}

// htmlEntityRe matches an HTML entity ("&#169;", "&amp;") so its terminating
// semicolon can be protected from the author-separator split below. Splitting
// "&#169;2013 by HarperCollinsPublishers" on the raw ";" sheared it into an
// "&#169" author row (id 46583) — the entity's ";" is not a separator.
var htmlEntityRe = regexp.MustCompile(`&#?[a-zA-Z0-9]+;`)

// splitMultipleAuthors splits "Author A & Author B" or "Author A; Author B" into a slice.
// Each author is trimmed. Returns a slice with at least one element.
func splitMultipleAuthors(s string) []string {
	// Protect HTML-entity semicolons (see htmlEntityRe) with a sentinel that
	// cannot appear in tag text, split, then restore.
	const sentinel = "\x00"
	s = htmlEntityRe.ReplaceAllStringFunc(s, func(m string) string {
		return strings.TrimSuffix(m, ";") + sentinel
	})
	// Split on " & " first, then " and " (case-insensitive), then ";".
	var parts []string
	for chunk := range strings.SplitSeq(s, " & ") {
		for sub := range strings.SplitSeq(chunk, ";") {
			sub = strings.ReplaceAll(sub, sentinel, ";")
			trimmed := strings.TrimSpace(sub)
			if trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
	}
	if len(parts) == 0 {
		return []string{strings.TrimSpace(s)}
	}
	return parts
}

// cleanNarratorValue strips trailing noise from a narrator string such as
// trailing file extensions, parenthetical comments, or extraneous whitespace.
func cleanNarratorValue(s string) string {
	s = strings.TrimSpace(s)
	// Remove trailing parenthetical: "Michael Smith (unabridged)" → "Michael Smith"
	if idx := strings.LastIndex(s, "("); idx > 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s
}

// IsGenericPartFilename returns true when a filename is a useless part-number filename
// such as "01 Part 1 of 67.mp3" that carries no real metadata.
// Call this before deciding whether to attempt filename-based metadata extraction.
func IsGenericPartFilename(filename string) bool {
	base := strings.TrimSuffix(filepath.Base(filename), filepath.Ext(filename))
	base = strings.TrimSpace(base)
	return rePartOfN.MatchString(base) || isLeadingNumberOnly(base)
}

// isLeadingNumberOnly returns true when the filename, after stripping a leading
// track number, contains no alphabetical metadata (e.g. "01", "001 -", "02.").
func isLeadingNumberOnly(base string) bool {
	stripped := reLeadingTrackNum.ReplaceAllString(base, "")
	stripped = strings.TrimSpace(stripped)
	// If nothing left, or only a dash/underscore, it's a pure track number.
	for _, r := range stripped {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return false
		}
	}
	return true
}

// SplitPathSegments exposes splitPathSegments to other packages.
//
// maintenance.author-path-link derives an author from a book's stored path by
// walking the same segments this parser walks. It must see EXACTLY the segments
// the scanner's parser sees -- a second copy of the skip map would drift the
// moment either side gained a root -- so the op calls this rather than
// reimplementing the split. The op adds its own extra container roots on top of
// the result; they are deliberately NOT added to skipSegments here, because this
// map also feeds the scanner's import path and widening it would silently change
// how every future scan parses a path.
func SplitPathSegments(path string) []string { return splitPathSegments(path) }

// LooksLikeAuthorSegment exposes looksLikeAuthorSegment to other packages.
//
// This is the person-shape gate maintenance.author-path-link applies BEFORE any
// author-name lookup. Measured on 2026-09-19 over the whole library: without the
// gate, title and series directories match title-fragment author rows and 1,245
// books land in a bogus "ambiguous" bucket ("The Saga of Recluce" and "Of Fire
// and Night" both exist as author rows). Exported rather than copied for the same
// single-implementation reason as SplitPathSegments.
func LooksLikeAuthorSegment(s string) bool { return looksLikeAuthorSegment(s) }

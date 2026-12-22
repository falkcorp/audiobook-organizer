// file: internal/authorjunk/authorjunk.go
// guid: 66089e88-ec3d-459f-8aa3-dd39a204a1e1

// Package authorjunk answers "is this AUTHOR ROW a person, or something the
// importer filed in the author field that is not a person?" -- a series name
// ("Demon Cycle"), a character ("Harry Potter"), a genre ("Science Fiction"),
// a book title ("Before They Are Hanged"), a placeholder ("Unknown"), a
// publisher or studio ("GraphicAudio"), a narrator credit ("read by
// narrator") or other shrapnel ("Track01", "Book 1 (Unabridged)").
//
// It is the classifier behind the Repairs lane's junk-author fixer
// (internal/plugins/maintenance/junk_author_fixer.go). It holds no new
// heuristics where an existing one answers the question:
//
//   - personname.IsPlausibleAuthorName, the author-creation gate, already
//     refuses copyright shrapnel, story counts, era tags, edition markers,
//     "read by", timecodes, release-post sizes and hashtags, pure numbers, placeholders, structural labels and
//     positional artifacts. A row it refuses is junk by the system's own
//     definition; it only predates the gate.
//   - authorname.IsPlaceholderAuthor is the placeholder list dedup uses.
//   - personname.LooksLikePersonName / LooksLikeAuthorCredit are the shape
//     tests. A name that passes LooksLikeAuthorCredit as a LIST of people
//     ("Preston & Child") is never judged here: a composite belongs to the
//     author-split tooling.
//   - The collective words ("various", "anonymous") and the possessive /
//     all-caps-shout signals are maintenance.author-path-link's
//     authorPathLinkNonPersonRow signals, restated because that function is
//     unexported and deliberately op-local. Its leading-article signal is NOT
//     used as a verdict on its own: it holds "An Na", a real author.
//
// # Two strengths
//
// A STRONG verdict is decided by the name alone ("Book 1 (Unabridged)", "Demon
// Cycle", "GraphicAudio"). A WEAK verdict comes from library evidence -- the
// name is the title of another author's book, or the name of a series another
// author's books are in -- and is NOT enough on its own: the production series
// and title tables are themselves full of swapped fields (a series named
// "Brandon Sanderson", a book titled "Joe Abercrombie"), so a weak verdict is
// only acted on when the row's own books carry evidence of a different real
// author and none of them names this row. The fixer does that check; Classify
// only reports the strength.
//
// # Series-marker words, and why "saga" is conditional
//
// The series-marker list is the one PR #3610 measured for
// personname.workWords on 2026-09-28 (15,048 production author names; every
// person-shaped name carrying one of these words was a mis-filed work). It is
// duplicated here, not imported, because #3610 is not merged; once it is,
// SeriesMarker should call personname.HasSeriesMarker. "saga" is a real
// surname (Junichi Saga), so it counts only in a name that is not a two-word
// person shape ("Forest Kingdom Saga" is flagged, "Junichi Saga" is not).
package authorjunk

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// Class is the kind of non-person an author row is.
type Class string

// The classes. Their string values are the Repairs-row class names.
const (
	ClassNone        Class = ""
	ClassSeriesName  Class = "series_name"
	ClassWorkTitle   Class = "work_title"
	ClassCharacter   Class = "character"
	ClassGenre       Class = "genre"
	ClassPlaceholder Class = "placeholder"
	ClassPublisher   Class = "publisher_or_studio"
	ClassNarrator    Class = "narrator_credit"
	ClassOther       Class = "other_non_person"
)

// Classes lists every non-empty class in display order.
var Classes = []Class{ClassSeriesName, ClassWorkTitle, ClassCharacter, ClassGenre,
	ClassPlaceholder, ClassPublisher, ClassNarrator, ClassOther}

// Strength says how a verdict was reached.
type Strength int

const (
	// StrengthNone: not junk.
	StrengthNone Strength = iota
	// Weak: library evidence only; needs the row's books to confirm.
	Weak
	// Strong: the name alone decides.
	Strong
)

// Verdict is Classify's answer.
type Verdict struct {
	Class    Class
	Strength Strength
	// Rule names the rule that fired, for the row's reason text and tests.
	Rule string
}

// Junk reports whether the verdict flags the row at all.
func (v Verdict) Junk() bool { return v.Class != ClassNone }

// Evidence is what the library says about a name. The fixer builds it from
// its whole-library index; the zero value means "no library evidence".
type Evidence struct {
	// OwnTitles: every live book the row credits has a title (or series +
	// position) that IS the name -- maintenance.author-strip-merge's
	// title-as-author rule (classifyTitleAsAuthor).
	OwnTitles bool
	// TitleOfOtherAuthor counts books credited to OTHER rows whose title is
	// the name.
	TitleOfOtherAuthor int
	// SeriesOfOtherAuthor counts books credited to OTHER rows that sit in a
	// series whose name is the name.
	SeriesOfOtherAuthor int
}

// Rule names.
const (
	RulePlaceholder = "placeholder"
	// RulePlaceholderPhrase: a name made only of placeholder words
	// (isPlaceholderPhrase). Relink-only: a vocabulary rule never unlinks.
	RulePlaceholderPhrase = "placeholder_phrase"
	RuleCollective        = "collective_word"
	RuleNarrator          = "narrator_phrase"
	RulePublisher         = "publisher_or_studio_name"
	RuleGenre             = "genre_name"
	RuleCreationGate      = "author_creation_gate"
	RuleSeriesMarker      = "series_marker_word"
	RuleStructuralWord    = "structural_word"
	RuleLeadingArticle    = "leading_article_title_shape"
	RulePossessive        = "possessive"
	RuleShout             = "all_caps_shout"
	RuleFilenameShape     = "filename_shape"
	RuleOwnTitles         = "own_books_titled_with_name"
	RuleTitleOfOther      = "title_of_another_authors_book"
	RuleSeriesOfOther     = "series_of_another_authors_books"
	RuleCharacterSeries   = "person_shaped_series_of_another_author"
	// RuleArticleThe: "The Complete", "The Rosharan System", "The Thirteenth
	// Doctor Adventures" -- person-SHAPED, so RuleLeadingArticle misses them.
	RuleArticleThe = "leading_the_title_shape"
	// RuleNumberWord: a word that is (or starts with) a number, or a
	// letter-and-number code ("Avatars Dance 1", "Beka Cooper 2-Bloodhound",
	// "B01 Her").
	RuleNumberWord = "number_word"
	// RuleSlug: a lowercase hyphen-joined slug ("the-final-strife").
	RuleSlug = "slug"
	// RuleGluedWords: several words glued into one CamelCase token
	// ("StudyinSlaughterSchooledinMagicBook3").
	RuleGluedWords = "glued_words"
	// RuleFranchise: a media franchise ("Star Wars", "Stargate SG-1").
	RuleFranchise = "franchise_name"
	// RuleSiteTag: a release-site or uploader tag ("abooks").
	RuleSiteTag = "release_site_tag"
	// RuleSeriesParenthetical: a person with a series in parentheses
	// ("Dante King (Dragon Born)", "L. E. Miranda (Rise of the Last Star)").
	RuleSeriesParenthetical = "series_parenthetical"
	// RuleGenreLabel: a genre label added with the 2026-09-29 rules ("Lesbian
	// Romance", "The Anime", "A LitRPG Novel").
	RuleGenreLabel = "genre_label"
	// RuleProductionPhrase: a production credit inside a longer name ("Star
	// Wars Full Cast Audio Drama").
	RuleProductionPhrase = "production_phrase"
	// RuleEncoderTag: an audio encoder's signature left in the artist tag
	// ("lavf-fate", "lame-3.99.5", "Lavf58.76.100").
	RuleEncoderTag = "encoder_tag"
	// RuleReleaseName: a release name carrying a bitrate
	// ("Richard.Phillips-the.Rho.Agenda-Once.Dead.Nmr.64.Kbps").
	RuleReleaseName = "release_name"
	// RuleChapterLabel: a chapter or track label ("chap-26-NOTES-1").
	RuleChapterLabel = "chapter_label"
	// RuleSortPrefix: a sort prefix glued to a name ("zzJim Butcher");
	// CleanedName strips it.
	RuleSortPrefix = "sort_prefix"
	// RuleUnbalancedBracket: a name cut off inside a bracket ("Graphic Audio
	// [Jon Scieszka").
	RuleUnbalancedBracket = "unbalanced_bracket"
	// RulePartTrackMarker: a name ending in a GLUED part/track/disc marker
	// ("David Copperfield P2 S3", "Dickens CD2", "Dickens Disc1", "Dickens
	// D1T05", "Dickens S01E02"); personname.HasPartTrackMarker. Relink-only.
	// Spaced and numeric markers keep their earlier verdicts, which differ in
	// what they may do: "Copperfield 07" and "Great Expectations Pt 4" are
	// number_word (relink-only), "Dickens Part 2" is structural_word (strong,
	// and unlike this rule it may unlink the credit).
	RulePartTrackMarker = "part_track_marker"
	// RuleLabelOnly: a name made only of part/track/book label words and
	// numbers ("Book 2 (Unabridged)", "Part 2", "Disc 1", "Vol. 01",
	// "[Track 003] 2"). Relink-only: owner decision 2026-10-21, a label credit
	// is replaced by a real author found by evidence and is never just removed.
	// It takes the place of RuleStructuralWord / RuleCreationGate for these
	// names; a label WITH a title or series in it ("Night Angel Book 1") still
	// gets those rules and their unlink behaviour.
	RuleLabelOnly = "label_only"
)

// relinkOnlyRules are the rules added on 2026-09-29 for the junk-author
// trial's targets. They are shape rules with real credits in their reach
// ("The Dalai Lama", "The Beatles", "50 Cent", "Maroon 5"), so a verdict
// from one of them may move a book to a real author found by evidence but
// never removes the credit when there is none (Verdict.RelinkOnly). The
// older rules keep their unlink behaviour.
var relinkOnlyRules = map[string]bool{
	RuleArticleThe: true, RuleNumberWord: true, RuleSlug: true, RuleGluedWords: true,
	RuleFranchise: true, RuleSiteTag: true, RuleSeriesParenthetical: true,
	RuleGenreLabel: true, RuleProductionPhrase: true,
	RuleEncoderTag: true, RuleReleaseName: true, RuleChapterLabel: true, RuleSortPrefix: true,
	RuleUnbalancedBracket: true, RulePlaceholderPhrase: true, RulePartTrackMarker: true,
	RuleLabelOnly: true,
}

// RelinkOnly reports whether the verdict may only relink a book to a real
// author, never unlink its credit (relinkOnlyRules). It reads the rule name,
// so a verdict rebuilt from a stored row's rule answers the same.
func (v Verdict) RelinkOnly() bool { return relinkOnlyRules[v.Rule] }

// collectiveWords: author-path-link's list (authorPathLinkCollectiveWords),
// whole words. Kept to words that mean "no single author".
var collectiveWords = map[string]bool{
	"various": true, "anonymous": true, "unknown": true, "assorted": true,
	"multiple": true, "misc": true, "miscellaneous": true, "anthology": true,
	"compilation": true, "uncredited": true,
}

// placeholderWords / placeholderHeads: a name made only of these words, one
// of them a head, is a parser's or a form's stand-in, not a person: "parse
// author" (a parser's label that became an author row in prod, 2026-09-29),
// "author name", "Test Author". No single word here is a surname on its own
// ("Author" alone is already authorname.IsPlaceholderAuthor).
var (
	placeholderWords = map[string]bool{
		"author": true, "authors": true, "writer": true, "name": true, "names": true,
		"parse": true, "parsed": true, "parser": true, "placeholder": true,
		"test": true, "sample": true, "example": true, "default": true,
		"dummy": true, "fake": true, "no": true, "none": true, "null": true, "tbd": true,
		"the": true, "an": true, "a": true, "idea": true,
	}
	// "idea": "NO IDEA", an author row in prod (a form's "don't know").
	placeholderHeads = map[string]bool{"author": true, "authors": true, "writer": true, "name": true, "idea": true}
)

// isPlaceholderPhrase reports whether words (Normalize form) are two or more
// placeholderWords including a placeholderHeads word. A lone head ("Writer",
// "Name", "Idea") is left alone: it can be a surname.
func isPlaceholderPhrase(words []string) bool {
	if len(words) < 2 {
		return false
	}
	head := false
	for _, w := range words {
		if !placeholderWords[w] {
			return false
		}
		head = head || placeholderHeads[w]
	}
	return head
}

// seriesMarkers: #3610's measured workWords minus the structural words (see
// structuralWords below, which are work-title markers here) plus the plural
// and set forms that occur in this library. "saga"/"sagas" are handled
// separately (see the package comment).
var seriesMarkers = map[string]bool{
	"archive": true, "archives": true,
	"chronicle": true, "chronicles": true,
	"series": true,
	"cycle":  true, "cycles": true,
	"trilogy": true, "trilogies": true,
	"duology": true, "quartet": true, "quintet": true,
	"collection": true, "collections": true,
	"omnibus":  true,
	"universe": true,
}

// structuralWords: personname's structuralWords, but matched anywhere as a
// whole word ("Jonathan Strange and Mr Norrell part 4", "Night Angel Book 1").
// personname tests them only as the FIRST word.
var structuralWords = map[string]bool{
	"book": true, "books": true, "chapter": true, "chapters": true,
	"part": true, "parts": true, "vol": true, "vols": true,
	"volume": true, "volumes": true, "disc": true, "discs": true,
	"episode": true, "episodes": true, "unabridged": true, "abridged": true,
}

// publisherNames are whole normalized names of audiobook publishers, studios
// and production houses seen in the author field. A whole-name match only.
var publisherNames = map[string]bool{
	"audible": true, "audible studios": true, "audible originals": true,
	"audible audio": true, "audible audiobook": true,
	"graphicaudio": true, "graphic audio": true, "graphic audio llc": true,
	"big finish": true, "big finish productions": true,
	"bbc": true, "bbc radio": true, "bbc audio": true, "bbc radio 4": true,
	"bbc audiobooks": true, "bbc worldwide": true,
	"full cast": true, "full cast audio": true, "a full cast": true,
	"podium audio": true, "podium publishing": true, "tantor audio": true,
	"tantor media": true, "blackstone audio": true, "blackstone publishing": true,
	"brilliance audio": true, "recorded books": true, "random house audio": true,
	"penguin audio": true, "penguin random house audio": true,
	"harpercollins": true, "harper audio": true, "harperaudio": true,
	"macmillan audio": true, "simon schuster": true, "simon schuster audio": true,
	"simon and schuster audio": true, "hachette audio": true, "dreamscape media": true,
	"soundbooth theater": true, "audioworks": true, "listening library": true,
	"naxos audiobooks": true, "audiogo": true, "audio go": true, "isis audio": true,
	"highbridge": true, "highbridge audio": true, "hbo audio": true,
	"lit riot press": true, "aethon books": true, "mountaindale press": true,
	"moonquill press": true, "royal road": true, "wraithmarked creative": true,
	"soundings": true, "chivers": true, "chivers audio books": true,
	"audio drama": true, "radio drama": true, "dramatized adaptation": true,
	"excelsior productions": true, "a star trek fan production": true,
}

// publisherWords mark a studio anywhere in the name: "GraphicAudio [E. E.
// Knight]", "Brandon Sanderson (GraphicAudio)", "BBC - Ray Bradbury". These
// words are never part of a person's name.
var publisherWords = map[string]bool{
	"graphicaudio": true, "productions": true, "studios": true,
	"audiobooks": true, "publishing": true, "llc": true, "inc": true,
}

// genreNames are whole normalized genre names. A whole-name match only: no
// person is named "Science Fiction".
var genreNames = map[string]bool{
	"science fiction": true, "sci fi": true, "scifi": true, "sf": true,
	"fantasy": true, "epic fantasy": true, "urban fantasy": true,
	"dark fantasy": true, "high fantasy": true, "progression fantasy": true,
	"horror": true, "mystery": true, "mysteries": true, "thriller": true,
	"thrillers": true, "suspense": true, "romance": true, "litrpg": true,
	"lit rpg": true, "gamelit": true, "cultivation": true, "wuxia": true,
	"xianxia": true, "young adult": true, "ya": true, "non fiction": true,
	"nonfiction": true, "fiction": true, "literature": true, "biography": true,
	"biographies": true, "memoir": true, "history": true, "classics": true,
	"classic": true, "humor": true, "humour": true, "comedy": true,
	"drama": true, "short stories": true, "poetry": true, "self help": true,
	"business": true, "children": true, "childrens": true, "kids": true,
	"space opera": true, "military science fiction": true, "military sci fi": true,
	"cyberpunk": true, "dystopian": true, "adventure": true, "western": true,
	"westerns": true, "crime": true, "paranormal": true,
	"post apocalyptic": true, "apocalyptic": true, "science": true,
	"philosophy": true, "religion": true, "spirituality": true, "true crime": true,
	"sci fi fantasy": true, "science fiction fantasy": true, "action adventure": true,
	"harem": true, "isekai": true, "light novel": true, "light novels": true,
	"historical fiction": true, "alternate history": true, "steampunk": true,
	"superhero": true, "superheroes": true, "space": true, "audiobook": true,
	"audiobooks": true, "podcast": true, "podcasts": true, "radio": true,
	"lecture": true, "lectures": true, "general": true,
}

// genreLabels are genre names added on 2026-09-29 from the junk-author trial.
// They decide as RuleGenreLabel, a relink-only rule (Verdict.RelinkOnly).
var genreLabels = map[string]bool{
	"lesbian romance": true, "lesbian fiction": true, "lesbian erotica": true,
	"gay romance": true, "lgbt": true, "lgbtq": true, "erotica": true,
	"anime": true, "manga": true,
}

// genreWrapWords are the work nouns a genre label is wrapped in: "A LitRPG
// Novel", "An Epic Fantasy Adventure". genreCore strips a leading article and
// one trailing wrap word before the whole-name genre lookup, so "The Anime"
// and "A LitRPG Novel" are the genre they name and "Anime" alone still is.
var genreWrapWords = map[string]bool{
	"novel": true, "novels": true, "story": true, "stories": true,
	"adventure": true, "tale": true, "tales": true,
}

// genreCore is n (a Normalize result) without a leading article and one
// trailing genreWrapWords word, or "" when nothing was stripped.
func genreCore(n string) string {
	f := strings.Fields(n)
	stripped := false
	if len(f) >= 2 && (f[0] == "the" || f[0] == "a" || f[0] == "an") {
		f, stripped = f[1:], true
	}
	if len(f) >= 2 && genreWrapWords[f[len(f)-1]] {
		f, stripped = f[:len(f)-1], true
	}
	if !stripped {
		return ""
	}
	return strings.Join(f, " ")
}

// siteTags are release-site and uploader tags seen in the author field.
// Whole normalized name only.
var siteTags = map[string]bool{
	"abooks": true,
	// A phone recording app's folder and a bare account word, seen as
	// authors on prod (2026-12-21 survey).
	"voice memos": true, "new recording": true, "user": true,
}

var (
	// bracketRe: a bracketed part of a name.
	bracketRe = regexp.MustCompile(`[(\[]([^)\]]+)[)\]]`)
	// urlRe: a scheme, "www.", or a whole name that is a host name.
	urlRe = regexp.MustCompile(`(?i)^https?:|://|\bwww\.|^[a-z0-9-]+\.(to|com|net|org|io|ru|cc|me|info)$`)
)

// litTaglineWords are the words a LitRPG-family subtitle is built on.
var litTaglineWords = map[string]bool{"litrpg": true, "gamelit": true}

// isLitTagline reports whether s is a LitRPG-style subtitle the vocabulary
// test misses: an article, then at most five words, one of which is
// "LitRPG"/"GameLit" ("A Monster Evolution LitRPG"), or whose last word is
// cut short ("A LitRPG Adventur", "A Monster Evolution LitRP"; file names and
// tags cut at a length limit). A cut word must be at least four letters and
// the start of a tagline genre end or of a LitRPG word.
func isLitTagline(s string) bool {
	f := strings.Fields(Normalize(s))
	if len(f) < 2 || len(f) > 6 || f[0] != "a" && f[0] != "an" {
		return false
	}
	for _, w := range f[1:] {
		if litTaglineWords[w] {
			return true
		}
	}
	// A cut word needs a real article ("A", not the initial "A.") and two
	// words after it: "A. J. Thrill" and "A Roma" are names, not cut-off
	// "Thriller" / "Romance" taglines.
	raw := strings.Fields(s)
	last := f[len(f)-1]
	if len(last) < 4 || len(f) < 3 || !strings.EqualFold(raw[0], "a") && !strings.EqualFold(raw[0], "an") {
		return false
	}
	for end := range litTaglineWords {
		if strings.HasPrefix(end, last) {
			return true
		}
	}
	for end := range taglineGenreEnds {
		if end != last && strings.HasPrefix(end, last) {
			whole := strings.Join(append(append([]string{}, f[:len(f)-1]...), end), " ")
			return IsGenreTagline(whole)
		}
	}
	return false
}

// franchisePhrases are media franchises, matched as a whole-word phrase
// anywhere in the normalized name ("Star Wars Full Cast Audio Drama",
// "Stargate SG-1"). Only multi-word phrases or coined words no person is
// named: "Marvel" and "Halo" are left out on purpose.
var franchisePhrases = []string{
	"star wars", "star trek", "stargate", "warhammer", "dragonlance",
	"battletech", "mechwarrior", "forgotten realms", "sword art online",
	"doctor who", "torchwood",
	// 2026-12-21 prod survey: franchise names filed as authors.
	"horus heresy", "deep space nine", "space nine", "darth bane", "gallifrey",
	"star trek the next generation",
}

// productionPhrases mark a production credit anywhere in the name: "Star
// Wars Full Cast Audio Drama". publisherNames has them as whole names only.
var productionPhrases = []string{"full cast", "audio drama", "radio drama", "radio theatre", "radio theater", "dramatized adaptation"}

// hasPhrase reports whether the normalized name n holds phrase as whole words.
func hasPhrase(n, phrase string) bool {
	return n == phrase || strings.HasPrefix(n, phrase+" ") || strings.HasSuffix(n, " "+phrase) ||
		strings.Contains(n, " "+phrase+" ")
}

// orgWords make a "The ..." name a corporate or collective credit rather than
// a title: "The Arbinger Institute", "The Brothers Grimm", "The Editors of
// Time", "The Great Courses", "The Economist".
var orgWords = map[string]bool{
	"institute": true, "institution": true, "brothers": true, "sisters": true,
	"editors": true, "editor": true, "foundation": true, "society": true,
	"company": true, "corporation": true, "group": true, "team": true,
	"staff": true, "family": true, "monks": true, "fathers": true,
	"committee": true, "council": true, "association": true, "church": true,
	"school": true, "university": true, "college": true, "center": true,
	"centre": true, "trust": true, "league": true, "club": true,
	"project": true, "collective": true, "courses": true, "partners": true,
	"associates": true, "economist": true, "times": true, "onion": true,
	"guardian": true, "journal": true, "magazine": true, "review": true,
}

var (
	// narratorRe: an explicit narrator credit. "read by" / "narrated by" is
	// also refused by the creation gate (RejectReadBy); this adds the role
	// word used as the whole credit or its suffix.
	narratorRe = regexp.MustCompile(`(?i)\b(read|narrated|performed)\s+by\b|^narrat(or|ed)\b|[-,(]\s*narrator\)?\s*$`)
	// normRe / spaceRe: normalize for the whole-name lists.
	normRe  = regexp.MustCompile(`[^\p{L}\p{N} ]+`)
	spaceRe = regexp.MustCompile(`\s+`)
	// digitGlueRe: letters and digits glued in one token, the shape of a
	// filename or track ("Ender03", "chap-01", "B0FKBZ7WV8").
	digitGlueRe = regexp.MustCompile(`\p{L}{2,}\d{2,}|\d{2,}\p{L}{2,}|-\d{2,}\b`)
)

// Normalize folds a name for the whole-name lists and the library index:
// lower case, "_" and punctuation to spaces, whitespace collapsed. It matches
// maintenance's normalizeForTitleAuthorCompare for ASCII input.
func Normalize(s string) string {
	s = strings.ToLower(strings.ReplaceAll(s, "_", " "))
	s = normRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(spaceRe.ReplaceAllString(s, " "))
}

// genreTaglineWords are the words a genre tagline is made of: every word of
// genreNames and genreLabels, the genreWrapWords nouns, and the articles.
var genreTaglineWords = func() map[string]bool {
	w := map[string]bool{"a": true, "an": true, "the": true}
	for _, set := range []map[string]bool{genreNames, genreLabels, genreWrapWords} {
		for name := range set {
			for f := range strings.FieldsSeq(name) {
				w[f] = true
			}
		}
	}
	return w
}()

// IsGenreTagline reports whether s is only a genre tagline -- the subtitle a
// self-published title carries instead of a name ("A Novel", "A Progression
// LitRPG", "An Isekai LitRPG Fantasy", "A LitRPG Adventure") -- built from
// the same genre vocabulary the author classifier uses. The metadata search
// refuses to read such a subtitle as the book's own name: "Rogue Ascension 8:
// A Progression LitRPG" is not a book called "A Progression LitRPG".
//
// A tagline may also carry ONE coined word among its genre words ("A
// Daopocalypse Progression Fantasy", "A Deck-Building LitRPG"): an article
// first, a genre word last, and every other word a genre word but one. Folder
// names put such a tagline where the book's name goes ("Path of the Berserker
// 2 - A Daopocalypse Progression Fantasy"). Two words of its own are a name
// ("A Jack Reacher Novel" names the series).
func IsGenreTagline(s string) bool {
	f := strings.Fields(Normalize(s))
	if len(f) == 0 {
		return false
	}
	if oneCoinedWordTagline(s, f) {
		return true
	}
	content := 0
	for _, w := range f {
		if !genreTaglineWords[w] {
			return false
		}
		if w != "a" && w != "an" && w != "the" {
			content++
		}
	}
	return content > 0
}

// taglineGenreEnds are the genre words a self-published subtitle ends in. A
// subtitle ending in a subject ("An Uncensored History", "A Short
// Biography") is a description of the book, not a tagline.
var taglineGenreEnds = map[string]bool{
	"litrpg": true, "gamelit": true, "fantasy": true, "xianxia": true, "wuxia": true, "cultivation": true,
	"thriller": true, "mystery": true, "romance": true, "horror": true, "adventure": true, "novel": true,
	// "A LitRPG Apocalypse": the subgenre named by its setting.
	"apocalypse": true,
}

// oneCoinedWordTagline is IsGenreTagline's one-coined-word reading: f is
// Normalize(s)'s words. A word of s that Normalize splits ("Deck-Building")
// counts once.
func oneCoinedWordTagline(s string, f []string) bool {
	last := f[len(f)-1]
	if f[0] != "a" && f[0] != "an" || len(f) < 3 || !taglineGenreEnds[last] {
		return false
	}
	raw := strings.Fields(s)
	if len(raw) < 3 || len(raw) > 5 {
		return false
	}
	coined := 0
	for _, w := range raw[1:] {
		for part := range strings.FieldsSeq(Normalize(w)) {
			if !genreTaglineWords[part] {
				coined++
				break
			}
		}
	}
	return coined == 1
}

// IsCompositeCredit reports whether name is a LIST of person names
// ("Preston & Child", "Douglas Preston, Lincoln Child"). Such rows are never
// judged here: splitting a composite is the author-split tooling's job, and
// every clause is a person.
//
// A clause passes when the name-only classifier does not flag it and it
// starts with a letter. personname.LooksLikeAuthorCredit is not used: it
// needs every clause person-SHAPED, so it refuses "Preston & Child" (two
// one-word surnames) and accepts "Jonathan Smidt, Portal Books".
func IsCompositeCredit(name string) bool {
	s := strings.TrimSpace(name)
	if !hasCreditSeparator(s) {
		return false
	}
	clauses := creditSplitRe.Split(s, -1)
	n := 0
	for _, c := range clauses {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		r := []rune(c)
		if !unicode.IsLetter(r[0]) || classifyBase(c).Junk() {
			return false
		}
		n++
	}
	return n >= 2
}

// creditSplitRe splits a credit list into its clauses.
var creditSplitRe = regexp.MustCompile(`(?i)\s*(?:,|;|&|\+|/|\band\b|\bwith\b)\s*`)

// Classify judges one author name with its library evidence.
func Classify(name string, ev Evidence) Verdict {
	s := strings.TrimSpace(name)
	if s == "" {
		return Verdict{}
	}
	if v := classifyName(s); v.Junk() {
		return v
	}
	if IsCompositeCredit(s) {
		return Verdict{}
	}
	personShaped := personname.LooksLikePersonName(s)
	switch {
	case ev.OwnTitles && !personShaped:
		return Verdict{Class: ClassWorkTitle, Strength: Strong, Rule: RuleOwnTitles}
	case ev.OwnTitles:
		return Verdict{Class: ClassWorkTitle, Strength: Weak, Rule: RuleOwnTitles}
	case ev.SeriesOfOtherAuthor > 0 && personShaped:
		// A person-shaped name that is another author's series is almost
		// always a character-named series: Harry Potter, Jack Reacher.
		return Verdict{Class: ClassCharacter, Strength: Weak, Rule: RuleCharacterSeries}
	case ev.SeriesOfOtherAuthor > 0:
		return Verdict{Class: ClassSeriesName, Strength: Weak, Rule: RuleSeriesOfOther}
	case ev.TitleOfOtherAuthor > 0:
		return Verdict{Class: ClassWorkTitle, Strength: Weak, Rule: RuleTitleOfOther}
	}
	return Verdict{}
}

// ClassifyName judges a name with no library evidence. Only Strong verdicts
// come out of it.
func ClassifyName(name string) Verdict {
	s := strings.TrimSpace(name)
	if s == "" {
		return Verdict{}
	}
	return classifyName(s)
}

func strong(c Class, rule string) Verdict { return Verdict{Class: c, Strength: Strong, Rule: rule} }

// nameParts carries classifyBaseParts' normalized forms to classifyAdded.
type nameParts struct {
	core, n, full string
	words         []string
}

// classifyName is every rule: the pre-2026-09-29 rules (classifyBase), then,
// for a name they leave unflagged and do not settle as a credit list, the
// relink-only rules added for the junk-author trial (classifyAdded).
func classifyName(s string) Verdict {
	v, p := classifyBaseParts(s)
	// A name that joins several credits ("50 Cent, Robert Greene") is never
	// judged by the added rules: a clause they flag may be a real person, and
	// a relink would drop the co-author.
	if p == nil || hasCreditSeparator(s) {
		return v
	}
	return classifyAdded(s, p.core, p.n, p.full, p.words)
}

// classifyBase is the pre-2026-09-29 rules only. Internal re-classification
// of a PART of a name (a credit-list clause, a studio head, a parenthetical)
// or of a cleaned candidate uses it: the added rules reach real credits ("The
// Dalai Lama", "50 Cent"), and judging a clause by them would turn "The Dalai
// Lama, Howard C. Cutler" from a credit list into a junk title.
func classifyBase(s string) Verdict {
	v, _ := classifyBaseParts(s)
	return v
}

// classifyBaseParts is classifyBase; a nil *nameParts means the verdict is
// final (junk, or a credit list), otherwise the added rules may still judge.
func classifyBaseParts(s string) (Verdict, *nameParts) {
	// Leading punctuation and edition decoration hide the words the lists
	// match ("- Unknown Author", "Big Finish (Unabridged)").
	core := strings.TrimLeftFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	full := Normalize(core)
	core = personname.StripEditionSuffix(core)
	n := Normalize(core)
	if n == "" || full == "" {
		return strong(ClassOther, RuleCreationGate), nil
	}
	// words are the whole string's words, decoration included, so a
	// parenthetical studio ("Brandon Sanderson (GraphicAudio)") is seen.
	words := strings.Fields(full)

	// Placeholder: the system's own non-answers first.
	if authorname.IsPlaceholderAuthor(core) {
		return strong(ClassPlaceholder, RulePlaceholder), nil
	}
	if ok, why := personname.IsPlausibleAuthorName(core); !ok && why == personname.RejectPlaceholder {
		return strong(ClassPlaceholder, RulePlaceholder), nil
	}
	// A collective word counts only in a single credit: "Various Authors" is
	// a placeholder, "J. Anderson, Various" is a credit list for the split
	// tooling.
	if !hasCreditSeparator(core) {
		for _, w := range words {
			if collectiveWords[w] {
				return strong(ClassPlaceholder, RuleCollective), nil
			}
		}
	}
	if isPlaceholderPhrase(words) {
		return strong(ClassPlaceholder, RulePlaceholderPhrase), nil
	}

	if narratorRe.MatchString(s) {
		return strong(ClassNarrator, RuleNarrator), nil
	}

	if publisherNames[n] || publisherNames[full] {
		return strong(ClassPublisher, RulePublisher), nil
	}
	for _, w := range words {
		if publisherWords[w] {
			return strong(ClassPublisher, RulePublisher), nil
		}
	}
	// "Velox Books", "Portal Books": a trailing "Books" after a name-like
	// word is an imprint. A person's name does not end in "Books".
	if len(words) >= 2 && words[len(words)-1] == "books" && !hasDigit(n) && len(words) <= 3 {
		return strong(ClassPublisher, RulePublisher), nil
	}

	if genreNames[n] || genreNames[full] {
		return strong(ClassGenre, RuleGenre), nil
	}

	personShaped := personname.LooksLikePersonName(s)
	// Series markers: "Demon Cycle", "Night Angel Trilogy", "The Stormlight
	// Archive". "saga" only outside a two-word person shape.
	for i, w := range words {
		if w == "universe" {
			// "Marvel Universe" names a series; "The Restaurant at the End of
			// the Universe" is a title (judged below).
			if i == len(words)-1 && i > 0 && !leadsWithArticle(s) {
				return strong(ClassSeriesName, RuleSeriesMarker), nil
			}
			continue
		}
		if seriesMarkers[w] {
			return strong(ClassSeriesName, RuleSeriesMarker), nil
		}
		if (w == "saga" || w == "sagas") && !(personShaped && len(words) == 2) {
			return strong(ClassSeriesName, RuleSeriesMarker), nil
		}
	}
	// A lone label ("Book 2 (Unabridged)", "[Track 003] 2") is junk that the
	// repair may only replace, never remove (RuleLabelOnly). A letterless
	// disc/track code ("1-02", "10-01", "3") counts as a label under the owner
	// rule, so there is deliberately no "has a letter" guard here.
	//
	// The class is the one the rules it replaces gave: a work title when a
	// structural word is in it, else other shrapnel ("Track01").
	if personname.IsLoneMarkerPhrase(s) {
		class := ClassOther
		for _, w := range words {
			if structuralWords[w] {
				class = ClassWorkTitle
			}
		}
		return strong(class, RuleLabelOnly), nil
	}
	for _, w := range words {
		if structuralWords[w] {
			return strong(ClassWorkTitle, RuleStructuralWord), nil
		}
	}

	// The creation gate: anything it refuses is junk by the system's own
	// rule. Placeholder and read-by were handled above with their own class.
	if ok, why := personname.IsPlausibleAuthorName(s); !ok {
		switch why {
		case personname.RejectReadBy:
			return strong(ClassNarrator, RuleNarrator), nil
		case personname.RejectEditionMarker:
			return strong(ClassWorkTitle, RuleCreationGate), nil
		default:
			return strong(ClassOther, RuleCreationGate), nil
		}
	}

	if IsCompositeCredit(s) {
		return Verdict{}, nil
	}

	// A possessive word: "Shadow's Edge", "Ender's Game". Names do not
	// inflect that way ("O'Brien", "D'Angelo" do not end in s).
	for w := range strings.FieldsSeq(s) {
		lw := strings.ToLower(strings.Trim(w, ".,;:\"()[]"))
		if strings.HasSuffix(lw, "'s") || strings.HasSuffix(lw, "’s") {
			return strong(ClassWorkTitle, RulePossessive), nil
		}
	}
	// A leading article on a name that is NOT person-shaped is a title
	// ("The Restaurant at the End of the Universe"). A person-shaped one
	// ("An Na", "The Arbinger Institute") is left to library evidence.
	if leadsWithArticle(s) && !personShaped {
		return strong(ClassWorkTitle, RuleLeadingArticle), nil
	}
	if shoutWords(s) >= 3 {
		return strong(ClassOther, RuleShout), nil
	}
	// Filename shrapnel: an underscore, or letters and digits glued together
	// in a multi-word name. Judged on the undecorated core, so a web-serial
	// pen name with its reader in parentheses ("nobody103 (Jack Voraces)")
	// is one token and passes.
	if strings.Contains(core, "_") || digitGlueRe.MatchString(core) && !personname.LooksLikePersonName(core) && !singleToken(core) {
		return strong(ClassOther, RuleFilenameShape), nil
	}
	return Verdict{}, &nameParts{core: core, n: n, full: full, words: words}
}

// classifyAdded holds the rules added on 2026-09-29 for the junk-author
// trial's targets. Every one is relink-only (relinkOnlyRules), and they run
// AFTER every older rule so a name an older rule flagged keeps that verdict
// and its unlink behaviour.
func classifyAdded(s, core, n, full string, words []string) Verdict {
	// Tag and filename shrapnel the older rules pass because it is one token
	// or has no separator (2026-09-29 trial targets). Each is a narrow shape:
	// a lowercase pen name ("adastra339", "randombluecat") matches none.
	if encoderTagRe.MatchString(s) {
		return strong(ClassOther, RuleEncoderTag)
	}
	if kbpsRe.MatchString(s) {
		return strong(ClassOther, RuleReleaseName)
	}
	if chapterLabelRe.MatchString(s) {
		return strong(ClassOther, RuleChapterLabel)
	}
	if sortPrefixRe.MatchString(s) {
		return strong(ClassOther, RuleSortPrefix)
	}
	if strings.Count(s, "[") != strings.Count(s, "]") || strings.Count(s, "(") != strings.Count(s, ")") {
		return strong(ClassOther, RuleUnbalancedBracket)
	}
	for _, ph := range productionPhrases {
		if hasPhrase(full, ph) {
			return strong(ClassPublisher, RuleProductionPhrase)
		}
	}
	if siteTags[n] || siteTags[full] {
		return strong(ClassOther, RuleSiteTag)
	}
	if gc := genreCore(n); genreLabels[n] || genreLabels[full] || genreNames[gc] || genreLabels[gc] {
		return strong(ClassGenre, RuleGenreLabel)
	}
	// A self-published subtitle stored as the author ("A Sci-Fi LitRPG
	// Adventure", "A Slice-of-Life LitRPG Adventure"; owner screenshot
	// 2026-12-21, the Authors dupes page offered to merge the two). The
	// metadata search already refuses these as a book's name; the same test
	// keeps them off the author list. Relink-only like the genre labels.
	if IsGenreTagline(core) || isLitTagline(core) {
		return strong(ClassGenre, RuleGenreLabel)
	}
	// A title with its tagline in brackets: "The Academy (A LitRPG
	// Progression Adventure)".
	for _, m := range bracketRe.FindAllStringSubmatch(s, -1) {
		if IsGenreTagline(m[1]) || isLitTagline(m[1]) {
			return strong(ClassWorkTitle, RuleGenreLabel)
		}
	}
	// A web address or a page fragment of one ("https:", "kickass.to").
	if urlRe.MatchString(s) {
		return strong(ClassOther, RuleSiteTag)
	}
	for _, ph := range franchisePhrases {
		if hasPhrase(full, ph) {
			return strong(ClassSeriesName, RuleFranchise)
		}
	}
	// Glued to the next word ("Star WarsThe").
	if glued := strings.ReplaceAll(full, " ", ""); strings.HasPrefix(glued, "starwars") || strings.HasPrefix(glued, "startrek") {
		return strong(ClassSeriesName, RuleFranchise)
	}
	// A word that is a number or starts with one ("Avatars Dance 1", "Beka
	// Cooper 2-Bloodhound", "203 The Key To Key To Time"), or a letter-and-
	// number code ("B01 Her"): track, volume and disc labels. A generational
	// ordinal ("Thurston Howell 3rd") is a name suffix and passes; so does a
	// single-token pen name with digits ("Borgy60", "nobody103").
	if f := strings.Fields(core); len(f) >= 2 {
		for _, w := range f {
			w = strings.Trim(w, ".,;:()[]")
			if (w != "" && unicode.IsDigit([]rune(w)[0]) && !ordinalRe.MatchString(w)) || codeWordRe.MatchString(w) {
				return strong(ClassOther, RuleNumberWord)
			}
		}
	}
	// A glued part/track/disc marker the number-word rule does not see
	// ("David Copperfield P2 S3", "Dickens CD2"). A name with a numeric word
	// ("Copperfield 07", "Pt 4") never reaches here: number_word judged it above
	// and keeps its label.
	if personname.HasPartTrackMarker(core) {
		return strong(ClassOther, RulePartTrackMarker)
	}
	if isSlug(s) {
		return strong(ClassOther, RuleSlug)
	}
	if isGluedWords(s) {
		return strong(ClassWorkTitle, RuleGluedWords)
	}
	// "Dante King (Dragon Born)" with a parenthetical that is plainly not a
	// person ("L. E. Miranda (Rise of the Last Star)"). A person-shaped
	// parenthetical is a narrator as often as a series ("Kevin Hearne (Luke
	// Daniels)"): the name alone cannot tell, so ClassifyNameInLibrary asks
	// the library's series table.
	if head, paren, ok := splitParenthetical(s); ok && personHead(head) && seriesShapedParenthetical(paren) {
		return strong(ClassSeriesName, RuleSeriesParenthetical)
	}
	// "The" is never an initial and never a given name, so a person-SHAPED
	// "The ..." is still a title, a series or a fragment of one ("The
	// Complete", "The Rosharan System", "The Thirteenth Doctor Adventures"),
	// unless it names a corporate or collective credit ("The Arbinger
	// Institute", "The Brothers Grimm"; orgWords). "A" and "An" are not
	// judged this way: "A Johnston", "A Lee Martinez" (an initial without its
	// period), "A Merrydew" and "An Na" are credits of that exact shape.
	// A stage name ("The Rock") is flagged too; that costs a held row.
	if len(words) >= 2 && words[0] == "the" && !anyOrgWord(words[1:]) {
		return strong(ClassWorkTitle, RuleArticleThe)
	}
	return Verdict{}
}

// ClassifyNameInLibrary is ClassifyName plus the one name shape only the
// library can decide: a person-shaped head with a person-shaped parenthetical
// ("Dante King (Dragon Born)", "D. B. King (War Wizard)"). The parenthetical
// is a series when isSeries reports its Normalize form as a series name in
// the library; otherwise it is left alone as a narrator credit ("Kevin
// Hearne (Luke Daniels)"). The verdict is Strong: the head is the person and
// CleanedName yields it. isSeries nil is ClassifyName.
func ClassifyNameInLibrary(name string, isSeries func(normalized string) bool) Verdict {
	s := strings.TrimSpace(name)
	v := ClassifyName(s)
	if v.Junk() || isSeries == nil {
		return v
	}
	head, paren, ok := splitParenthetical(s)
	if ok && personHead(head) && personname.LooksLikePersonName(paren) && isSeries(Normalize(paren)) {
		return strong(ClassSeriesName, RuleSeriesParenthetical)
	}
	return v
}

var (
	// encoderTagRe: an encoder signature: ffmpeg's libavformat ("lavf-fate",
	// "Lavf58.76.100") or LAME ("lame-3.99.5"). A version number is
	// required, or ffmpeg's "-fate" test-suite suffix: a surname "Lame" or a
	// word "Lame-Duck" is not matched.
	encoderTagRe = regexp.MustCompile(`(?i)^(?:lavf|lavc|libav(?:format|codec)|lame|libmp3lame)(?:[-_ .]?\d[\w.]*|-fate)$`)
	// kbpsRe: a bitrate ("64.Kbps", "128 kbps").
	kbpsRe = regexp.MustCompile(`(?i)\d{2,3}[\s._-]*kbps\b`)
	// chapterLabelRe: a chapter or track label at the start of the name.
	chapterLabelRe = regexp.MustCompile(`(?i)^(?:chap|chapter|ch|track|trk|disc|disk|cd)[-_ .]*\d+\b`)
	// sortPrefixRe: "zz" / "xx" glued to a capitalized name ("zzJim Butcher").
	sortPrefixRe = regexp.MustCompile(`^(?:zz+|xx+|ZZ+)(\p{Lu}.*)$`)
	// surnameFirstRe: "Jennsen, GS_ 08 Rubicon (Amaranthe 08)": a surname,
	// a comma, one to three initials, then "_" or ":" ("_" is the filename
	// stand-in for ":") and a title.
	surnameFirstRe = regexp.MustCompile(`^(\p{Lu}[\p{Ll}'-]+),\s*((?:\p{Lu}\.?\s?){1,3})\s*[_:]\s*\S`)
	// parenRe: a name and one trailing parenthetical, space before "(" or
	// not ("Dante King(War Mage Academy)").
	parenRe = regexp.MustCompile(`^(.*[^\s(])\s*\(([^()]+)\)\s*$`)
	// ordinalRe: a generational suffix ("3rd", "4th").
	ordinalRe = regexp.MustCompile(`(?i)^\d+(?:st|nd|rd|th)$`)
	// codeWordRe: one letter and a padded number, a disc/book code ("B01",
	// "D07").
	codeWordRe = regexp.MustCompile(`^\p{L}\d{2,}$`)
	// slugPartRe: one part of a lowercase slug.
	slugPartRe = regexp.MustCompile(`^\p{Ll}+$`)
)

// splitParenthetical splits "Head (Paren)" into its two halves.
func splitParenthetical(s string) (head, paren string, ok bool) {
	m := parenRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return "", "", false
	}
	head, paren = strings.TrimSpace(m[1]), strings.TrimSpace(m[2])
	return head, paren, head != "" && paren != ""
}

// personHead: the head of a parenthetical name is one person.
func personHead(head string) bool {
	return personname.LooksLikePersonName(head) && !hasCreditSeparator(head)
}

// seriesShapedParenthetical reports whether a parenthetical is, by its shape
// alone, a series or title: two or more words, capitalized, not a person
// shape (a lowercase connective: "Rise of the Last Star", "Feast or
// Famine"), and not a credit ("with Rebecca Moesta", "translated by X").
// A one-word parenthetical is a role or a note ("Editor", "Jr."), never
// judged.
func seriesShapedParenthetical(p string) bool {
	f := strings.Fields(p)
	if len(f) < 2 || !unicode.IsUpper([]rune(f[0])[0]) || hasCreditSeparator(p) {
		return false
	}
	lp := " " + Normalize(p) + " "
	if strings.Contains(lp, " by ") {
		return false
	}
	// A descriptor, not a series: "Michael Chatfield (Science fiction
	// author)".
	for _, w := range descriptorWords {
		if strings.Contains(lp, " "+w+" ") {
			return false
		}
	}
	return !personname.LooksLikePersonName(p) || personname.HasSeriesMarker(p)
}

// descriptorWords make a parenthetical a description of the person.
var descriptorWords = []string{"author", "authors", "writer", "novelist", "poet", "editor",
	"translator", "illustrator", "journalist", "historian", "scientist", "professor"}

// SeriesOfParenthetical returns the parenthetical of a series-parenthetical
// name ("Dante King (Dragon Born)" -> "Dragon Born"), for the caller that
// links the book to that series.
func SeriesOfParenthetical(name string) (string, bool) {
	_, p, ok := splitParenthetical(name)
	return p, ok
}

// isSlug: a lowercase hyphen-joined slug of three or more words
// ("the-final-strife"). A two-part one ("lavf-fate", or a hyphenated pen
// name) is not judged.
func isSlug(s string) bool {
	if strings.ContainsAny(s, " \t") {
		return false
	}
	parts := strings.Split(s, "-")
	if len(parts) < 3 {
		return false
	}
	for _, p := range parts {
		if !slugPartRe.MatchString(p) {
			return false
		}
	}
	return true
}

// isGluedWords: one token of fifteen or more letters with three or more
// lower-to-upper case changes, i.e. words run together
// ("StudyinSlaughterSchooledinMagicBook3"). A CamelCase pen name has one or
// two ("SerasStreams", "RavensDagger", "OverXelous").
func isGluedWords(s string) bool {
	if strings.ContainsAny(s, " \t") || len([]rune(s)) < 15 {
		return false
	}
	humps := 0
	var prev rune
	for _, r := range s {
		if unicode.IsUpper(r) && unicode.IsLower(prev) {
			humps++
		}
		prev = r
	}
	return humps >= 3
}

// anyOrgWord reports whether any of words is an orgWords word.
func anyOrgWord(words []string) bool {
	for _, w := range words {
		if orgWords[w] {
			return true
		}
	}
	return false
}

// FoldKey is the one author-name key the junk-author fixer matches with: case,
// diacritics, punctuation and spacing all folded away, so "J.N. Chaney" and
// "J. N. Chaney", "Bryce OConnor" and "Bryce O'Connor", "Emma Törzs" and
// "Emma Torzs", "Ursula K. Le Guin" and "Ursula K. LeGuin",
// "Michael-Scott Earle" and "Michael Scott Earle" are one key. The dedup
// normalizer does not fold case; the store's lookup folds only case and
// whitespace; either alone mints a near-duplicate row.
//
// The implementation is util.FoldKey, moved to the leaf package so the store
// (internal/books/store) can key an index by it; this wrapper keeps the name
// every caller here uses.
func FoldKey(name string) string { return util.FoldKey(name) }

// protectedCollectiveWords are the collective words that name a real credit
// on an anthology or an anonymous work ("Various Authors", "Anonymous",
// "Anthology Editor"). A book credited to one is not left with no author.
var protectedCollectiveWords = map[string]bool{
	"various": true, "anonymous": true, "anon": true, "anthology": true,
	"compilation": true, "assorted": true, "multiple": true,
}

// IsCollectiveCredit reports whether name is a collective credit a book may
// legitimately carry: "Various Authors", "Anonymous (Beowulf)", "Anthology
// Editor". The junk-author fixer relinks away from one on evidence but never
// unlinks one.
func IsCollectiveCredit(name string) bool {
	s := strings.TrimSpace(name)
	if s == "" || hasCreditSeparator(s) {
		return false
	}
	for w := range strings.FieldsSeq(Normalize(s)) {
		if protectedCollectiveWords[w] {
			return true
		}
	}
	return false
}

// SplitUnderscoreCredit reports whether name is two or more person names
// joined by "_" ("Terry Pratchett_ Jacqueline Simpson", "Nick Kyme_Saul
// Reichlin"): a credit list, not filename shrapnel, and the author-split
// tooling's to split. A single name with an underscore ("Terry_Brooks",
// "J. N. Chaney_") is not one.
func SplitUnderscoreCredit(name string) ([]string, bool) {
	if !strings.Contains(name, "_") {
		return nil, false
	}
	var parts []string
	for p := range strings.SplitSeq(name, "_") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if len(strings.Fields(p)) < 2 || !personname.LooksLikePersonName(p) {
			return nil, false
		}
		parts = append(parts, p)
	}
	if len(parts) < 2 {
		return nil, false
	}
	return parts, true
}

var (
	// leadingMarkRe: "- Arthur C. Clarke", "+Brandon Sanderson".
	leadingMarkRe = regexp.MustCompile(`^\s*[-+]\s*(\S.*)$`)
	// copyrightPrefixRe: "(c) 2001 Stephen Hawking", "© 1994 Carl Sagan",
	// "Copyright 2001 X". The year is required: it is what makes the prefix a
	// copyright line and not a word.
	copyrightPrefixRe = regexp.MustCompile(`(?i)^\s*(?:\(c\)|©|copyright)\s*\d{4}\s+(\S.*)$`)
	// readBySuffixRe: "Christopher Paolini - Read by Gerard Doyle".
	readBySuffixRe = regexp.MustCompile(`(?i)^(.+?)\s+-\s+(?:read|narrated|performed)\s+by\s+\S.*$`)
	// studioBracketRe: "GraphicAudio [R. A. Salvatore]": a bracket after a
	// studio name, and nothing after it.
	studioBracketRe = regexp.MustCompile(`^\s*([^\[\]]+?)\s*\[([^\]]+)\]\s*$`)
	// studioOpenBracketRe: the same with the bracket cut off ("Graphic Audio
	// [Jon Scieszka", from "Graphic Audio [Jon Scieszka / Steven Weinberg]"
	// split on "/").
	studioOpenBracketRe = regexp.MustCompile(`^\s*([^\[\]]+?)\s*\[([^\[\]]+)$`)
	// byTailRe: "... by Saara El-Arifi_7": the last " by " and a tail with no
	// parenthesis, a trailing "_N" / number dropped.
	byTailRe = regexp.MustCompile(`(?i)^(.*\S)\s+by\s+([^()\[\]]+?)[\s_]*\d*[\s_]*$`)
)

// byRoleWords: the word before "by" that makes the tail someone other than
// the writer ("read by", "translated by").
var byRoleWords = map[string]bool{
	"read": true, "narrated": true, "performed": true, "translated": true,
	"edited": true, "illustrated": true, "adapted": true, "introduced": true,
	"compiled": true, "retold": true, "abridged": true, "foreword": true,
	"introduction": true, "afterword": true, "selected": true, "arranged": true,
	"produced": true, "directed": true, "presented": true, "hosted": true,
	"dramatised": true, "dramatized": true, "music": true, "voiced": true,
	"sound": true, "design": true, "starring": true, "featuring": true,
	"recorded": true, "commentary": true, "cover": true, "art": true, "artwork": true,
}

// CleanedName returns the person a junk author row's own name carries once
// its decoration is removed, and true, for exactly these shapes that carry a
// person:
//
//   - a bracketed name after a studio: "GraphicAudio [R. A. Salvatore]"
//     (several names in the bracket, "[Author / Narrator]": the FIRST only);
//     The bracket may be cut off: "Graphic Audio [Jon Scieszka";
//   - a sort prefix: "zzJim Butcher";
//   - a surname-first head with initials before a "_" / ":" title:
//     "Jennsen, GS_ 08 Rubicon (Amaranthe 08)" -> "G. S. Jennsen";
//   - a leading "-" or "+": "- Arthur C. Clarke", "+Brandon Sanderson";
//   - a copyright prefix with a year: "(c) 2001 Stephen Hawking";
//   - a narrator suffix: "Christopher Paolini - Read by Gerard Doyle";
//   - a person with a parenthetical that is not a studio or a narrator role:
//     "Dante King (Dragon Born)", "Daniel Pierce(Future Reborn)" (only junk
//     rows are cleaned, so "Kevin Hearne (Luke Daniels)", a narrator credit
//     the classifier leaves alone, never gets here);
//   - a release-post group at the end, which the creation gate refuses as
//     release_tag: "Name [32k 01;02;03 250MB]", "Name {300mb}", "Name (150 MB)"
//     (a file size or a hashtag inside the group; personname.StripTrailingReleaseTag);
//   - a writer's "by" tail: "Listening to Final Strife, The (The Final
//     Strife, Book 1) by Saara El-Arifi_7" (a trailing "_N" dropped; not
//     after "read", "translated" and the other role words in byRoleWords).
//
// Nothing else is cleaned. Stripping "_" or digits off a name yields titles
// and chapter labels as often as people ("HOR_ Prologue", "Killing Titan
// 01-44", "Country Mage_"), measured against every junk name in prod on
// 2026-09-29. The result must be person-shaped, not junk itself and not a
// credit list; the fixer further requires it to name an existing author
// with books, and not the book's title.
func CleanedName(name string) (string, bool) {
	s := strings.TrimSpace(name)
	if s == "" {
		return "", false
	}
	var out string
	switch {
	case hasReleaseTagTail(s):
		// Before the studio forms: "Name [32k 01;02;03 250MB]" has the
		// "Head [bracket]" shape, and the studio case would refuse it because
		// its head is a person, not a studio.
		out, _ = personname.StripTrailingReleaseTag(s)
	case studioBracketRe.MatchString(s):
		m := studioBracketRe.FindStringSubmatch(s)
		if classifyBase(m[1]).Class != ClassPublisher {
			return "", false
		}
		out = m[2]
		if i := strings.IndexAny(out, "/;|"); i >= 0 {
			out = out[:i]
		}
	case studioOpenBracketRe.MatchString(s):
		m := studioOpenBracketRe.FindStringSubmatch(s)
		if classifyBase(m[1]).Class != ClassPublisher {
			return "", false
		}
		out = m[2]
		if i := strings.IndexAny(out, "/;|"); i >= 0 {
			out = out[:i]
		}
	case sortPrefixRe.MatchString(s):
		out = sortPrefixRe.FindStringSubmatch(s)[1]
	case surnameFirstRe.MatchString(s):
		m := surnameFirstRe.FindStringSubmatch(s)
		var initials []string
		for _, r := range m[2] {
			if unicode.IsUpper(r) {
				initials = append(initials, string(r)+".")
			}
		}
		out = strings.Join(initials, " ") + " " + m[1]
	case leadingMarkRe.MatchString(s):
		out = leadingMarkRe.FindStringSubmatch(s)[1]
	case copyrightPrefixRe.MatchString(s):
		out = copyrightPrefixRe.FindStringSubmatch(s)[1]
	case readBySuffixRe.MatchString(s):
		out = readBySuffixRe.FindStringSubmatch(s)[1]
	case parenCleanable(s):
		out, _, _ = splitParenthetical(s)
	case byTailRe.MatchString(s):
		m := byTailRe.FindStringSubmatch(s)
		pre := strings.Fields(strings.ToLower(m[1]))
		if byRoleWords[strings.Trim(pre[len(pre)-1], ".,;:-()[]")] {
			return "", false
		}
		out = strings.TrimRight(m[2], "_ ")
	default:
		return "", false
	}
	out = strings.TrimSpace(spaceRe.ReplaceAllString(out, " "))
	if out == "" || out == s {
		return "", false
	}
	if !personname.LooksLikePersonName(out) || classifyBase(out).Junk() || hasCreditSeparator(out) {
		return "", false
	}
	return out, true
}

// hasReleaseTagTail reports whether s ends in a release-post group
// (personname.StripTrailingReleaseTag).
func hasReleaseTagTail(s string) bool {
	_, ok := personname.StripTrailingReleaseTag(s)
	return ok
}

// parenCleanable: "Head (Paren)" whose head is one person and whose
// parenthetical is neither a studio ("Brandon Sanderson (GraphicAudio)":
// the studio shape is left to the bracket form) nor a narrator role
// ("Michael Kramer (narrator)": the head is the reader).
func parenCleanable(s string) bool {
	head, paren, ok := splitParenthetical(s)
	if !ok || !personHead(head) || narratorRe.MatchString(s) {
		return false
	}
	pl := strings.ToLower(paren)
	if strings.Contains(pl, "narrat") || strings.Contains(pl, "read by") {
		return false
	}
	return classifyBase(paren).Class != ClassPublisher
}

// hasCreditSeparator reports whether s joins several credits.
func hasCreditSeparator(s string) bool {
	l := strings.ToLower(s)
	return strings.ContainsAny(s, "&,;/+") || strings.Contains(l, " and ") || strings.Contains(l, " with ")
}

// leadsWithArticle: The/A/An as a WORD, not an initial ("A. Merritt") and not
// "A" before a single-letter word ("A J Finn").
func leadsWithArticle(s string) bool {
	f := strings.Fields(s)
	if len(f) < 2 {
		return false
	}
	switch strings.ToLower(f[0]) {
	case "the", "an":
		return true
	case "a":
		return len([]rune(strings.TrimRight(f[1], "."))) > 1
	}
	return false
}

// shoutWords counts words with no lowercase and at least two uppercase
// letters (author-path-link's authorPathLinkIsAllCapsWord).
func shoutWords(s string) int {
	n := 0
	for w := range strings.FieldsSeq(s) {
		upper, lower := 0, false
		for _, r := range w {
			if unicode.IsLower(r) {
				lower = true
				break
			}
			if unicode.IsUpper(r) {
				upper++
			}
		}
		if !lower && upper >= 2 {
			n++
		}
	}
	return n
}

func hasDigit(s string) bool { return strings.IndexFunc(s, unicode.IsDigit) >= 0 }

// singleToken: one word, e.g. a web-serial pen name ("nobody103"), which the
// filename-shape rule must not refuse.
func singleToken(s string) bool { return len(strings.Fields(s)) == 1 }

// PersonParentheticalHead returns the person of a "Person (Person)" credit
// the classifier leaves alone because the parenthetical is a reader as often
// as a series ("Kevin Hearne (Luke Daniels)", "Robin Hobb (Anne Flosnik)"):
// the head is the writer either way. It is for EVIDENCE naming such a credit
// (a file tag, a sibling's author row), never for judging an author row.
func PersonParentheticalHead(name string) (string, bool) {
	head, paren, ok := splitParenthetical(strings.TrimSpace(name))
	if !ok || !personHead(head) || !personname.LooksLikePersonName(paren) || hasCreditSeparator(paren) {
		return "", false
	}
	if classifyBase(head).Junk() {
		return "", false
	}
	return head, true
}

// IsSurnameFirstInitials reports whether name is the surname-first shape
// CleanedName reads ("Jennsen, GS_ 08 Rubicon"): its clean carries initials
// only, so a caller should let other evidence that disagrees win over it.
func IsSurnameFirstInitials(name string) bool {
	return surnameFirstRe.MatchString(strings.TrimSpace(name))
}

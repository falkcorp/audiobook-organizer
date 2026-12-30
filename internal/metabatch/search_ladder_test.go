// file: internal/metabatch/search_ladder_test.go
// guid: 0c9f3d7e-8b21-4e5a-a1d6-3f7b52c8e904

package metabatch

import (
	"fmt"
	"slices"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/transcribe"
)

// A real credit announcement: parses as a Credits intro with a narrator
// (confidence 0.95), so it clears minTranscriptConfidence.
const ladderIntro = "The Long Halloween written by Harvey Dent, read by Alfred Pennyworth."

// The same title with no credit verb and no "presents": the bare-"by" shape,
// confidence 0.55, under the floor.
const ladderBareIntro = "The Long Halloween by Harvey Dent"

func ladderSources(l SearchLadder) []string {
	out := make([]string, 0, len(l.Rungs))
	for _, r := range l.Rungs {
		out = append(out, r.Source+"="+r.Title)
	}
	return out
}

func TestResolveBatchSearchLadder_TranscriptFirstThenOwnTitleFolderStem(t *testing.T) {
	book := database.Book{
		ID: "b1", Title: "Year One", FilePath: "/library/Lucius Fox/Batman Year One",
		TranscribedTitle: new("The Long Halloween"), TranscribedAuthor: new("Harvey Dent"),
		IntroTranscription: new(ladderIntro),
	}
	files := fakeBookFiles{files: []database.BookFile{{TrackNumber: 1, FilePath: "/library/Lucius Fox/Batman Year One/Hush Opening.m4b"}}}
	l := ResolveBatchSearchLadder(files, &book, nil, true)
	want := []string{
		SearchQuerySourceTranscribedTitle + "=The Long Halloween",
		SearchQuerySourceTitle + "=Year One",
		SearchQuerySourceFolderTitle + "=Batman Year One",
		SearchQuerySourceFileStem + "=Hush Opening",
	}
	if got := ladderSources(l); !slices.Equal(got, want) {
		t.Fatalf("ladder = %v, want %v", got, want)
	}
	if l.Rungs[0].Author != "Harvey Dent" {
		t.Fatalf("transcript rung author = %q, want the heard author", l.Rungs[0].Author)
	}
	if p := l.Primary(); !p.Usable || p.Source != SearchQuerySourceTranscribedTitle || p.Author != "Harvey Dent" {
		t.Fatalf("primary = %+v, want the transcript rung with its author", p)
	}
}

func TestResolveBatchSearchLadder_DeduplicatesAgreeingStandIns(t *testing.T) {
	book := database.Book{ID: "b2", Title: "Hush", FilePath: "/library/Harvey Dent/Hush",
		TranscribedTitle: new("hush"), IntroTranscription: new("Hush written by Harvey Dent, read by Alfred Pennyworth.")}
	l := ResolveBatchSearchLadder(fakeBookFiles{}, &book, nil, true)
	if len(l.Rungs) != 1 || l.Rungs[0].Source != SearchQuerySourceTranscribedTitle {
		t.Fatalf("ladder = %v, want only the transcript rung (own title and folder fold to it)", ladderSources(l))
	}
}

func TestResolveBatchSearchLadder_FlagOffIsTheOldResolver(t *testing.T) {
	book := database.Book{ID: "b3", Title: "Year One", TranscribedTitle: new("The Long Halloween"), IntroTranscription: new(ladderIntro)}
	l := ResolveBatchSearchLadder(fakeBookFiles{}, &book, nil, false)
	old := ResolveCandidateSearchQueryMemo(fakeBookFiles{}, &book, nil)
	if len(l.Rungs) != 1 || l.Rungs[0].Title != old.Title || l.Rungs[0].Source != old.Source {
		t.Fatalf("flag off ladder = %v, want the old resolver's %q (%s)", ladderSources(l), old.Title, old.Source)
	}
	if old.Source != SearchQuerySourceTitle {
		t.Fatalf("old resolver source = %q, want own title first", old.Source)
	}
}

// A publisher jingle, a person's name and a bare "by" announcement are never
// the primary; the ladder then starts at the own title.
func TestResolveBatchSearchLadder_UntrustedTranscriptIsNotPrimary(t *testing.T) {
	cases := []struct {
		name  string
		title string
		raw   *string
	}{
		{"publisher label", "Audible Studios", nil},
		{"publisher imprint", "Brilliance Audio", nil},
		{"bare by announcement under the floor", "The Long Halloween", new(ladderBareIntro)},
		{"publisher label the transcript only repeats", "Audible Studios", new("Audible Studios presents.")},
		{"boilerplate-only transcript", "The Long Halloween", new("This is Audible.")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			book := database.Book{ID: "b4", Title: "Year One", TranscribedTitle: new(c.title), IntroTranscription: c.raw}
			l := ResolveBatchSearchLadder(fakeBookFiles{}, &book, nil, true)
			if len(l.Rungs) == 0 || l.Rungs[0].Source != SearchQuerySourceTitle {
				t.Fatalf("ladder = %v, want it to start at the own title", ladderSources(l))
			}
		})
	}
}

// A stored title an older parser left behind (the label in front, a credit verb
// at the end, another title, none at all) does not cost the book its question:
// the transcript is asked by the title it parses to now. A stored title that
// agrees keeps its stored spelling and author, so the question is unchanged.
func TestResolveBatchSearchLadder_TranscriptParsedNowReplacesAStaleStoredTitle(t *testing.T) {
	stored := func(title string) *string {
		if title == "" {
			return nil
		}
		return new(title)
	}
	cases := []struct{ name, title, author, wantTitle, wantAuthor string }{
		{"label in front", "Macmillan Audio Presents The Long Halloween", "H. Dent", "The Long Halloween", "Harvey Dent"},
		{"credit verb at the end", "The Long Halloween Written", "", "The Long Halloween", "Harvey Dent"},
		{"another title", "Dark Victory", "", "The Long Halloween", "Harvey Dent"},
		{"none stored", "", "", "The Long Halloween", "Harvey Dent"},
		{"agrees", "The long halloween", "H. Dent", "The long halloween", "H. Dent"},
	}
	for _, c := range cases {
		for _, onFile := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/file=%v", c.name, onFile), func(t *testing.T) {
				book := database.Book{ID: "b4p", Title: "Year One"}
				files, source := fakeBookFiles{}, SearchQuerySourceTranscribedTitle
				if onFile {
					source = SearchQuerySourceFileTranscribedText
					files = fakeBookFiles{files: []database.BookFile{{ID: "f1", BookID: "b4p", FilePath: "/lib/a/one.m4b",
						TranscribedTitle: stored(c.title), TranscribedAuthor: stored(c.author), IntroTranscription: new(ladderIntro)}}}
				} else {
					book.TranscribedTitle, book.TranscribedAuthor, book.IntroTranscription = stored(c.title), stored(c.author), new(ladderIntro)
				}
				l := ResolveBatchSearchLadder(files, &book, nil, true)
				if len(l.Rungs) < 2 || l.Rungs[0].Source != source || l.Rungs[0].Title != c.wantTitle || l.Rungs[0].Author != c.wantAuthor {
					t.Fatalf("ladder = %+v, want %q by %q first", l.Rungs, c.wantTitle, c.wantAuthor)
				}
				if l.Rungs[1].Title != "Year One" {
					t.Fatalf("second rung = %+v, want the own title", l.Rungs[1])
				}
			})
		}
	}
}

// With no transcript text there is nothing to re-check. A title the book
// already has is then never overridden by the stored transcribed title (the
// ruling counts a transcript only when ClassifyIntro confirms it); a book
// WITHOUT a searchable title keeps using it as its stand-in, as the earlier
// resolver did.
func TestResolveBatchSearchLadder_StoredTitleWithoutTranscriptText(t *testing.T) {
	has := database.Book{ID: "b5", Title: "Year One", TranscribedTitle: new("The Long Halloween")}
	l := ResolveBatchSearchLadder(fakeBookFiles{}, &has, nil, true)
	if len(l.Rungs) == 0 || l.Rungs[0].Source != SearchQuerySourceTitle {
		t.Fatalf("book with its own title: ladder = %v, want it to start at the own title", ladderSources(l))
	}
	for _, r := range l.Rungs {
		if r.Source == SearchQuerySourceTranscribedTitle {
			t.Fatalf("an unverifiable transcript became a rung: %v", ladderSources(l))
		}
	}
	lacks := database.Book{ID: "b5b", Title: "", TranscribedTitle: new("The Long Halloween")}
	l = ResolveBatchSearchLadder(fakeBookFiles{}, &lacks, nil, true)
	if len(l.Rungs) == 0 || l.Rungs[0].Source != SearchQuerySourceTranscribedTitle {
		t.Fatalf("book without a title: ladder = %v, want the transcript stand-in first", ladderSources(l))
	}
}

// minTranscriptConfidence is derived from the classifier's own outputs, not
// from a number: it must refuse the uncorroborated bare "<title> by <author>"
// announcement and admit every corroborated shape (a "presents" line, a credit
// verb, an explicit narrator). If the classifier is recalibrated this fails
// instead of silently moving the floor.
func TestMinTranscriptConfidence_SitsBetweenTheClassifiersOutputs(t *testing.T) {
	conf := func(text string) float64 {
		c := transcribe.ClassifyIntro(text, transcribe.UnknownPosition)
		if c.Kind != transcribe.IntroKindCredits {
			t.Fatalf("%q classified %v, want Credits", text, c.Kind)
		}
		return c.Confidence
	}
	bare := conf(ladderBareIntro)
	presents := conf("Audible Studios presents The Long Halloween by Harvey Dent")
	verb := conf("The Long Halloween written by Harvey Dent")
	narrated := conf(ladderIntro)
	if !(bare < minTranscriptConfidence) {
		t.Errorf("bare-by confidence %.2f must be under the floor %.2f", bare, minTranscriptConfidence)
	}
	for name, c := range map[string]float64{"presents": presents, "credit verb": verb, "narrator": narrated} {
		if c < minTranscriptConfidence {
			t.Errorf("%s confidence %.2f is under the floor %.2f", name, c, minTranscriptConfidence)
		}
	}
}

// A part row gets no rung: its set's transcription names the whole work.
func TestResolveBatchSearchLadder_PartRowGetsNoRung(t *testing.T) {
	book := database.Book{ID: "b6", Title: "06 Chapter 6", FilePath: "/library/Lucius Fox/Batman Year One/06 Chapter 6.mp3",
		TranscribedTitle: new("Batman Year One"), IntroTranscription: new("Batman Year One written by Lucius Fox, read by Alfred Pennyworth.")}
	files := fakeBookFiles{dir: map[string]string{
		"b6": book.FilePath, "b7": "/library/Lucius Fox/Batman Year One/05 Chapter 5.mp3", "b8": "/library/Lucius Fox/Batman Year One/07 Chapter 7.mp3",
	}}
	l := ResolveBatchSearchLadder(files, &book, nil, true)
	if len(l.Rungs) != 0 || l.SkipKind != SkipKindSiblingPart {
		t.Fatalf("ladder = %v skip %q, want no rung and %q", ladderSources(l), l.SkipKind, SkipKindSiblingPart)
	}
}

func TestTranscriptSettings(t *testing.T) {
	if !TranscriptFirstSearchEnabled(nil) || TranscriptReaskPerTick(nil) != DefaultTranscriptReaskPerTick {
		t.Fatalf("defaults must be on and %d", DefaultTranscriptReaskPerTick)
	}
	st := settingStub{SettingTranscriptFirstSearch: "off", SettingTranscriptReaskPerTick: "0"}
	if TranscriptFirstSearchEnabled(st) {
		t.Fatal("flag set to off must disable the ladder")
	}
	if TranscriptReaskPerTick(st) != 0 {
		t.Fatal("0 means unlimited")
	}
	if TranscriptReaskPerTick(settingStub{SettingTranscriptReaskPerTick: "junk"}) != DefaultTranscriptReaskPerTick {
		t.Fatal("an unreadable cap falls back to the default")
	}
}

type settingStub map[string]string

func (s settingStub) GetSetting(key string) (*database.Setting, error) {
	v, ok := s[key]
	if !ok {
		return nil, nil
	}
	return &database.Setting{Key: key, Value: v}, nil
}

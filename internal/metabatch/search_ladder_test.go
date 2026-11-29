// file: internal/metabatch/search_ladder_test.go
// version: 1.0.0
// guid: 0c9f3d7e-8b21-4e5a-a1d6-3f7b52c8e904
// last-edited: 2026-11-29

package metabatch

import (
	"slices"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// A real credit announcement: parses as a Credits intro with a narrator
// (confidence 0.95), so it clears minTranscriptConfidence.
const ladderIntro = "The Long Halloween written by Jeph Loeb, read by Alfred Pennyworth."

// The same title with no credit verb and no "presents": the bare-"by" shape,
// confidence 0.55, under the floor.
const ladderBareIntro = "The Long Halloween by Jeph Loeb"

func ladderSources(l SearchLadder) []string {
	out := make([]string, 0, len(l.Rungs))
	for _, r := range l.Rungs {
		out = append(out, r.Source+"="+r.Title)
	}
	return out
}

func TestResolveBatchSearchLadder_TranscriptFirstThenOwnTitleFolderStem(t *testing.T) {
	book := database.Book{
		ID: "b1", Title: "Year One", FilePath: "/library/Frank Miller/Batman Year One",
		TranscribedTitle: new("The Long Halloween"), TranscribedAuthor: new("Jeph Loeb"),
		IntroTranscription: new(ladderIntro),
	}
	files := fakeBookFiles{files: []database.BookFile{{TrackNumber: 1, FilePath: "/library/Frank Miller/Batman Year One/Hush Opening.m4b"}}}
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
	if l.Rungs[0].Author != "Jeph Loeb" {
		t.Fatalf("transcript rung author = %q, want the heard author", l.Rungs[0].Author)
	}
	if p := l.Primary(); !p.Usable || p.Source != SearchQuerySourceTranscribedTitle || p.Author != "Jeph Loeb" {
		t.Fatalf("primary = %+v, want the transcript rung with its author", p)
	}
}

func TestResolveBatchSearchLadder_DeduplicatesAgreeingStandIns(t *testing.T) {
	book := database.Book{ID: "b2", Title: "Hush", FilePath: "/library/Jeph Loeb/Hush",
		TranscribedTitle: new("hush"), IntroTranscription: new("Hush written by Jeph Loeb, read by Alfred Pennyworth.")}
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

// A publisher jingle, a person's name, a bare "by" announcement and a title
// the stored transcript no longer parses to are never the primary; the
// ladder then starts at the own title.
func TestResolveBatchSearchLadder_UntrustedTranscriptIsNotPrimary(t *testing.T) {
	cases := []struct {
		name  string
		title string
		raw   *string
	}{
		{"publisher label", "Audible Studios", nil},
		{"publisher imprint", "Brilliance Audio", nil},
		{"bare by announcement under the floor", "The Long Halloween", new(ladderBareIntro)},
		{"stored title the transcript no longer parses to", "Dark Victory", new(ladderIntro)},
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

// With no transcript text to re-check, a stored title that passed the parser
// when it was stored stands.
func TestResolveBatchSearchLadder_StoredTitleWithoutTranscriptTextStands(t *testing.T) {
	book := database.Book{ID: "b5", Title: "Year One", TranscribedTitle: new("The Long Halloween")}
	l := ResolveBatchSearchLadder(fakeBookFiles{}, &book, nil, true)
	if len(l.Rungs) == 0 || l.Rungs[0].Source != SearchQuerySourceTranscribedTitle {
		t.Fatalf("ladder = %v, want the transcript rung first", ladderSources(l))
	}
}

// A part row gets no rung: its set's transcription names the whole work.
func TestResolveBatchSearchLadder_PartRowGetsNoRung(t *testing.T) {
	book := database.Book{ID: "b6", Title: "06 Chapter 6", FilePath: "/library/Frank Miller/Batman Year One/06 Chapter 6.mp3",
		TranscribedTitle: new("Batman Year One"), IntroTranscription: new("Batman Year One written by Frank Miller, read by Alfred Pennyworth.")}
	files := fakeBookFiles{dir: map[string]string{
		"b6": book.FilePath, "b7": "/library/Frank Miller/Batman Year One/05 Chapter 5.mp3", "b8": "/library/Frank Miller/Batman Year One/07 Chapter 7.mp3",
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

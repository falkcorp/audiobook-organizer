// file: internal/wholebooks/wholebooks_test.go
// guid: 0cdc6ecb-c92f-416d-897e-f4c5a1ab8e10

package wholebooks

import "testing"

const h = 3600

func f(name, title, album string, hours float64) File {
	return File{Name: name, Title: title, Album: album, DurationSec: int(hours * h)}
}

// The cases are prod shapes from the 2026-12-20 census (titles and names as
// the files carry them, durations rounded).
func TestDetect(t *testing.T) {
	cases := []struct {
		name  string
		files []File
		books int // 0 = not several
	}{
		{"death cultivator: numbered titles, shared album", []File{
			f("Death Cultivator - 01.m4b", "Death Cultivator 1", "Death Cultivator - Eden Hudson", 9.38),
			f("Death Cultivator - 02.m4b", "Death Cultivator 2", "Death Cultivator - Eden Hudson", 9.20),
			f("Death Cultivator - 03.m4b", "Death Cultivator 3", "Death Cultivator - Eden Hudson", 9.10),
		}, 3},
		{"death cultivator with the mp3 edition of book 1 beside it", []File{
			f("Death Cultivator - 01.m4b", "Death Cultivator 1", "Death Cultivator - Eden Hudson", 9.3803),
			f("Death Cultivator - 02.m4b", "Death Cultivator 2", "Death Cultivator - Eden Hudson", 9.20),
			f("Death Cultivator - 03.m4b", "Death Cultivator 3", "Death Cultivator - Eden Hudson", 9.10),
			f("Death Cultivator.mp3", "Death Cultivator", "Death Cultivator", 9.3798),
		}, 3},
		{"drizzt: book numbers in names beat 1/3 part tags", []File{
			f("Legend of Drizzt - Book 14, The Hunter's Blades Trilogy, The", "The Lone Drow - 1/3", "Legend of Drizzt", 12.97),
			f("Legend of Drizzt - Book 15, The Hunter's Blades Trilogy, The", "The Lone Drow - 2/3", "Legend of Drizzt", 13.16),
			f("Legend of Drizzt - Book 16, The Hunter's Blades Trilogy, The", "The Lone Drow - 3/3", "Legend of Drizzt", 12.64),
		}, 3},
		{"rebel moon part one and part two are two novels", []File{
			f("01 Rebel Moon Part One", "Rebel Moon: Part One - A Child of Fire", "Rebel Moon", 7.44),
			f("02 Rebel Moon Part Two", "Rebel Moon: Part Two - The Scargiver", "Rebel Moon", 5.42),
		}, 2},
		{"cape end romance 1 and 2", []File{
			f("Cape End Romance 2_ Summer's Cove 1", "Cape End Romance 2: Summer's Cove", "Cape End Romance", 9.28),
			f("1-01 Cape End Romance 1_ Winter's Ha 1", "Cape End Romance 1: Winter's Harbor", "Cape End Romance", 9.73),
		}, 2},
		{"rise of magic: four different titles", []File{
			f("01 Restriction - 01", "01 Restriction", "The Rise of Magic", 8.01),
			f("01 Restriction - 02", "02 Reawakening", "The Rise of Magic", 9.19),
			f("01 Restriction - 03", "Rise of Magic Bk 3", "Rise of Magic bk 3", 8.80),
			f("01 Restriction - 04", "Revolution", "Rise of Magic bk 4", 8.08),
		}, 4},
		{"spice and wolf: untitled volumes, numbered albums", []File{
			f("Spice and Wolf Vol 02 (1080p HD)", "", "Spice and Wolf, Vol. 02", 6.86),
			f("Spice and Wolf Vol 03 (1080p HD)", "", "Spice and Wolf, Vol. 03", 6.30),
		}, 2},
		{"series titles with disc-track stems", []File{
			f("1-01 Santa Olivia 1_ Santa Olivia", "Santa Olivia 1: Santa Olivia", "Santa Olivia", 12.86),
			f("1-01 Santa Olivia 2_ Saints Astray", "Santa Olivia 2: Saints Astray", "Santa Olivia", 14.34),
		}, 2},
		{"darth bane: distinct titles, one album, 1-0N stems", []File{
			f("1-01", "Path of Destruction", "Darth Bane trilogy", 12.14),
			f("1-02", "Rule of Two (Book 02)", "Darth Bane trilogy", 10.21),
			f("1-03", "Dynasty of Evil", "Darth Bane trilogy", 9.38),
		}, 3},
		{"a bare title cannot bridge numbered arcs", []File{
			f("Mother of Learning - 01", "Mother of Learning Arc 1", "", 22.9),
			f("Mother of Learning - 02", "Mother of Learning Arc 2", "", 25.2),
			f("Mother of Learning - 03", "Mother of Learning", "", 27.2),
		}, 2},

		{"glued Part1", []File{
			f("ProdigyUnabridgedPart1", "ProdigyUnabridgedPart1", "Prodigy", 5.18),
			f("ProdigyUnabridgedPart2", "ProdigyUnabridgedPart2", "Prodigy", 5.02),
		}, 0},
		{"leading number numbers the part", []File{
			f("a", "1 - The Diamond Throne", "", 7.65),
			f("b", "2 - The Diamond Throne", "", 7.51),
		}, 0},
		{"zero-padded trailing number numbers the part", []File{
			f("a", "Madness of the Fallen 01", "Godling Chronicles 5", 6.02),
			f("b", "Madness of the Fallen 02", "Godling Chronicles 5", 6.45),
		}, 0},
		{"novellas beside a shorter story are one collection", []File{
			f("Intro", "Intro", "", 0.02),
			f("a", "The Fifth Head of Cerberus", "", 3.02),
			f("b", "A Story by John V. Marsch", "", 2.50),
			f("c", "V. R. T.", "", 4.21),
		}, 0},
		{"series prefix and (Unabridged) on two parts of one book", []File{
			f("a", "1 - Shadow and Bone - 2 - Siege and Storm", "Shadow and Bone - 2 - Siege and Storm", 6.16),
			f("b", "Siege and Storm (Unabridged) Part 2", "Shadow and Bone - 2 - Siege and Storm", 5.67),
		}, 0},
		{"a plural is the same title", []File{
			f("a", "Souls of the Fire", "Soul of the Fire", 7.32),
			f("b", "Soul of the Fire - Part 1", "Soul of the Fire", 12.44),
			f("c", "Soul of the Fire - Part 2", "Soul of the Fire", 12.52),
		}, 0},
		{"two-part book, k_N titles", []File{
			f("The Atlantis Plague - 01_copy2", "The Atlantis Plague - 1_2", "The Atlantis Plague", 5.76),
			f("The Atlantis Plague - 02_copy2", "The Atlantis Plague - 2_2", "The Atlantis Plague", 7.38),
		}, 0},
		{"pt markers", []File{
			f("Raksura 2 - The Serpent Sea pt 1", "Raksura 2 - The Serpent Sea  pt 1", "", 7.57),
			f("Raksura 2 - The Serpent Sea pt 2", "Raksura 2 - The Serpent Sea  pt 2", "", 6.58),
		}, 0},
		{"same title on every part", []File{
			f("The Recruitment - 01", "The Recruitment Rise of the Free Fleet", "x", 5.95),
			f("The Recruitment - 02", "The Recruitment Rise of the Free Fleet", "x", 5.95),
			f("The Recruitment - 03", "The Recruitment Rise of the Free Fleet", "x", 3.45),
		}, 0},
		{"same book number, two parts", []File{
			f("Intrepid - Kris Longknife, Book 6 - 01", "Intrepid: Kris Longknife, Book 6 - 1_2", "Intrepid", 7.43),
			f("Intrepid - Kris Longknife, Book 6 - 02", "Intrepid: Kris Longknife, Book 6 - 2_2", "Intrepid", 6.82),
		}, 0},
		{"volume 5 in parts", []File{
			f("Painting the Mists Volume 5 Part 1", "Painting the Mists Volume 5 Part 1", "", 10.6),
			f("Painting the Mists Volume 5 Part 2", "Painting the Mists Volume 5 Part 2", "", 11.2),
		}, 0},
		{"wrong album tag does not outvote agreeing titles", []File{
			f("An Oath of Brothers", "The Sorcerer's Ring - 14 - An Oath of Brothers", "An Oath of Brothers", 9.20),
			f("01 The Sorcerer's Ring - 14 - An Oat", "The Sorcerer's Ring - 14 - An Oath of Brothers", "The Sorcerer's Ring - 01 - A Quest of Heroes", 9.60),
		}, 0},
		{"chapter ranges and a stray number are one book", []File{
			f("1-01 Branding Her_ 1-6 1", "Branding Her: 1-6", "Branding Her", 7.84),
			f("2-01 Branding Her_ 7-13 1", "Branding Her 1 - 1/4", "Branding Her", 9.51),
		}, 0},
		{"one title inside the other", []File{
			f("2", "Unstable Prototypes - 1/2", "", 7.76),
			f("02 Big Sigma - 2 - Unstable Prototyp", "Big Sigma - 2 - Unstable Prototypes - 02", "Big Sigma", 10.56),
		}, 0},
		{"two copies of one book", []File{
			{Name: "Eclipse.mp3", Title: "Eclipse", DurationSec: 31000, Size: 100},
			{Name: "Eclipse_copy1.mp3", Title: "Eclipse", DurationSec: 31000, Size: 100},
		}, 0},
		{"copies with different titles are still one book", []File{
			{Name: "a.mp3", Title: "Alpha", DurationSec: 33767},
			{Name: "b.m4b", Title: "Beta", DurationSec: 33769},
		}, 0},
		{"short chapters never count", []File{
			f("Ch 1", "One", "", 0.5), f("Ch 2", "Two", "", 0.5), f("Ch 3", "Three", "", 0.5),
		}, 0},
		{"one long file among chapters", []File{
			f("Book", "Alpha", "", 9), f("Extra", "Beta", "", 0.2),
		}, 0},
		{"an untitled file gives no title evidence", []File{
			f("a", "Alpha", "", 9), f("b", "", "", 8),
		}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := Detect(tc.files)
			if tc.books == 0 {
				if v.Several {
					t.Fatalf("Several = true (%s, %d books, groups %v), want false", v.Reason, v.Books, v.Groups)
				}
				return
			}
			if !v.Several || v.Books != tc.books {
				t.Fatalf("got Several=%v Books=%d (%s), want %d books", v.Several, v.Books, v.Reason, tc.books)
			}
		})
	}
}

func TestDetectGroupsKeepCopiesTogether(t *testing.T) {
	v := Detect([]File{
		f("Death Cultivator - 01.m4b", "Death Cultivator 1", "", 9.3803),
		f("Death Cultivator - 02.m4b", "Death Cultivator 2", "", 9.20),
		f("Death Cultivator.mp3", "Death Cultivator", "", 9.3798),
	})
	if !v.Several || len(v.Groups) != 2 || len(v.Groups[0]) != 2 || v.Groups[0][1] != 2 {
		t.Fatalf("groups = %v, want [[0 2] [1]]", v.Groups)
	}
}

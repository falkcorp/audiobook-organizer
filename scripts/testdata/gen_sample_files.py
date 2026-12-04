#!/usr/bin/env python3
# file: scripts/testdata/gen_sample_files.py
# version: 1.0.0
# guid: 7d1f0c52-3b9e-4a86-9c2d-5e8a41b6f3a7

"""Generate testdata/sample-1000-files.txt, a synthetic library listing.

The listing is fully fabricated (Batman authors-as-characters, Batman storyline
titles, neutral /library/audiobooks root); it replaces an earlier raw dump of a
real library. It reproduces the shape the consumers depend on
(internal/organizer/realworld_test.go): 1000 unique, sorted lines; ~88% audio
files (mostly .mp3, some .m4b); 4 to 9 path separators; "Author - Title" names,
"Series Book N" names, numbered chapters ("Chapter 16", "NN of MM"), bracketed
/ parenthesised decorations, ".~tmp~" dirs, non-ASCII punctuation, and a tail
of non-audio files (.jpg .cue .epub .pdf .nfo .txt ...).

Deterministic: same seed, same output. Run from anywhere:
    python3 scripts/testdata/gen_sample_files.py
"""

import random
from pathlib import Path

SEED = 20261203
COUNT = 1000
ROOT = "/library/audiobooks"

AUTHORS = [
    "Alfred Pennyworth",
    "Barbara Gordon",
    "Selina Kyle",
    "Lucius Fox",
    "Harvey Bullock",
    "Renee Montoya",
    "Dick Grayson",
    "Jason Todd",
    "Tim Drake",
    "Damian Wayne",
    "Stephanie Brown",
    "Cassandra Cain",
    "Leslie Thompkins",
    "Vicki Vale",
    "Harleen Quinzel",
    "Oswald Cobblepot",
    "Edward Nygma",
    "Pamela Isley",
    "Waylon Jones",
    "Victor Zsasz",
    "Kate Kane",
    "Luke Fox",
    "Jim Gordon",
    "Talia al Ghul",
    "Julia Pennyworth",
]
NARRATORS = ["Alfred Pennyworth", "Lucius Fox", "Leslie Thompkins", "Renee Montoya"]
# Batman storylines. Series-style (multi-book) and single titles.
SERIES = [
    "Court of Owls",
    "Knightfall",
    "Hush",
    "The Long Halloween",
    "Year One",
    "Zero Year",
    "No Mans Land",
    "Batman Eternal",
    "Death of the Family",
    "Under the Red Hood",
    "Gotham Central",
    "Arkham Asylum",
]
TITLES = [
    "A Death in the Family",
    "The Killing Joke",
    "Dark Victory",
    "Heart of Hush",
    "Endgame",
    "Night of the Owls",
    "City of Owls",
    "The Black Mirror",
    "Batman and Son",
    "Face the Face",
    "Lonely Place of Dying",
    "Contagion",
    "Cataclysm",
    "Terror",
    "Broken City",
    "Venom",
    "Haunted Knight",
    "Gothic",
    "The Cult",
    "Strange Apparitions",
    "Blind Justice",
    "Bruce Wayne Murderer",
    "Battle for the Cowl",
    "R.I.P.",
    "The Cat and the Bat",
    "Absolute Power",
    "Knightmare",
    "Blackgate Breakout",
    "Joker's Wild",
    "Nocturne",
    "Snow",
    "Mad Love",
    "Crime Alley",
    "The Widening Gyre",
    "Gotham by Gaslight",
    "The Dark Knight Returns",
    "Shadow of the Bat",
]
YEARS = list(range(1939, 2024))


def pad(n, w=2):
    return str(n).zfill(w)


class Gen:
    def __init__(self, seed):
        self.r = random.Random(seed)
        self.out = set()

    def pick(self, seq):
        return self.r.choice(seq)

    def add(self, path):
        self.out.add(path)

    # Each template emits a handful of lines (chapters of one book) so the
    # listing looks like a sampled library rather than 1000 unrelated files.
    def chaptered_book(self, base, folder, stem, ext, style, nmax):
        total = self.r.randint(12, nmax)
        for _ in range(self.r.randint(1, 3)):
            n = self.r.randint(1, total)
            if style == "chapter":
                name = f"Chapter {pad(n)}"
            elif style == "dash":
                name = f"{stem} - {pad(n, 3)}"
            elif style == "of":
                name = f"{stem} {pad(n, 3)} of {pad(total, 3)}"
            elif style == "num":
                name = f"{pad(n)} - {stem}"
            else:
                name = f"{stem} part{n}"
            self.add(f"{base}/{folder}/{name}.{ext}")

    def t_author_year_read_by(self):
        a, t, y = self.pick(AUTHORS), self.pick(TITLES), self.pick(YEARS)
        nar = self.pick(NARRATORS)
        self.chaptered_book(
            f"{ROOT}/newbooks/audiobooks/{a}", f"{y} - {t} (read by {nar})", t, "mp3", "chapter", 60
        )

    def t_series_numbered(self):
        s, t = self.pick(SERIES), self.pick(TITLES)
        n = self.r.randint(1, 9)
        self.chaptered_book(
            f"{ROOT}/newbooks/audiobooks/{s} Series", f"{pad(n)} {t}", t, "mp3", "dash", 40
        )

    def t_series_book_dir(self):
        s, t = self.pick(SERIES), self.pick(TITLES)
        n = self.r.randint(1, 9)
        self.chaptered_book(
            f"{ROOT}/newbooks/audiobooks/{s}",
            f"Book {n} {t}",
            f"{t} {s}, Book {n}",
            "mp3",
            "dash",
            120,
        )

    def t_author_series_m4b(self):
        a, s, t = self.pick(AUTHORS), self.pick(SERIES), self.pick(TITLES)
        n = self.r.randint(1, 8)
        folder = f"{a} - {t} Book {n} of {s} (Unabridged, M4B, Chapterized)"
        self.chaptered_book(f"{ROOT}/abooks", folder, f"{t} Book {n} of {s}", "m4b", "dash", 160)

    def t_collection_nested(self):
        a, s, t = self.pick(AUTHORS), self.pick(SERIES), self.pick(TITLES)
        n = self.r.randint(1, 6)
        stem = f"{a} - {t}"
        self.chaptered_book(
            f"{ROOT}/abooks/Collection - {a}/{s} Series", f"Book {n} - {t}", stem, "mp3", "of", 140
        )

    def t_tagged_dir(self):
        a, t, y = self.pick(AUTHORS), self.pick(TITLES), self.pick(YEARS)
        bit = self.pick([64, 96, 128, 192])
        mb = self.r.randint(60, 400)
        h, m, s = self.r.randint(1, 20), self.r.randint(0, 59), self.r.randint(0, 59)
        folder = f"{y} - {t} [{a.split()[-1]}] (V) {bit}k {pad(h)}.{pad(m)}.{pad(s)} {{{mb}mb}}"
        for _ in range(self.r.randint(1, 3)):
            n = self.r.randint(1, 30)
            ttl = self.pick(["Prologue", "Foreword", "Interlude", "End", "Epilogue"])
            self.add(f"{ROOT}/newbooks/audiobooks/{folder}/{pad(n)} {ttl}.mp3")

    def t_itunes(self):
        a, t = self.pick(AUTHORS), self.pick(TITLES)
        total = self.r.randint(20, 300)
        n = self.r.randint(1, total)
        tmp = self.pick(["", "", ".~tmp~/"])
        ext = self.pick(["mp3", "mp3", "m4b"])
        name = self.pick(
            [f"{pad(n, 3)} {t} - {pad(n, 3)} of {total}", f"{pad(n)} {t}", f"{n} {t} - {n}"]
        )
        self.add(f"{ROOT}/itunes/iTunes Media/Audiobooks/{a}/{tmp}{name}.{ext}")

    def t_unicode(self):
        # The author draw is unused but kept: dropping it shifts the RNG
        # stream and changes every later line of the listing.
        _a, s, t = self.pick(AUTHORS), self.pick(SERIES), self.pick(TITLES)
        vol = self.r.randint(1, 5)
        asin = "B0" + "".join(self.r.choice("ABCDEFGHJKLMNPQRSTUVWXYZ0123456789") for _ in range(8))
        folder = f"{pad(self.r.randint(1, 30))}-{pad(self.r.randint(1, 12))}-{self.r.randint(100, 199)}-m4b-{t} Vol {vol}-{vol + 1}"
        n = self.r.randint(1, 40)
        name = f"{t} Vol {vol}꞉ A {s} Adventure [{asin}] - {pad(n, 3)} - Chapter {n}"
        self.add(f"{ROOT}/newbooks/audiobooks/{folder}/{name}.m4b")

    def t_deep_series(self):
        a, s, t = self.pick(AUTHORS), self.pick(SERIES), self.pick(TITLES)
        era = self.pick(["1 Early Years", "2 Rise of the Cowl", "3 Modern Age"])
        n = self.r.randint(1, 30)
        folder = f"{pad(n)} - {t} ({s} Book {self.r.randint(1, 5)})"
        ext = self.pick(["mp3", "mp3", "m4b"])
        self.add(
            f"{ROOT}/newbooks/audiobooks/Audiobooks/{a}/{era}/{folder}/{t} - Part {self.r.randint(1, 20)}.{ext}"
        )

    def t_cover_extras(self):
        a, t = self.pick(AUTHORS), self.pick(TITLES)
        base = f"{ROOT}/newbooks/audiobooks/{a}/{t}"
        kind = self.r.random()
        if kind < 0.55:
            self.add(
                f"{base}/{self.pick(['Cover', 'Folder', 'Back', 'Booklet ' + str(self.r.randint(1, 8))])}.jpg"
            )
        elif kind < 0.7:
            self.add(f"{base}/{t}.cue")
        elif kind < 0.78:
            self.add(f"{base}/info.nfo")
        elif kind < 0.9:
            self.add(f"{base}/{self.pick(['info', 'readme', 'notes'])}.txt")
        else:
            self.add(f"{base}/{t}.m3u")

    def t_ebook(self):
        a, t = self.pick(AUTHORS), self.pick(TITLES)
        ext = self.pick(["epub", "epub", "pdf", "mobi", "cbz", "cbr", "pdf"])
        form = self.r.random()
        if form < 0.4:
            self.add(f"{ROOT}/eb2/{a.split()[-1]}, {a.split()[0]} - {t}.{ext}")
        elif form < 0.7:
            self.add(f"{ROOT}/abooks/{a} {t}/{a} {t}.{ext}")
        else:
            self.add(
                f"{ROOT}/comics/{t}/Extras/Maps/Map {self.r.randint(1, 9)}.{ext if ext in ('cbz', 'cbr') else 'jpg'}"
            )


TEMPLATES = [
    ("t_author_year_read_by", 10),
    ("t_series_numbered", 16),
    ("t_series_book_dir", 10),
    ("t_author_series_m4b", 9),
    ("t_collection_nested", 8),
    ("t_tagged_dir", 9),
    ("t_itunes", 12),
    ("t_unicode", 4),
    ("t_deep_series", 10),
    ("t_cover_extras", 11),
    ("t_ebook", 9),
]


def generate(seed=SEED, count=COUNT):
    g = Gen(seed)
    names, weights = zip(*TEMPLATES)
    while len(g.out) < count:
        getattr(g, g.r.choices(names, weights)[0])()
    # Trim overshoot deterministically so the line count is exact.
    lines = sorted(g.out)
    if len(lines) > count:
        keep = set(g.r.sample(lines, count))
        lines = [x for x in lines if x in keep]
    return lines


def main():
    out = Path(__file__).resolve().parents[2] / "testdata" / "sample-1000-files.txt"
    lines = generate()
    out.write_text("\n".join(lines) + "\n", encoding="utf-8")
    exts = {}
    for p in lines:
        e = Path(p).suffix.lower()
        exts[e] = exts.get(e, 0) + 1
    print(f"wrote {len(lines)} lines to {out}")
    for e, c in sorted(exts.items(), key=lambda x: -x[1]):
        print(f"  {e:8s} {c}")


if __name__ == "__main__":
    main()

// file: internal/versionprimary/rank.go
// guid: c2a14de5-3125-41f3-a4e8-e0126c71293f

// Package versionprimary is the ONE rule for which member of a version group
// is its primary. Before 2026-09-24 four places answered that question with
// "the earliest-created live member" (reconcile.ElectMissingPrimaries,
// dedup-books' primary hand-off, vgUnlinkOutliers, regroup-apply's
// pickPrimary). In the common organize-collision pair the earliest member is
// the organized_source copy, which ABS does not list, so a repair that used
// that rule kept the book hidden.
//
// The rule (owner direction 2026-09-24): an m4b with chapters beats an m4b
// without chapters, which beats good metadata, which beats every other
// format. Only a member ABS can show is ever crowned: a live, organized book
// whose files are all present under the library root. When a better copy
// exists only outside the library, the group is HELD for the owner rather
// than crowned with the worse copy.
//
// Before any of that, what is left of a book (one m4b of a set whose other
// files are gone) ranks below every whole copy: the rule compares two copies
// of one book, and a fragment is not a copy of it (fragmentOf).
//
// This file is pure: Elect takes each member's book row and the signals
// signals.go loaded for it, and decides. Nothing here reads the store or the
// disk.
package versionprimary

import (
	"slices"
	"sort"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Content tiers, best first. TierNone is a member whose content cannot be
// judged: no active book_file row, or an active row whose file is not on
// disk. It never beats anything and never makes a group held.
const (
	TierNone          = 0
	TierOther         = 1 // several files, or a single non-m4b/m4a file
	TierM4BNoChapters = 2 // one m4b/m4a with 0 or 1 chapters, or an unknown count
	TierM4BChapters   = 3 // one m4b/m4a with more than one chapter
)

// ChapterSource says where a member's chapter count came from.
type ChapterSource string

const (
	// ChapterSourceNA: the member is not a single m4b/m4a file, so its
	// chapter count does not affect its tier and was not read.
	ChapterSourceNA ChapterSource = "n/a"
	// ChapterSourceProbe: ffprobe -show_chapters on the file.
	ChapterSourceProbe ChapterSource = "probe"
	// ChapterSourceTable: the chapters:<bookID> row, used only when the
	// probe failed.
	ChapterSourceTable ChapterSource = "table"
	// ChapterSourceUnknown: the probe failed and the table has no row. A
	// missing table row is NOT "no chapters" (organize never writes it), so
	// this ranks as TierM4BNoChapters and is flagged in the report.
	ChapterSourceUnknown ChapterSource = "unknown"
)

// Decision kinds.
const (
	DecisionElect     = "elect"
	DecisionAlreadyOK = "already_ok"
	DecisionHeld      = "held"
)

// Hold reasons. A held group is never written.
const (
	// HoldBetterCopyNotInLibrary: a live member that is not eligible has a
	// strictly higher content tier than every eligible member, or is the whole
	// book where every eligible member is a fragment of it. Crowning an
	// eligible member would promote the worse copy; the owner decides whether
	// to organize the better one or restore the library copy from it.
	HoldBetterCopyNotInLibrary = "better_copy_not_in_library"
	// HoldNeedsOrganizeOrRestore: no member is eligible at all.
	HoldNeedsOrganizeOrRestore = "needs_organize_or_restore"
)

// Ineligibility reasons, reported per member.
const (
	IneligibleNotLive         = "not_live"
	IneligibleNotOrganized    = "not_organized"
	IneligibleNoActiveFiles   = "no_active_files"
	IneligibleFilesMissing    = "files_missing_on_disk"
	IneligibleOutsideLibrary  = "files_outside_library_root"
	unknownAuthorPenalty      = 1000
	runtimeMatchTolerancePerc = 2
	longestPartSec            = 3 * 3600
)

// Signals is what signals.go measured for one member. The zero value is a
// member with no active files.
type Signals struct {
	// Live: not soft-deleted, and not a merge loser whose survivor is alive
	// (Electable).
	Live bool
	// ActiveFiles counts the member's book_file rows that are not flagged
	// Missing. Book.FilePath is never consulted: it is stale on renamed
	// books (2026-09-23 sample: 7 of 36 organized rows named a file that did
	// not exist while every active book_file did).
	ActiveFiles int
	// FilesMissingOnDisk counts active rows whose path does not stat as a
	// regular file.
	FilesMissingOnDisk int
	// FilesLost counts rows flagged Missing that match no active row: content
	// the book had and the disk lacks. An m4b made from a set of mp3s also
	// leaves such rows, so on its own it does not mean audio is gone; compare
	// PresentSec with another copy (LostMostOf).
	FilesLost int
	// LostOnlyRepeats: every row flagged Missing is a second copy of a part that
	// is still on disk, so no audio is gone (lostOnlyRepeats).
	LostOnlyRepeats bool
	// PresentSec is the known length of the active rows alone (0 = unknown),
	// where RuntimeSec counts lost chapters too.
	PresentSec int
	// AudioSec is the summed known length of the book's rows, present and lost
	// (0 = unknown). AudioPartial: some row's length is unknown, so AudioSec is
	// a lower bound.
	AudioSec     int
	AudioPartial bool
	// SeparateBooks is how many whole books the rows hold when several, else 0
	// (database.BookRuntime.SeparateBooks).
	SeparateBooks int
	// AllUnderRoot: every active row's path lies under the library root.
	AllUnderRoot bool
	// UnknownAuthorPath: some active row's path has an "Unknown Author"
	// segment below the library root.
	UnknownAuthorPath bool
	// SingleM4B: exactly one active row, and it is an .m4b or .m4a.
	SingleM4B bool
	// Chapters is the chapter count from ChapterSource.
	Chapters      int
	ChapterSource ChapterSource
	// RuntimeSec is the book's runtime from its file rows, set only when
	// every present file's duration is known (database.BookRuntime.Complete).
	RuntimeSec int
	// BitrateKbps is the highest bitrate among the active rows.
	BitrateKbps int
}

// Member is one version-group member as Elect sees it.
type Member struct {
	Book    *database.Book
	Signals Signals
}

// MemberEval is Elect's per-member working, returned for the report.
type MemberEval struct {
	BookID        string        `json:"book_id"`
	Title         string        `json:"title"`
	LibraryState  string        `json:"library_state"`
	StoredPrimary string        `json:"stored_primary"` // "true", "false" or "nil"
	MergedInto    string        `json:"merged_into_book_id,omitempty"`
	Live          bool          `json:"live"`
	Eligible      bool          `json:"eligible"`
	Ineligible    string        `json:"ineligible_reason,omitempty"`
	Tier          int           `json:"tier"`
	Chapters      int           `json:"chapters"`
	ChapterSource ChapterSource `json:"chapter_source"`
	MetadataScore int           `json:"metadata_score"`
	UnknownAuthor bool          `json:"unknown_author_path,omitempty"`
	RuntimeMatch  bool          `json:"runtime_match,omitempty"`
	BitrateKbps   int           `json:"bitrate_kbps,omitempty"`
	ActiveFiles   int           `json:"active_files"`
	FilesMissing  int           `json:"files_missing_on_disk,omitempty"`
	// FragmentOf is the live member this one is a leftover piece of.
	FragmentOf string `json:"fragment_of,omitempty"`

	book *database.Book
	// scrap: a fragment with under a fifth of the whole copy's audio.
	scrap bool
}

// Decision is Elect's answer for one group.
type Decision struct {
	Kind       string `json:"decision"`
	HoldReason string `json:"hold_reason,omitempty"`
	// WinnerID is the member to crown. Empty when held.
	WinnerID string `json:"winner_id,omitempty"`
	Reason   string `json:"reason"`
	// BestTier is the best content tier over every live member that is not a
	// fragment; BestEligibleTier over the eligible ones only.
	BestTier         int `json:"best_tier"`
	BestEligibleTier int `json:"best_eligible_tier"`
	// MetadataBestID is the eligible member with the best metadata score.
	// When it differs from WinnerID the winner's empty fields are filled
	// from it (CarryOver).
	MetadataBestID string       `json:"metadata_best_id,omitempty"`
	Members        []MemberEval `json:"members"`
}

// Electable reports whether b may be (or count as) its group's primary: not
// soft-deleted, and not a merge loser whose survivor is alive. Moved here
// from internal/reconcile (2026-09-24) so the rule and its liveness test
// live in one package; reconcile calls it.
func Electable(b *database.Book, alive func(id string) bool) bool {
	return ElectableRow(b.IsSoftDeleted(), b.MergedIntoBookID, alive)
}

// ElectableRow is Electable on the raw columns, for BookCore rows.
// MergedIntoBookID stays set while the loser is live or in the trash (only a
// restore from the trash clears it: database.RestoreBookFromTrash), so a
// loser whose survivor was later trashed or removed is electable again:
// otherwise its group could never have a primary.
func ElectableRow(softDeleted bool, mergedInto *string, alive func(id string) bool) bool {
	if softDeleted {
		return false
	}
	return mergedInto == nil || *mergedInto == "" || !alive(*mergedInto)
}

// MetadataScore rates how complete a book row's metadata is. It is
// dedup-books' ddBookScore minus that function's created-at term, which
// dedup-books still applies itself (ddBookScore). Keep the weights here: they
// are the ONE scorer both callers share.
func MetadataScore(b *database.Book) int {
	score := 0
	if b.AuthorID != nil {
		score += 100
	}
	if b.SeriesID != nil {
		score += 20
	}
	if hasText(b.Description) {
		score += 10
	}
	if hasText(b.Narrator) {
		score += 5
	}
	if b.Duration != nil {
		score += 5
	}
	if b.ISBN10 != nil || b.ISBN13 != nil || b.ASIN != nil {
		score += 10
	}
	if b.ITunesPersistentID != nil {
		score += 10
	}
	if hasText(b.Publisher) {
		score += 3
	}
	if hasText(b.Language) {
		score += 2
	}
	if hasText(b.Genre) {
		score += 2
	}
	if hasText(b.CoverURL) {
		score += 3
	}
	return score
}

// hasText is ddBookScore's emptiness test, kept byte-for-byte so the
// dedup-books keeper choice does not move: a whitespace-only value counts.
func hasText(s *string) bool { return s != nil && *s != "" }

// nonEmpty is carry-over's test: a whitespace-only value is empty, so it is
// filled rather than kept.
func nonEmpty(s *string) bool { return s != nil && strings.TrimSpace(*s) != "" }

// Tier is a member's content tier from its signals.
func Tier(s Signals) int {
	switch {
	case s.ActiveFiles == 0 || s.FilesMissingOnDisk > 0:
		return TierNone
	case !s.SingleM4B:
		return TierOther
	case s.ChapterSource != ChapterSourceUnknown && s.Chapters > 1:
		return TierM4BChapters
	default:
		return TierM4BNoChapters
	}
}

// Eligible reports whether a member with these signals may be crowned: live,
// organized, and every active file present under the library root. It is
// the test Elect applies, exported for callers that rank candidates outside
// a version group (MATCH-4's survivor choice).
func Eligible(b *database.Book, s Signals) bool { return ineligibleReason(b, s) == "" }

// ineligibleReason returns "" for an eligible member.
func ineligibleReason(b *database.Book, s Signals) string {
	switch {
	case !s.Live:
		return IneligibleNotLive
	case b.LibraryState == nil || *b.LibraryState != "organized":
		return IneligibleNotOrganized
	case s.ActiveFiles == 0:
		return IneligibleNoActiveFiles
	case s.FilesMissingOnDisk > 0:
		return IneligibleFilesMissing
	case !s.AllUnderRoot:
		return IneligibleOutsideLibrary
	}
	return ""
}

// LostMostOf reports whether s is what is left of a book that other holds more
// of: at least as many files lost as present, and clearly less audio than
// other. An unknown length on either side counts as less, because nothing then
// shows that the lost files were only an older form of the same audio.
func (s Signals) LostMostOf(other Signals) bool {
	if s.ActiveFiles == 0 || s.FilesLost < s.ActiveFiles || other.ActiveFiles == 0 || other.FilesMissingOnDisk > 0 {
		return false
	}
	return s.PresentSec == 0 || other.PresentSec == 0 || s.PresentSec*10 < other.PresentSec*9
}

// WholeMultiple reports whether hi is 2 to 4 times lo within 2%: the shape of
// one book whose rows count the same audio several times.
func WholeMultiple(lo, hi int) bool {
	for k := 2; k <= 4; k++ {
		if d := k*lo - hi; max(d, -d)*50 <= hi {
			return true
		}
	}
	return false
}

// fragmentOf reports whether m is provably what is left of the book that whole
// holds: files lost, and clearly less audio left. It asks for more proof than
// LostMostOf, which only holds a pair for a person: this one moves a primary
// with nobody looking. It does not ask that most files are lost: a copy with 5
// of 8 files left can hold a third of the audio. An m4b made from a set of mp3s
// also leaves lost rows, so lost rows and a shorter length are not enough. It
// refuses when:
//   - every lost row repeats a part still on disk;
//   - either length is unknown, or whole holds several books;
//   - m's present audio is the length Audible gives for the book;
//   - whole is a multiple of m, which may be m's audio counted twice;
//   - every row of m has a length and their total is not whole's (within 10%),
//     so the lost rows were not the rest of this book. Unless m holds under half
//     of whole and lost over 4 times what it holds: then whole has lost files too,
//     and no conversion of m leaves that much behind. Lost rows that average
//     over longestPartSec were other whole books, not parts of this one;
//   - some lost row has no length and m still holds at least half of whole.
func fragmentOf(m, whole Member) bool {
	s, w := m.Signals, whole.Signals
	switch {
	case s.ActiveFiles == 0 || s.FilesLost == 0 || s.LostOnlyRepeats || s.PresentSec <= 0 || w.SeparateBooks >= 2 || s.PresentSec*10 >= w.PresentSec*9:
		return false
	case matchesAudible(m.Book, s.PresentSec) || WholeMultiple(s.PresentSec, w.PresentSec):
		return false
	case s.AudioPartial:
		return s.PresentSec*2 < w.PresentSec
	}
	lost := s.AudioSec - s.PresentSec
	if s.PresentSec*2 < w.PresentSec && lost > 4*s.PresentSec && lost <= s.FilesLost*longestPartSec {
		return true
	}
	d := s.AudioSec - w.PresentSec
	return max(d, -d)*10 <= w.PresentSec
}

func runtimeMatches(b *database.Book, s Signals) bool { return matchesAudible(b, s.RuntimeSec) }

func matchesAudible(b *database.Book, sec int) bool {
	if b.AudibleRuntimeMin == nil || *b.AudibleRuntimeMin <= 0 || sec <= 0 {
		return false
	}
	want := *b.AudibleRuntimeMin * 60
	diff := sec - want
	if diff < 0 {
		diff = -diff
	}
	return diff*100 <= want*runtimeMatchTolerancePerc
}

func storedFlag(flag *bool) string {
	switch {
	case flag == nil:
		return "nil"
	case *flag:
		return "true"
	default:
		return "false"
	}
}

func explicitTrue(b *database.Book) bool { return b.IsPrimaryVersion != nil && *b.IsPrimaryVersion }

func evaluate(m Member) MemberEval {
	b, s := m.Book, m.Signals
	e := MemberEval{
		BookID:        b.ID,
		Title:         b.Title,
		StoredPrimary: storedFlag(b.IsPrimaryVersion),
		Live:          s.Live,
		Tier:          Tier(s),
		Chapters:      s.Chapters,
		ChapterSource: s.ChapterSource,
		MetadataScore: MetadataScore(b),
		UnknownAuthor: s.UnknownAuthorPath,
		RuntimeMatch:  runtimeMatches(b, s),
		BitrateKbps:   s.BitrateKbps,
		ActiveFiles:   s.ActiveFiles,
		FilesMissing:  s.FilesMissingOnDisk,
		book:          b,
	}
	if e.ChapterSource == "" {
		e.ChapterSource = ChapterSourceNA
	}
	if b.LibraryState != nil {
		e.LibraryState = *b.LibraryState
	}
	if b.MergedIntoBookID != nil {
		e.MergedInto = *b.MergedIntoBookID
	}
	if e.UnknownAuthor {
		e.MetadataScore -= unknownAuthorPenalty
	}
	e.Ineligible = ineligibleReason(b, s)
	e.Eligible = e.Ineligible == ""
	return e
}

// tieBreak orders by earliest created, then lowest ID.
func tieBreak(a, b *database.Book) bool {
	switch {
	case a.CreatedAt != nil && b.CreatedAt != nil && !a.CreatedAt.Equal(*b.CreatedAt):
		return a.CreatedAt.Before(*b.CreatedAt)
	case a.CreatedAt != nil && b.CreatedAt == nil:
		return true
	case a.CreatedAt == nil && b.CreatedAt != nil:
		return false
	}
	return a.ID < b.ID
}

// evaluateAll evaluates every member that has a book, fragments marked against
// the live members whose files are on disk. Beside a fragment, a copy that has
// also lost files and has no known length counts as one too: nothing shows it
// is any more complete.
func evaluateAll(members []Member) []MemberEval {
	evals := make([]MemberEval, 0, len(members))
	for _, m := range members {
		if m.Book == nil {
			continue
		}
		e := evaluate(m)
		for _, o := range members {
			if o.Book != nil && o.Book.ID != m.Book.ID && o.Signals.Live && Tier(o.Signals) > TierNone && fragmentOf(m, o) {
				e.FragmentOf = o.Book.ID
				e.scrap = m.Signals.PresentSec*5 < o.Signals.PresentSec
				break
			}
		}
		evals = append(evals, e)
	}
	whole := ""
	for _, e := range evals {
		if e.Live && e.FragmentOf != "" {
			whole = e.FragmentOf
		}
	}
	if whole == "" {
		return evals
	}
	for _, m := range members {
		if m.Book == nil || m.Signals.FilesLost == 0 || m.Signals.PresentSec > 0 {
			continue
		}
		for i := range evals {
			if evals[i].BookID == m.Book.ID {
				evals[i].FragmentOf = whole
			}
		}
	}
	return evals
}

// anyLivePrimary: some live member is listed as the primary now. An unset flag
// counts, as every visibility path reads it (database.EffectiveIsPrimaryVersion).
func anyLivePrimary(evals []MemberEval) bool {
	for i := range evals {
		if evals[i].Live && database.EffectiveIsPrimaryVersion(evals[i].book.IsPrimaryVersion) {
			return true
		}
	}
	return false
}

// better reports whether a outranks b: a whole copy before a fragment, then
// tier, then metadata score, then the
// other signals (runtime within 2% of Audible's, higher bitrate, already the
// explicit primary so a re-run changes nothing), then the tie-break.
func better(a, b *MemberEval) bool {
	if af, bf := a.FragmentOf != "", b.FragmentOf != ""; af != bf {
		return bf
	}
	if a.Tier != b.Tier {
		return a.Tier > b.Tier
	}
	if a.MetadataScore != b.MetadataScore {
		return a.MetadataScore > b.MetadataScore
	}
	if a.RuntimeMatch != b.RuntimeMatch {
		return a.RuntimeMatch
	}
	if a.BitrateKbps != b.BitrateKbps {
		return a.BitrateKbps > b.BitrateKbps
	}
	if ap, bp := explicitTrue(a.book), explicitTrue(b.book); ap != bp {
		return ap
	}
	return tieBreak(a.book, b.book)
}

// metadataBetter orders eligible members by metadata score alone, then the
// same tie-break, to pick the carry-over donor.
func metadataBetter(a, b *MemberEval) bool {
	if a.MetadataScore != b.MetadataScore {
		return a.MetadataScore > b.MetadataScore
	}
	return tieBreak(a.book, b.book)
}

// whyNotListed says why the longer copy id is not the main version either.
func whyNotListed(evals []MemberEval, id string) string {
	for _, e := range evals {
		if e.BookID != id {
			continue
		}
		if e.Eligible {
			return "is itself only a piece of a longer one"
		}
		return "cannot be listed: " + e.Ineligible
	}
	return "is not in the group"
}

// Elect decides a group. Members are reported ordered by ID. Non-live
// members are reported but never ranked, never counted toward BestTier, and
// never written by the callers.
func Elect(members []Member) Decision {
	evals := evaluateAll(members)
	sort.Slice(evals, func(i, j int) bool { return evals[i].BookID < evals[j].BookID })
	d := Decision{Members: evals}

	var winner, donor *MemberEval
	for i := range evals {
		e := &evals[i]
		if !e.Live {
			continue
		}
		if e.FragmentOf == "" && e.Tier > d.BestTier {
			d.BestTier = e.Tier
		}
		if !e.Eligible {
			continue
		}
		if e.FragmentOf == "" && e.Tier > d.BestEligibleTier {
			d.BestEligibleTier = e.Tier
		}
		if winner == nil || better(e, winner) {
			winner = e
		}
		if donor == nil || metadataBetter(e, donor) {
			donor = e
		}
	}

	switch {
	case winner == nil:
		d.Kind, d.HoldReason = DecisionHeld, HoldNeedsOrganizeOrRestore
		d.Reason = "no live member is organized with all of its files present under the library root"
		return d
	case winner.FragmentOf != "" && (winner.scrap || anyLivePrimary(evals)):
		// Without a primary now, a hold leaves the book listed nowhere, so the
		// best piece is crowned instead. Not a scrap: seconds of a book listed as
		// the book hide that the whole copy waits to be organized.
		d.Kind, d.HoldReason = DecisionHeld, HoldBetterCopyNotInLibrary
		d.Reason = "every library copy is only a piece of the book; the longer copy " + winner.FragmentOf + " " + whyNotListed(evals, winner.FragmentOf)
		return d
	case d.BestTier > max(d.BestEligibleTier, winner.Tier):
		d.Kind, d.HoldReason = DecisionHeld, HoldBetterCopyNotInLibrary
		d.Reason = "a copy outside the library has better content (tier " + tierName(d.BestTier) +
			") than every library copy (tier " + tierName(d.BestEligibleTier) + ")"
		return d
	}

	d.WinnerID = winner.BookID
	d.MetadataBestID = donor.BookID
	d.Reason = "best eligible member: tier " + tierName(winner.Tier)
	if donor.BookID != winner.BookID {
		d.Reason += "; metadata from " + donor.BookID + " fills its empty fields"
	}
	d.settleKind()
	return d
}

// settleKind tells a group whose flags already name WinnerID from one to write.
func (d *Decision) settleKind() {
	d.Kind = DecisionAlreadyOK
	for i := range d.Members {
		e := &d.Members[i]
		if !e.Live {
			continue
		}
		want := e.BookID == d.WinnerID
		if e.book.IsPrimaryVersion == nil || *e.book.IsPrimaryVersion != want {
			d.Kind = DecisionElect
			return
		}
	}
}

// ElectWhole is Elect for a repair whose rows a person approves. Elect needs
// proof before it passes over a copy that lost files (fragmentOf). Where it
// crowns a copy that only looks like what is left of a book, ElectWhole names
// the best copy that holds more, and leftover is the ID of the one passed over:
// such an answer needs a look. leftover is "" where the answer is Elect's own.
func ElectWhole(members []Member) (d Decision, leftover string) {
	d = Elect(members)
	if d.WinnerID == "" {
		return d, ""
	}
	i := slices.IndexFunc(members, func(m Member) bool { return m.Book.ID == d.WinnerID })
	var more []Member
	for _, m := range members {
		if Eligible(m.Book, m.Signals) && looksLeftOf(members[i], m) {
			more = append(more, m)
		}
	}
	if len(more) == 0 {
		return d, ""
	}
	best, _ := ElectWhole(more) // fewer members each time: the winner is not in it
	if best.WinnerID == "" {
		return d, ""
	}
	leftover = d.WinnerID
	d.WinnerID = best.WinnerID
	d.Reason = "the best member by content, " + leftover + ", lost most of its files; " + best.WinnerID + " holds more of the book"
	d.settleKind()
	return d, leftover
}

// looksLeftOf reports whether m is probably what is left of the book that whole
// holds. It is fragmentOf without the proof that the lost rows add up.
func looksLeftOf(m, whole Member) bool {
	s, w := m.Signals, whole.Signals
	return s.LostMostOf(w) && !s.LostOnlyRepeats && s.PresentSec > 0 && w.PresentSec > 0 && w.SeparateBooks < 2 &&
		!matchesAudible(m.Book, s.PresentSec) && !WholeMultiple(s.PresentSec, w.PresentSec)
}

// Broken reports whether m cannot stand for its book while whole can: m has a
// file that is gone, or no file, or is what is left of the book whole holds.
func Broken(m, whole Member) bool {
	if m.Book.ID == whole.Book.ID || !Eligible(whole.Book, whole.Signals) {
		return false
	}
	return m.Signals.ActiveFiles == 0 || m.Signals.FilesMissingOnDisk > 0 || fragmentOf(m, whole) || looksLeftOf(m, whole)
}

func tierName(t int) string {
	switch t {
	case TierM4BChapters:
		return "m4b_with_chapters"
	case TierM4BNoChapters:
		return "m4b_without_chapters"
	case TierOther:
		return "other_format"
	}
	return "none"
}

// BestLive ranks the live members by the same order Elect uses (content tier,
// then metadata, runtime, bitrate, explicit primary, tie-break) WITHOUT the
// eligibility test, and returns the first. ok is false when no member is live.
//
// It is for a caller that must still name the better copy when Elect has no
// eligible member to crown (HoldNeedsOrganizeOrRestore): the Dupes review
// queue, where neither book of a pair may be an organized library copy yet and
// the reviewer still wants to know which one to keep. It is NOT a way around
// HoldBetterCopyNotInLibrary: a caller that gets that hold from Elect must
// report it, not crown BestLive's pick over the library copy.
func BestLive(members []Member) (MemberEval, bool) {
	var best *MemberEval
	evals := evaluateAll(members)
	for i := range evals {
		e := &evals[i]
		if !e.Live {
			continue
		}
		if best == nil || better(e, best) {
			best = e
		}
	}
	if best == nil {
		return MemberEval{}, false
	}
	return *best, true
}

// TierName is the report name of a content tier ("m4b_with_chapters",
// "m4b_without_chapters", "other_format" or "none").
func TierName(t int) string { return tierName(t) }

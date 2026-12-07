// file: internal/plugins/maintenance/author_strip_merge.go
// version: 1.19.2
// guid: dbd16a1f-eada-4c33-b5c4-6a61ce342396
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/authorjunk"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"
)

// --- author-strip-merge ---
//
// 🔴 WHY THIS EXISTS. Measured on the live library 2026-09-03: 2,793 of 19,972
// author rows (14.0%) begin with a digit. They are not people — they are the
// chapter file's own numbering, lifted out of a filename or an ID3 artist tag:
// "001_Celestia", "Track 01", "000m_00s__056m_16s_43h", "001 of 301".
//
// PR #3062 closed the iTunes creation path that mints them. This op repairs the
// rows that path already created; nothing re-normalizes an author name after
// creation, so the forward fix does not touch them.
//
// Three outcomes, and the split between them is the whole design:
//
//   - JUNK -> deleted. dedup.CleanAuthorNameForCreation rejects the name
//     outright. The books keep existing and simply lose a bogus credit; a
//     future scan can recreate the author correctly. EXCEPT (owner decision
//     2026-10-21: never leave a book authorless): a credit that is a book's
//     ONLY author credit is never removed. Such a book keeps the junk credit,
//     it is reported (books-held-sole-credit), and a junk row that still has
//     one is kept (rows-held-sole-credit) rather than deleted. The row is
//     deleted only once no book depends on it.
//   - STRIPPED and the residue names an EXISTING author -> merged into it.
//     This is the 603-row "001-147 Kevin J Anderson" cluster, where a real
//     person is wrapped in numbering.
//   - STRIPPED but no existing author has that name -> LEFT ALONE by default,
//     DELETED when delete_unmatched=true.
//
// That last case must never be "finished" by renaming the row. "001_Head of
// the Dragon" strips to "Head of the Dragon", which is a book title, not a
// person. Renaming would launder an obviously-corrupt row into a plausible one
// and take it out of reach of every future audit — the same reasoning
// author_conjunction_repair.go gives for leaving "and Thanks for All the Fish"
// alone. Deleting it is a different act: the row stays obviously wrong right up
// until it is gone, and the books it credited lose a title masquerading as a
// person. It is opt-in rather than the default because the residue CAN name a
// real person the library has no other row for ("kitchener_George Orwell"), so
// the operator reviews the dry run's list before turning it on. Measured on the
// live library 2026-09-04: 812 such rows, 187 distinct residues, every one a
// chapter or book title, a track name, or bitrate shrapnel.

// 🔴 PLACEHOLDERS ARE NOT JUNK (2026-09-25). "Unknown Author", "Unknown",
// "Various", "n/a", "None" and "Audiobook" are all rejected by
// CleanAuthorNameForCreation, because they are on personname's structural-word
// list, and all of them look positional to isPositionalScope for the same
// reason. Before this change the op therefore planned to DELETE them: the dry
// run of 2026-09-25 listed the canonical Unknown Author row (the one
// author-id-repair and the entity handlers fall back to) among its deletes and
// left 244 books authorless. A placeholder is not a corrupt credit; it is the
// library's own way of saying "author not known yet". So:
//
//   - the canonical row (database.UnknownAuthorName, resolved through the same
//     GetAuthorByName call author-id-repair uses) is NEVER deleted or merged;
//   - every OTHER placeholder row, including a duplicate "Unknown Author", is
//     MERGED INTO the canonical row, so its books keep a credit;
//   - with no canonical row, placeholders are left alone and counted. This op
//     does not create the row: creating author rows is another path's job.

// placeholderAuthorNames are the lower-cased, normalized names that mean "no
// known author". Kept here rather than in personname because this op decides
// what to do with them; the list is the subset of personname's structural
// words that stand in for a whole credit rather than for a part of a book.
var placeholderAuthorNames = map[string]bool{
	"unknown author": true, "unknown": true, "various": true,
	"various artists": true, "various authors": true, "va": true,
	"n/a": true, "none": true, "null": true, "audiobook": true,
}

// isPlaceholderAuthorName reports whether name is a "no known author" stand-in.
func isPlaceholderAuthorName(name string) bool {
	return placeholderAuthorNames[strings.ToLower(dedup.NormalizeAuthorName(name))]
}

// trackArtifactRe and embeddedTimecodeRe cover two numbering shapes that
// CleanAuthorNameForCreation ACCEPTS as ordinary names, so the op never saw
// them: a track label glued to its number ("Track01", "Track_01") and a
// chapter-splitter timecode embedded after a filename
// ("Lords of the Sith_418m_07s_"). Both are the same defect as the zero-padded
// shapes this op already handles (chapter-file numbering lifted into an
// artist tag), so they belong in its junk bucket. Bare "NN-NN" numbering is
// already in scope through IsPositionalArtifactName.
var (
	trackArtifactRe    = regexp.MustCompile(`(?i)^\s*track[\s_.-]*\d{1,4}\s*$`)
	embeddedTimecodeRe = regexp.MustCompile(`(?i)(?:^|_)\d{1,4}m_\d{1,2}s(?:_|$)`)
)

// isTrackOrTimecodeArtifact reports whether name carries one of the two
// numbering shapes above.
func isTrackOrTimecodeArtifact(name string) bool {
	return trackArtifactRe.MatchString(name) || embeddedTimecodeRe.MatchString(name)
}

// 🔴 TITLE-AS-AUTHOR (2026-09-25, TODO JUNK-TITLE-AUTHORS). A different
// defect than the numbering shrapnel above: the author ROW is well-formed —
// "Arcane Chef 2" looks like an ordinary name and CleanAuthorNameForCreation
// accepts it — but every book it credits is titled after it: "Arcane Chef 2:
// A LitRPG Adventure" carries author "Arcane Chef 2". The importer filed the
// title where the artist tag was empty or missing, the same class of bug
// PR #3550's parseFilenameForAuthor fix closed at the source (see the
// personname change in that commit) for the filename-parse path; this branch
// repairs the rows that path, or an importer before it, already created.
//
// The guard against false positives is the SECOND half of the rule: an
// author is only flagged when EVERY live book it credits matches the
// title-as-author pattern. A real person who happens to have titled one book
// after themselves keeps other, differently-titled books, and that
// difference is exactly what keeps them off this list — see
// classifyTitleAsAuthor.
var (
	titleAsAuthorPunctRe = regexp.MustCompile(`[^a-z0-9 ]+`)
	titleAsAuthorSpaceRe = regexp.MustCompile(`\s+`)
)

// normalizeForTitleAuthorCompare folds case, maps '_' to a space (a common
// filename-tag separator), drops every other punctuation rune, and collapses
// whitespace — a looser comparison than dedup.NormalizeAuthorName, which
// preserves punctuation and case because it is used to key a name INDEX.
// This one exists only to answer "do these two strings name the same thing",
// per the TODO's explicit "case, punctuation, `_`->space, whitespace" rule.
func normalizeForTitleAuthorCompare(s string) string {
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, "_", " ")
	s = titleAsAuthorPunctRe.ReplaceAllString(s, " ")
	s = titleAsAuthorSpaceRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

// seriesPositionLabel returns the book's series-sequence number as text,
// preferring the typed SeriesSequence over the raw string so "2" and "2.0"
// both read as "2" wherever the typed field is populated.
func seriesPositionLabel(b database.BookCore) string {
	if b.SeriesSequence != nil {
		return strconv.Itoa(*b.SeriesSequence)
	}
	if b.SeriesPositionRaw != nil {
		return strings.TrimSpace(*b.SeriesPositionRaw)
	}
	return ""
}

// titleAsAuthorCandidates lists the strings a book's title could plausibly
// have been copied from into the author field: the whole title, the title's
// leading segment before ":" or " - " (subtitle separators — "Arcane Chef 2:
// A LitRPG Adventure" -> "Arcane Chef 2"), and "<series name> <position>"
// when the book belongs to a series ("Arcane Chef" #2 -> "Arcane Chef 2").
func titleAsAuthorCandidates(b database.BookCore, seriesByID map[int]database.Series) []string {
	var cands []string
	if title := strings.TrimSpace(b.Title); title != "" {
		cands = append(cands, title)
		if i := strings.Index(title, ":"); i > 0 {
			cands = append(cands, title[:i])
		}
		if i := strings.Index(title, " - "); i > 0 {
			cands = append(cands, title[:i])
		}
	}
	if b.SeriesID != nil {
		if s, ok := seriesByID[*b.SeriesID]; ok && strings.TrimSpace(s.Name) != "" {
			if pos := seriesPositionLabel(b); pos != "" {
				cands = append(cands, s.Name+" "+pos)
			}
		}
	}
	return cands
}

// bookTitleNamesAuthor reports whether name (normalized) matches any of the
// book's title-as-author candidates (also normalized).
func bookTitleNamesAuthor(name string, b database.BookCore, seriesByID map[int]database.Series) bool {
	norm := normalizeForTitleAuthorCompare(name)
	if norm == "" {
		return false
	}
	for _, c := range titleAsAuthorCandidates(b, seriesByID) {
		if normalizeForTitleAuthorCompare(c) == norm {
			return true
		}
	}
	return false
}

// classifyTitleAsAuthor reports whether author a's name is its books' title
// masquerading as a credit. True only when a has at least one live (not
// soft-deleted) book AND every book it credits, trashed ones included,
// matches the title-as-author pattern — one differently-titled book is proof a
// is a real, distinct credit and takes a out of scope entirely (TODO
// JUNK-TITLE-AUTHORS: "only when the author has no other books whose titles
// differ"). Trashed books count as evidence against but not for: the delete
// (unlinkAndDeleteAuthor) unlinks a from trashed books too, so a trashed
// "The Stand" protects the row exactly like a live one would.
//
// books must be the SAME credit set the delete acts on
// (GetBooksByAuthorIDForRelinkCore: junction ∪ legacy AuthorID, trash
// included). Judging on primary-AuthorID books alone would let a real person
// who is primary only on a self-titled book, and co-author elsewhere, pass
// the gate and then be unlinked from every book (push security review,
// 2026-09-25).
func classifyTitleAsAuthor(a database.Author, books []database.BookCore, seriesByID map[int]database.Series) bool {
	live := 0
	for i := range books {
		if !bookTitleNamesAuthor(a.Name, books[i], seriesByID) {
			return false
		}
		if !books[i].IsSoftDeleted() {
			live++
		}
	}
	return live > 0
}

// authorStripMergeSampleLimit bounds how many per-row decisions are surfaced in
// the report, so a reviewer can eyeball the plan without the report becoming the
// size of the change.
const authorStripMergeSampleLimit = 60

type authorStripMergeParams struct {
	// Apply, if true, actually merges and deletes. Default false (report only).
	//
	// 🔴 THIS DELETES AUTHOR ROWS ON A PRODUCTION LIBRARY, so the default must
	// be the harmless one. Mirrors maintenance.purge-empty-authors.
	Apply bool `json:"apply"`

	// Limit caps how many rows are mutated in one run (0 = no cap), so a first
	// apply can be run small and inspected rather than all-or-nothing. The cap
	// applies to the ID-ordered plan across every enabled kind of change, so
	// turning on delete_unmatched changes which rows a limited run reaches.
	Limit int `json:"limit"`

	// DeleteJunk, when true (the DEFAULT), deletes rows the name predicate
	// rejects outright. Set false to perform ONLY the merges — useful for a
	// first apply, where consolidating the unambiguous cases is lower risk than
	// deleting.
	DeleteJunk *bool `json:"delete_junk,omitempty"`

	// DeleteUnmatched, when true (default FALSE), also deletes the rows that
	// carry numbering but whose residue names no existing author — the
	// "stripped, no target" bucket the report otherwise only counts. Off by
	// default because that residue is usually a chapter or book title but can
	// be a person; run apply=false with this set and read the list first.
	// Renaming those rows stays off the table (see the file comment).
	DeleteUnmatched bool `json:"delete_unmatched"`

	// DeleteTitleAsAuthor, when true (default FALSE), deletes the rows
	// classifyTitleAsAuthor flags. Off by default, separately from delete_junk:
	// this class judges a person's name by their book titles, which can be
	// wrong for a real author whose only book is self-titled, so an apply must
	// opt in after reading the report's list.
	DeleteTitleAsAuthor bool `json:"delete_title_as_author"`

	// RelinkTitleAsAuthor, when true (default FALSE) with apply=true,
	// replaces the credit of every book credited to a title-as-author row (or
	// to its numbered twin) with the book's real author, when the library's
	// own evidence names exactly one (see author_strip_merge_relink.go).
	// Preview first: apply=false with this set lists every relink (book,
	// junk author, chosen author, sources) and writes nothing, with the
	// same counts the apply reports. With this AND
	// delete_title_as_author set, a numbered twin all of whose books were
	// relinked is deleted too. Limit caps the relinks separately from the
	// author-row plans: the first Limit books in junk-row-ID, book-ID order
	// are relinked and the rest reported as deferred.
	RelinkTitleAsAuthor bool `json:"relink_title_as_author"`
}

// deleteJunk resolves the tri-state pointer to its default of TRUE.
func (p authorStripMergeParams) deleteJunk() bool {
	return p.DeleteJunk == nil || *p.DeleteJunk
}

type authorStripMergeReport struct {
	TotalAuthors int
	Junk         int
	// TitleAsAuthor counts rows whose name is one of their OWN books' title
	// (or the title's leading segment, or "<series> <position>") and where
	// every live book that row credits matches — see classifyTitleAsAuthor.
	// Deleted only with delete_title_as_author=true; the books keep existing
	// and lose a bogus credit, same as any other junk author (see the file
	// comment on that bucket).
	TitleAsAuthor int
	// TitleAsAuthorUnverified are rows that matched on their primary-author
	// books but whose full credit set could not be read; never deleted.
	TitleAsAuthorUnverified int
	Mergeable               int
	// Ambiguous are rows whose stripped name matches MORE THAN ONE existing
	// author. Reported rather than merged: a name index resolves to one row and
	// silently hides the duplicates, so picking one here would be a guess.
	Ambiguous int
	// StrippedNoTarget are rows that carry numbering but whose residue names no
	// existing author. Left alone on purpose (see the file comment).
	StrippedNoTarget int
	// TargetIsJunk are rows whose stripped name matches an existing author that
	// is ITSELF junk. Merging those would consolidate junk into junk and report
	// it as a success. The source row is left alone. A target is junk when
	// either:
	//   - the name predicate rejects it (dedup.CleanAuthorNameForCreation).
	//     Measured 0 on the live library, and expected to stay so: a row
	//     whose residue is junk is already rejected by the SOURCE check, so
	//     "00 Prologue" is deleted as junk and never reaches a merge; or
	//   - it is title-as-author (classifyTitleAsAuthor on its full credit
	//     set, the same gate the delete path uses), WHATEVER
	//     delete_title_as_author says. "01 Arcane Chef 2" strips to "Arcane
	//     Chef 2", a row whose only book is "Arcane Chef 2: A LitRPG
	//     Adventure"; with the flag off that twin was merged into it, which
	//     consolidated junk into junk (TODO
	//     STRIP-MERGE-TITLE-TARGET-FLAG-OFF, owner decision 2026-09-26).
	TargetIsJunk int
	// TargetUnverified are merges skipped because the target's full credit
	// set could not be read, so whether it is title-as-author is unknown.
	// Fail closed: the source row is left alone.
	TargetUnverified int
	// MergeTargetRemoved are merges dropped because their target is itself
	// deleted or merged away by this same run (dropMergesIntoRemovedRows).
	// Not counted in Mergeable. The source row is left alone.
	MergeTargetRemoved int

	// OutOfScope are rows rejected by the name predicate for a reason that is
	// NOT numbering — publisher and copyright shrapnel. Counted, never touched.
	OutOfScope int
	// Placeholders counts non-canonical placeholder rows ("Unknown",
	// "Various", a duplicate "Unknown Author") planned for a merge into the
	// canonical Unknown Author row. PlaceholdersNoCanonical counts the ones
	// left alone because no canonical row exists. CanonicalUnknownID is the
	// row this run protects (0 when none exists).
	Placeholders            int
	PlaceholdersNoCanonical int
	CanonicalUnknownID      int
	Merged                  int
	Deleted                 int
	BooksTouched            int
	// BooksHeldSoleCredit counts books whose EVERY credit is a row this run
	// would delete: the junk credit is the book's only author credit, so it is
	// kept (never leave a book authorless). Computed in the dry run too,
	// through the same code the apply uses. Counted as distinct books, judged
	// against the whole run's delete set: a book credited by two doomed rows
	// is one held book.
	BooksHeldSoleCredit int
	// RowsHeldSoleCredit counts junk rows kept (not deleted) because at least
	// one book they credit was held.
	RowsHeldSoleCredit int
	// BooksHeldUserLocked counts books left as they are because the user locked
	// their author (author_name): not unlinked from the junk row, whatever other
	// credits they have. RowsHeldUserLocked counts the junk rows kept for it.
	//
	// The label says "user" but the lock set is LoadFieldLocks', which also counts
	// a repair's bare lock on the author (a lock no person saved); the behaviour is
	// right for both, only the name is short. RowsHeldUserLocked and
	// RowsHeldSoleCredit are NOT disjoint: a row with one book held for each reason
	// is counted in both, so their sum can exceed the number of rows kept.
	BooksHeldUserLocked int
	RowsHeldUserLocked  int
	// MergesHeldUserLocked counts merges (a numbered row folded into its target)
	// that were held because a book of the row has its author locked: the whole
	// author is held, none of its books moved (all or nothing per author, except
	// a lock saved mid-run). Held is not Failed.
	MergesHeldUserLocked int
	Failed               int
	Sample               []string

	// Title-as-author relink (author_strip_merge_relink.go). RelinkPlanned
	// books have exactly one real author; RelinkNoCandidate and
	// RelinkConflict books are left alone; the Skipped buckets are the
	// iTunes tree and owner-manual books; RelinkFailed are read or write
	// failures. Relinked counts books written (apply). RelinkNewAuthors is
	// how many distinct author rows the relink created (or would create).
	// TwinDeletes are numbered twins deleted after all their books relinked.
	RelinkPlanned            int
	RelinkNoCandidate        int
	RelinkConflict           int
	RelinkSkippedITunes      int
	RelinkSkippedOwnerManual int
	// RelinkSkippedUserLocked: the user locked the book's author; its credits
	// and primary author are left as they are.
	RelinkSkippedUserLocked int
	RelinkFailed            int
	// RelinkAmbiguous: the one answer names 2+ existing rows (duplicate
	// names); RelinkDeferred: relinks past limit, left for a later run.
	RelinkAmbiguous int
	RelinkDeferred  int
	// RelinkJournalRows are the undo-journal rows the relink wrote, one
	// before each author creation and each book's credit move.
	RelinkJournalRows int
	Relinked          int
	RelinkNewAuthors  int
	TwinDeletes       int
}

func (r authorStripMergeReport) summary() string {
	return fmt.Sprintf(
		"authors=%d junk=%d title-as-author=%d title-as-author-unverified=%d mergeable=%d ambiguous=%d target-is-junk=%d target-unverified=%d merge-target-removed=%d stripped-no-target=%d out-of-scope=%d placeholders=%d placeholders-no-canonical=%d canonical-unknown-id=%d merged=%d deleted=%d books-touched=%d books-held-sole-credit=%d rows-held-sole-credit=%d books-held-user-locked=%d rows-held-user-locked=%d merges-held-user-locked=%d failed=%d relink-planned=%d relink-no-candidate=%d relink-conflict=%d relink-skipped-itunes=%d relink-skipped-owner-manual=%d relink-skipped-user-locked=%d relink-failed=%d relink-ambiguous=%d relink-deferred=%d relinked=%d relink-new-authors=%d relink-journal-rows=%d twin-deletes=%d",
		r.TotalAuthors, r.Junk, r.TitleAsAuthor, r.TitleAsAuthorUnverified, r.Mergeable, r.Ambiguous, r.TargetIsJunk, r.TargetUnverified, r.MergeTargetRemoved,
		r.StrippedNoTarget, r.OutOfScope, r.Placeholders, r.PlaceholdersNoCanonical,
		r.CanonicalUnknownID, r.Merged, r.Deleted, r.BooksTouched,
		r.BooksHeldSoleCredit, r.RowsHeldSoleCredit, r.BooksHeldUserLocked, r.RowsHeldUserLocked, r.MergesHeldUserLocked, r.Failed,
		r.RelinkPlanned, r.RelinkNoCandidate, r.RelinkConflict, r.RelinkSkippedITunes, r.RelinkSkippedOwnerManual, r.RelinkSkippedUserLocked, r.RelinkFailed, r.RelinkAmbiguous, r.RelinkDeferred, r.Relinked, r.RelinkNewAuthors, r.RelinkJournalRows, r.TwinDeletes)
}

// authorStripMergeHelp is the def's Description, which the native kind carries
// as its Help.
const authorStripMergeHelp = "Repairs author rows built out of chapter-file numbering ('001_Celestia', " +
	"'Track 01', '000m_00s__056m_16s_43h'). Strips the numbering; when the residue names " +
	"an existing author the row is MERGED into it ('001-147 Kevin J Anderson'), and rows " +
	"that carry no usable name are DELETED. Rows whose residue matches nothing are left " +
	"alone rather than renamed. Also deletes TITLE-AS-AUTHOR rows: a name matching every " +
	"live book it credits ('Arcane Chef 2' crediting 'Arcane Chef 2: A LitRPG Adventure'), " +
	"never a row that also credits a differently-titled book (delete_title_as_author=true). A numbered row is " +
	"never merged into a title-as-author row. relink_title_as_author=true credits each such book to its REAL " +
	"author when the library's own evidence (provider value, other versions, file artist tags, series " +
	"siblings) names exactly one, creating the author through the creation gate; conflicts and no-evidence " +
	"books are listed and left alone, and books/itunes/** and Doctor Who / Big Finish / Torchwood are never " +
	"touched. Placeholder rows ('Unknown', 'Various', 'n/a', a duplicate " +
	"'Unknown Author') are MERGED INTO the canonical Unknown Author row, which is never " +
	"deleted. Pass delete_unmatched=true to delete those too (review " +
	"the dry run first: 812 on this library, chapter and book titles). Measured 2,793 " +
	"of 19,972 authors on this library. " +
	"REPORT-ONLY BY DEFAULT: pass apply=true to write. Idempotent."

func (p *Plugin) authorStripMergeDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.author-strip-merge",
		Preview:     sdk.PreviewSpec{Params: authorStripMergeParams{}},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Strip author numbering and merge",
		Description: authorStripMergeHelp,
		// ResumeRequeue: re-running is cheap and idempotent. The plan is recomputed
		// from current rows, so authors already stripped or merged are not planned
		// again. A restarted run can mutate up to `limit` more rows, each a journaled repair.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.author-strip-merge",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         60 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runAuthorStripMerge,
	}
}

// isPositionalScope reports whether a rejected name was rejected because of
// chapter/track numbering, as opposed to the publisher and copyright shrapnel
// that IsDirtyAuthorName also covers. Only the former is this op's business.
func isPositionalScope(name string) bool {
	n := dedup.NormalizeAuthorName(name)
	return dedup.IsPositionalArtifactName(n) || dedup.StripPositionalPrefix(n) != n ||
		isTrackOrTimecodeArtifact(n)
}

// authorStripPlan is one row's decision, computed before anything is written so
// that apply=false and apply=true evaluate exactly the same set.
type authorStripPlan struct {
	from   database.Author
	into   *database.Author // nil => delete
	reason string
}

func (p *Plugin) runAuthorStripMerge(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	var params authorStripMergeParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	env := authorStripMergeEnv{
		t6g1Env: t6g1HeadEnv(reporter, params.Apply),
		Store:   t6g1HeadStore{store},
		Writer:  t6g1HeadWriter{store},
		// The owner-manual check's readers; tags come from their own accessor
		// (OpsStore does not carry them).
		ManualOnly: applygate.ManualOnlyReaders{Files: store, Series: store, Authors: store, Tags: p.deps.BookTagReader()},
	}
	return authorStripMergeCore(ctx, params, env)
}

// authorStripMergeKind is rule R3's kind for the def above.
const authorStripMergeKind = tasks.Kind("books.maintenance.author-strip-merge")

// authorStripMergeStore is the reads the op makes: the author, book and series
// lists, the credits of a row, and what the relink and a merge read.
type authorStripMergeStore interface {
	t6g1MergeReader
	authorPathLinkAuthorReader
	GetAllBooksCore(limit, offset int) ([]database.BookCore, error)
	GetAllSeries() ([]database.Series, error)
	GetBookByID(id string) (*database.Book, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
}

// authorStripMergeWriter is the writes the op makes: merges, the junk-row
// unlink and delete, the relink's journal, and the authors the relink mints. A
// book's credits and primary author are written together or not at all
// (ModifyBookCredits): the unlink and the relink each hold the user's author
// lock inside that one commit.
type authorStripMergeWriter interface {
	t6g1MergeWriter
	CreateAuthor(name string) (*database.Author, error)
	DeleteAuthor(id int) error
	database.BookCreditsRowModifier
	RecordOperationChange(change *database.OperationChange) error
}

// authorStripMergeEnv is what the core takes from its shell. env.Live is the
// apply switch (HEAD's apply=true).
type authorStripMergeEnv struct {
	t6g1Env
	Store  authorStripMergeStore
	Writer authorStripMergeWriter
	// ManualOnly are the owner-manual check's readers.
	ManualOnly applygate.ManualOnlyReaders
}

// samePrimary reports whether two primary-author ids are the same: both unset, or
// both set to the same author.
func samePrimary(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// errUnlinkInputsChanged: the credits or primary author of a book changed
// between the unlink's read and its write, so the write the unlink decided on
// would no longer be the one it makes.
var errUnlinkInputsChanged = errors.New("credits or primary author changed since they were read")

// authorStripMergeNativeParams are the native kind's params: HEAD's without
// apply, which the run's mode carries (Live applies, Preview reports).
type authorStripMergeNativeParams struct {
	Limit               int   `json:"limit"`
	DeleteJunk          *bool `json:"delete_junk,omitempty"`
	DeleteUnmatched     bool  `json:"delete_unmatched"`
	DeleteTitleAsAuthor bool  `json:"delete_title_as_author"`
	RelinkTitleAsAuthor bool  `json:"relink_title_as_author"`
}

// UnmarshalJSON refuses the keys the run's mode replaces (t6g1RefuseModeKeys).
func (p *authorStripMergeNativeParams) UnmarshalJSON(b []byte) error {
	if err := t6g1RefuseModeKeys(b); err != nil {
		return err
	}
	type plain authorStripMergeNativeParams
	return json.Unmarshal(b, (*plain)(p))
}

// authorStripMergeNative is the native kind. Preview is the report-only run
// (HEAD's apply=false); Live applies.
func (p *Plugin) authorStripMergeNative(deps t6g1Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := t6g1Common(authorStripMergeKind, sched)
	c.Title = "Strip author numbering and merge"
	c.Help = strings.Replace(authorStripMergeHelp, "REPORT-ONLY BY DEFAULT: pass apply=true to write.", "REPORT-ONLY BY DEFAULT: a run started in preview mode only reports; start it in live mode to write.", 1)
	// metadata_cache and indexes: every path of this kind re-authors books through
	// ModifyBook (directly or inside DeleteAuthor, MergeDeleteAuthor and MoveCredits),
	// whose shared row (kinds_resources.go) also stamps the metadata cache stale on an
	// identity change and stages the ident: rows (`indexes`).
	c.Effects = tasks.Writes(tasks.Res("books", string(ops.ResBooks)), tasks.Res("books", string(ops.ResAuthors)), tasks.Res("books", string(ops.ResOperations)), tasks.Res("books", string(ops.ResMetadataCache)), tasks.Res("books", string(ops.ResIndexes)))
	// FromZero after a restart: see the def (the plan is recomputed from current rows).
	c.Resume = tasks.ResumeFromZero
	c.Priority = tasks.PriorityLow
	c.ConcurrencyKey = tasks.Key("books.maintenance.author-strip-merge")
	c.Timeout = 60 * time.Minute
	return tasks.Task(authorStripMergeKind, tasks.TaskSpec[authorStripMergeNativeParams, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, np authorStripMergeNativeParams) (struct{}, error) {
			if err := t6g1RefuseUnwired(rc, authorStripMergeKind, deps.manualOnlyWires(true)...); err != nil {
				return struct{}{}, err
			}
			writer, err := t6g1WriterOf(deps, rc, authorStripMergeKind, func(ws t6g1Writers) authorStripMergeWriter { return ws.StripMerge })
			if err != nil {
				var zero struct{}
				return zero, err
			}
			env := authorStripMergeEnv{
				t6g1Env:    t6g1NativeEnv(rc),
				Writer:     writer,
				ManualOnly: deps.ManualOnly,
			}
			if deps.Stores.StripMerge != nil {
				env.Store = deps.Stores.StripMerge
			}
			params := authorStripMergeParams{
				Limit: np.Limit, DeleteJunk: np.DeleteJunk, DeleteUnmatched: np.DeleteUnmatched,
				DeleteTitleAsAuthor: np.DeleteTitleAsAuthor, RelinkTitleAsAuthor: np.RelinkTitleAsAuthor,
			}
			return struct{}{}, authorStripMergeCore(rc.Context(), params, env)
		},
	})
}

// t6g1RelinkStore is the relink's titleRelinkStore over a reader and a gated
// writer: the relink (author_strip_merge_relink.go) takes one store value, so
// this routes its two writes through the writer and leaves its reads on the
// reader.
type t6g1RelinkStore struct {
	authorStripMergeStore
	w authorStripMergeWriter
}

func (s t6g1RelinkStore) ModifyBookCredits(bookID string, fn func(book *database.Book, credits *database.BookCreditsEdit) error) (*database.Book, database.BookCreditsEdit, error) {
	return s.w.ModifyBookCredits(bookID, fn)
}

// CreateOperationChange journals through the writer. RecordOperationChange has
// already classified the row by the time it gets here.
func (s t6g1RelinkStore) CreateOperationChange(change *database.OperationChange) error {
	return s.w.RecordOperationChange(change)
}

// authorStripPreviewParallelism is the report-only pool's size: the cores, never
// fewer than four. The reads are mostly memdb lookups (CPU-bound), but a store
// that falls back to a Pebble scan blocks on I/O, so a one- or two-core host
// still overlaps a few of them.
func authorStripPreviewParallelism() int {
	return max(runtime.NumCPU(), 4)
}

// authorStripPreview is what a report-only run learned about one plan: the
// results the apply's loop would have used, read ahead of it.
type authorStripPreview struct {
	// n, held and lockHeld are unlinkAndDeleteAuthorVia's results (delete plans).
	n              int
	held, lockHeld []string
	// err is the dry run's error, for a merge plan or a delete plan.
	err error
}

// previewAuthorStripPlans walks every plan the way the apply would, as a dry run,
// on a bounded pool. A report-only run lists a person's books, reads each
// book's locks and credits for every plan, and doing that one plan at a time
// over a whole library is the single-core shape CLAUDE.md rules out.
//
// The work is partitioned so no two workers can touch the same state: each
// plan is one unit with its own results slot (out[i], written by that unit
// alone), the dry runs write nothing to the store, and the maps they read
// (doomed, relinked) are only read here. The caller folds the results into
// the report serially, in plan order, so the counts, the sample and the log
// lines are exactly what the sequential loop produced. The apply is not pooled:
// its writes keep the plan order the undo ledger and the held counts depend on.
func previewAuthorStripPlans(ctx context.Context, env authorStripMergeEnv, plans []authorStripPlan, doomed map[int]bool, relinked map[string]bool, skip *database.Author, log *slog.Logger) []authorStripPreview {
	out := make([]authorStripPreview, len(plans))
	// A WaitGroup behind a semaphore, not an errgroup: no unit has an error to
	// return (each keeps its own in its slot), so errgroup's Wait result would
	// be an error return with nothing in it for the caller to check.
	var wg sync.WaitGroup
	sem := make(chan struct{}, authorStripPreviewParallelism())
	var done atomic.Int64
	var progressMu sync.Mutex // env.Progress is the run's, not safe to call from two workers at once
	for i := range plans {
		if ctx.Err() != nil {
			break // the caller's loop sees the cancellation before it reads a slot
		}
		pl := plans[i]
		if skip != nil && pl.from.ID == skip.ID {
			continue // the loop skips the fallback row too
		}
		sem <- struct{}{} // blocks while the pool is full
		wg.Go(func() {
			defer func() { <-sem }()
			if pl.into != nil {
				_, _, out[i].err = mergeAuthorIntoVia(ctx, env.Store, env.Writer, pl.from, *pl.into, true, "", log)
			} else {
				out[i].n, out[i].held, out[i].lockHeld, out[i].err = unlinkAndDeleteAuthorVia(ctx, env.Store, env.Writer, pl.from, doomed, relinked, true, log)
			}
			if n := done.Add(1); n%25 == 0 {
				progressMu.Lock()
				env.Progress(int(n), len(plans), "Previewing author repairs…")
				progressMu.Unlock()
			}
		})
	}
	wg.Wait()
	return out
}

// authorStripMergeCore is the body of runAuthorStripMerge from the start log on.
// env.Live is the apply switch: it overrides params.Apply, so the mode a run was
// started in is the one it writes in.
func authorStripMergeCore(ctx context.Context, params authorStripMergeParams, env authorStripMergeEnv) error {
	store := env.Store
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	params.Apply = env.Live
	log := env.Logger
	// The undo ledger keys the title relink's rows and each merge's rows
	// (mergeAuthorInto) by this id.
	opID := env.OpID
	log.Info("author-strip-merge start",
		"apply", params.Apply, "delete_junk", params.deleteJunk(),
		"delete_unmatched", params.DeleteUnmatched, "delete_title_as_author", params.DeleteTitleAsAuthor,
		"relink_title_as_author", params.RelinkTitleAsAuthor, "limit", params.Limit)

	env.Progress(0, 2, "Listing authors…")
	authors, err := store.GetAllAuthors()
	if err != nil {
		return fmt.Errorf("list authors: %w", err)
	}

	// Resolve merge targets from an in-memory index rather than one
	// GetAuthorByName per candidate: 2,793 round trips to answer a question the
	// author list already contains.
	//
	// The index maps to a SLICE, not a single row. A name -> id index silently
	// resolves duplicates to one row, and this library has them (two "Unknown
	// Author" rows, ids 54845 and 54846). A merge target chosen that way is a
	// guess; ambiguous names are reported instead.
	byName := make(map[string][]database.Author, len(authors))
	for _, a := range authors {
		key := dedup.NormalizeAuthorName(a.Name)
		byName[key] = append(byName[key], a)
	}

	// booksByAuthorID and seriesByID back the title-as-author check below.
	// One full-library read each, same pattern the maintenance.repair-junk-titles fixer
	// uses for its own book-title sweep, rather than a per-author query: with
	// ~20k author rows a per-author fetch is the "2,793 round trips" this op's
	// byName index above already exists to avoid, just on the books side.
	allBooksCore, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return fmt.Errorf("list books: %w", err)
	}
	booksByAuthorID := make(map[int][]database.BookCore, len(authors))
	for i := range allBooksCore {
		if allBooksCore[i].AuthorID == nil {
			continue
		}
		id := *allBooksCore[i].AuthorID
		booksByAuthorID[id] = append(booksByAuthorID[id], allBooksCore[i])
	}
	allSeries, err := store.GetAllSeries()
	if err != nil {
		return fmt.Errorf("list series: %w", err)
	}
	seriesByID := make(map[int]database.Series, len(allSeries))
	for _, s := range allSeries {
		seriesByID[s.ID] = s
	}

	// isTitleAsAuthor is THE title-as-author gate, used both to classify a
	// row for deletion and to refuse it as a merge target, so the two can
	// never judge one row differently. A cheap prefilter on the
	// primary-AuthorID index, then confirmation on the full credit set the
	// delete would act on (see classifyTitleAsAuthor). A credit-read error is
	// returned: the caller must not act on the row. Memoized by author ID,
	// because a row can be judged once as a source and again as the target
	// of every numbered twin that strips to its name.
	type titleVerdict struct {
		yes bool
		err error
	}
	titleVerdicts := map[int]titleVerdict{}
	isTitleAsAuthor := func(a database.Author) (bool, error) {
		if v, ok := titleVerdicts[a.ID]; ok {
			return v.yes, v.err
		}
		var v titleVerdict
		if classifyTitleAsAuthor(a, booksByAuthorID[a.ID], seriesByID) {
			credits, cErr := store.GetBooksByAuthorIDForRelinkCore(a.ID)
			if cErr != nil {
				v.err = cErr
			} else {
				v.yes = classifyTitleAsAuthor(a, credits, seriesByID)
			}
		}
		titleVerdicts[a.ID] = v
		return v.yes, v.err
	}

	report := authorStripMergeReport{TotalAuthors: len(authors)}
	var plans []authorStripPlan
	// titleRows are the rows classified title-as-author; twins are numbered
	// rows refused a merge because their target is one. Both are relink
	// sources below.
	var titleRows, twins []database.Author

	// The canonical placeholder, resolved the same way author-id-repair
	// resolves its fallback so both ops agree on which row it is. A lookup
	// error stops the run: without knowing which row to protect, the
	// classification below cannot be trusted not to delete it.
	var canonicalUnknown *database.Author
	if u, uErr := store.GetAuthorByName(database.UnknownAuthorName); uErr != nil {
		return fmt.Errorf("resolve %q author: %w", database.UnknownAuthorName, uErr)
	} else if u != nil && u.ID > 0 {
		canonicalUnknown = u
		report.CanonicalUnknownID = u.ID
	}

	env.Progress(1, 2, "Classifying author names…")
	for _, a := range authors {
		if canonicalUnknown != nil && a.ID == canonicalUnknown.ID {
			continue // the canonical placeholder is never touched
		}
		if isPlaceholderAuthorName(a.Name) {
			if canonicalUnknown == nil {
				report.PlaceholdersNoCanonical++
				continue
			}
			report.Placeholders++
			into := *canonicalUnknown
			plans = append(plans, authorStripPlan{from: a, into: &into, reason: "placeholder"})
			continue
		}
		if isTitle, cErr := isTitleAsAuthor(a); cErr != nil {
			report.TitleAsAuthorUnverified++
			log.Warn("author-strip-merge: cannot read credits for title-as-author candidate; leaving it",
				"author_id", a.ID, "err", cErr)
			continue
		} else if isTitle {
			report.TitleAsAuthor++
			titleRows = append(titleRows, a)
			if params.DeleteTitleAsAuthor {
				plans = append(plans, authorStripPlan{from: a, reason: "title-as-author"})
			}
			continue
		}
		cleaned, ok := dedup.CleanAuthorNameForCreation(a.Name)
		if ok && isTrackOrTimecodeArtifact(a.Name) {
			// Accepted by the creation gate, but carries track or timecode
			// numbering this op owns; judge it as junk below.
			ok = false
		}
		if !ok {
			// SCOPE GUARD. CleanAuthorNameForCreation also rejects the
			// publisher and copyright shrapnel IsDirtyAuthorName was built for
			// — 1,073 rows on this library, including "Penguin Books" and
			// "Alex A. Ryans - translator". Those are a different defect and
			// some of them name real people; deleting them here would be a
			// silent scope expansion far past the numbering this op exists for.
			if !isPositionalScope(a.Name) {
				report.OutOfScope++
				continue
			}
			report.Junk++
			if params.deleteJunk() {
				plans = append(plans, authorStripPlan{from: a, reason: "junk"})
			}
			continue
		}
		if cleaned == dedup.NormalizeAuthorName(a.Name) {
			continue // ordinary name, nothing to do
		}

		candidates := byName[dedup.NormalizeAuthorName(cleaned)]
		// Never treat the row itself as its own merge target.
		var targets []database.Author
		for _, c := range candidates {
			if c.ID != a.ID {
				targets = append(targets, c)
			}
		}
		switch {
		case len(targets) == 0:
			report.StrippedNoTarget++
			if params.DeleteUnmatched {
				plans = append(plans, authorStripPlan{from: a, reason: "unmatched"})
			}
		case len(targets) > 1:
			report.Ambiguous++
		default:
			// The target must pass the same judgement as the source. Otherwise
			// "00 Prologue" merges into the existing junk row "Prologue" and
			// the op reports a successful merge for work that consolidated one
			// junk row into another.
			if _, targetOK := dedup.CleanAuthorNameForCreation(targets[0].Name); !targetOK {
				report.TargetIsJunk++
				continue
			}
			// A title-as-author target is junk too, whatever
			// delete_title_as_author says: with the flag off the target
			// survives this run, and merging the numbered twin into it
			// would consolidate junk into junk (see TargetIsJunk).
			if isTitle, cErr := isTitleAsAuthor(targets[0]); cErr != nil {
				report.TargetUnverified++
				log.Warn("author-strip-merge: cannot read merge target's credits; not merging",
					"from_id", a.ID, "from", a.Name, "into_id", targets[0].ID, "err", cErr)
				continue
			} else if isTitle {
				report.TargetIsJunk++
				twins = append(twins, a)
				log.Info("author-strip-merge: not merging into a title-as-author row",
					"from_id", a.ID, "from", a.Name, "into_id", targets[0].ID, "into", targets[0].Name)
				continue
			}
			report.Mergeable++
			t := targets[0]
			plans = append(plans, authorStripPlan{from: a, into: &t, reason: "merge"})
		}
	}

	// Title-as-author relink. Runs before any delete so a relinked book
	// carries its real author when the junk row's delete re-reads its
	// credits; a report-only run with the flag set computes the same
	// decisions without writing, so its plan and counts match the apply's.
	relinkWrite := params.Apply && params.RelinkTitleAsAuthor
	var relinkedBooks map[string]bool
	if params.RelinkTitleAsAuthor && len(titleRows)+len(twins) > 0 {
		env.Progress(1, 2, "Relinking title-as-author books…")
		junkIDs := make(map[int]bool, len(titleRows)+len(twins))
		junkRows := append(append([]database.Author{}, titleRows...), twins...)
		for _, a := range junkRows {
			junkIDs[a.ID] = true
		}
		idx := newTitleRelinkIndex(allBooksCore, authors, byName, seriesByID, junkIDs)
		creator := newAuthorPathLinkCreatorVia(store, env.Writer, !relinkWrite)
		rel, rErr := relinkTitleAsAuthorBooks(ctx, t6g1RelinkStore{store, env.Writer}, env.ManualOnly, creator, junkRows, &idx, relinkWrite, params.Limit, opID, log)
		if rErr != nil {
			return rErr
		}
		for _, r := range rel.Relinks {
			switch r.Outcome {
			case titleRelinkOutcomeRelink:
				report.RelinkPlanned++
				if relinkWrite {
					report.Relinked++
				}
			case titleRelinkOutcomeNoCandidate:
				report.RelinkNoCandidate++
			case titleRelinkOutcomeConflict:
				report.RelinkConflict++
			case titleRelinkOutcomeITunes:
				report.RelinkSkippedITunes++
			case titleRelinkOutcomeOwnerManual:
				report.RelinkSkippedOwnerManual++
			case titleRelinkOutcomeUserLocked:
				report.RelinkSkippedUserLocked++
			case titleRelinkOutcomeFailed:
				report.RelinkFailed++
			case titleRelinkOutcomeAmbiguous:
				report.RelinkAmbiguous++
			case titleRelinkOutcomeDeferred:
				report.RelinkDeferred++
			}
		}
		report.RelinkNewAuthors = len(rel.NewAuthors)
		report.RelinkJournalRows = rel.JournalRows
		for _, na := range rel.NewAuthors {
			log.Info("author-strip-merge relink author row", "author_id", na.AuthorID, "name", na.Name, "books", na.Books, "created", relinkWrite)
		}
		if params.RelinkTitleAsAuthor {
			relinkedBooks = rel.RelinkedBooks
			// A numbered twin whose every book now carries its real author
			// holds no credit worth keeping: delete it with the title rows.
			// Only then: its books' titles were never judged, so deleting it
			// with any book still credited would strip a credit no gate
			// checked.
			if params.DeleteTitleAsAuthor {
				for _, tw := range twins {
					if rel.AllRelinked[tw.ID] {
						report.TwinDeletes++
						plans = append(plans, authorStripPlan{from: tw, reason: "title-as-author-twin"})
					}
				}
			}
		}
	}

	plans = dropMergesIntoRemovedRows(plans, &report, log)

	// Deterministic order so a limited run is reproducible and a dry run
	// describes the same prefix the apply will take.
	sort.Slice(plans, func(i, j int) bool { return plans[i].from.ID < plans[j].from.ID })
	if params.Limit > 0 && len(plans) > params.Limit {
		plans = plans[:params.Limit]
	}

	// Every row this run will delete, so that "is this book left authorless"
	// is judged the same way whether or not the earlier deletes have landed
	// yet. Without this the apply sees row A's removal before it evaluates row
	// B and the dry run does not — and the dry run is the number the operator
	// reads before enabling the flag.
	doomed := make(map[int]bool, len(plans))
	for _, pl := range plans {
		if pl.into == nil {
			doomed[pl.from.ID] = true
		}
	}
	heldBooks := map[string]struct{}{}
	lockedBooks := map[string]struct{}{}

	// A report-only run reads every plan ahead of the loop, on a pool; the loop
	// below only folds those results in. The apply reads and writes in the loop.
	var previews []authorStripPreview
	if !params.Apply {
		previews = previewAuthorStripPlans(ctx, env, plans, doomed, relinkedBooks, canonicalUnknown, log)
	}

	for i, pl := range plans {
		if ctx.Err() != nil {
			// A destructive op that stops at 700/812 must say where it
			// stopped; the summary is the only record of what landed.
			log.Info("author-strip-merge cancelled", "at", i, "of", len(plans), "summary", report.summary())
			return ctx.Err()
		}
		if i%25 == 0 {
			env.Progress(i, len(plans), "Applying author repairs…")
		}
		if canonicalUnknown != nil && pl.from.ID == canonicalUnknown.ID {
			// Unreachable through the classifier above; kept so that a future
			// planning branch cannot delete or merge away the fallback row.
			continue
		}
		if !params.Apply && pl.reason == "unmatched" {
			// The control on delete_unmatched is "read the list first", and a
			// 60-line sample is not the list. Report-only runs log every row
			// the flag would delete; the apply keeps the sample so its log
			// stays the size of a summary, not of the change.
			log.Info("author-strip-merge would delete unmatched row",
				"author_id", pl.from.ID, "name", pl.from.Name)
		}
		if len(report.Sample) < authorStripMergeSampleLimit {
			if pl.into != nil {
				report.Sample = append(report.Sample,
					fmt.Sprintf("merge %q -> %q", pl.from.Name, pl.into.Name))
			} else {
				report.Sample = append(report.Sample,
					fmt.Sprintf("delete %q (%s)", pl.from.Name, pl.reason))
			}
		}

		if pl.into != nil {
			// A report-only run walks the merge as a dry run: it reads the credits
			// and the user's locks the apply reads, so merges-held-user-locked is the
			// apply's own number and the preview does not promise a merge the apply
			// will hold. It writes nothing and counts neither merged nor
			// books-touched, which stay the apply's.
			if !params.Apply {
				err := previews[i].err
				switch {
				case errors.Is(err, errAuthorMergeUserLocked):
					report.MergesHeldUserLocked++
					log.Info("author-strip-merge: merge would be held, a book has its author locked by the user",
						"from_id", pl.from.ID, "from", pl.from.Name, "into", pl.into.Name, "reason", err)
				case err != nil:
					report.Failed++
					log.Warn("author-strip-merge: merge would fail",
						"from_id", pl.from.ID, "from", pl.from.Name, "into", pl.into.Name, "err", err)
				}
				continue
			}
			// mergeAuthorInto rewrites the book_authors junction, moves the
			// denormalized book.AuthorID when it named the row being removed,
			// and only then deletes. Reused rather than reimplemented: the
			// AuthorID step is exactly the one whose absence stranded ~212
			// authors' books in the 2026-08-24 dangling-AuthorID incident.
			n, _, err := mergeAuthorIntoVia(ctx, store, env.Writer, pl.from, *pl.into, false, opID, log)
			report.BooksTouched += n
			if errors.Is(err, errAuthorMergeUserLocked) {
				// Held, not failed: a lock is doing its job. The row stays and a
				// later run merges it once the lock is lifted.
				report.MergesHeldUserLocked++
				log.Info("author-strip-merge: merge held, a book has its author locked by the user",
					"from_id", pl.from.ID, "from", pl.from.Name, "into", pl.into.Name, "books_moved", n, "reason", err)
				continue
			}
			if err != nil {
				report.Failed++
				log.Warn("author-strip-merge: merge failed",
					"from_id", pl.from.ID, "from", pl.from.Name, "into", pl.into.Name, "err", err)
				continue
			}
			// mergeAuthorInto removed the row with MergeDeleteAuthor, which
			// writes the redirect for the old id (stale references self-heal)
			// and moves the row's aliases to the survivor, in the delete's batch.
			report.Merged++
			continue
		}

		// Deletes go through the same function in both modes: with dryRun
		// set it reads every credit and reports what it WOULD do, so the
		// authorless count in a report-only run is the apply's own number
		// rather than a second estimate that could drift from it. The
		// report-only call was made ahead of this loop, on the pool
		// (previewAuthorStripPlans).
		var (
			n              int
			held, lockHeld []string
			err            error
		)
		if params.Apply {
			n, held, lockHeld, err = unlinkAndDeleteAuthorVia(ctx, store, env.Writer, pl.from, doomed, relinkedBooks, false, log)
		} else {
			n, held, lockHeld, err = previews[i].n, previews[i].held, previews[i].lockHeld, previews[i].err
		}
		// Partial counts are still real work (or real prediction): a row that
		// failed on its third book did rewrite two, and the report must not
		// shrink because of it.
		for _, id := range held {
			heldBooks[id] = struct{}{}
		}
		for _, id := range lockHeld {
			lockedBooks[id] = struct{}{}
		}
		if params.Apply {
			report.BooksTouched += n
		}
		if err != nil {
			report.Failed++
			log.Warn("author-strip-merge: delete failed",
				"author_id", pl.from.ID, "name", pl.from.Name, "reason", pl.reason, "err", err)
			continue
		}
		if len(lockHeld) > 0 {
			report.RowsHeldUserLocked++
			log.Info("author-strip-merge: junk row kept, a book that credits it has its author locked by the user",
				"author_id", pl.from.ID, "name", pl.from.Name, "locked_books", len(lockHeld))
		}
		if len(held) > 0 {
			// The row still credits books it is the only author of: kept.
			report.RowsHeldSoleCredit++
			log.Info("author-strip-merge: junk row kept, it is the only author credit of some books",
				"author_id", pl.from.ID, "name", pl.from.Name, "held_books", len(held))
			continue
		}
		if len(lockHeld) > 0 {
			continue
		}
		if params.Apply {
			report.Deleted++
		}
	}
	report.BooksHeldSoleCredit = len(heldBooks)
	report.BooksHeldUserLocked = len(lockedBooks)

	env.Progress(len(plans), len(plans), report.summary())
	log.Info("author-strip-merge done", "summary", report.summary())
	for _, s := range report.Sample {
		log.Info("author-strip-merge plan", "change", s)
	}
	if !params.Apply {
		log.Info("author-strip-merge: REPORT ONLY — pass apply=true to write these changes")
	}
	return nil
}

// dropMergesIntoRemovedRows removes every merge whose target is itself the
// source of another plan in this run, and counts it in
// report.MergeTargetRemoved (and out of report.Mergeable).
//
// 🔴 WHY. Every plan removes its `from` row: a delete drops it, a merge folds
// it into its target and then drops it. A merge into such a row cannot be
// made safe by ordering. With the target deleted first, mergeAuthorInto
// (which never checks that `into` still exists) writes the deleted row's ID
// into book.AuthorID and the junction: the 2026-08-24 dangling-AuthorID
// incident. With the merge first, the target's delete re-reads its credits
// and unlinks the merged-in books too, which the title-as-author gate never
// judged (it judged the target's credits before the merge). So the delete
// set and the merge-target set are made disjoint here, at planning time and
// before Limit, which keeps the dry run's plan and counts identical to the
// apply's.
//
// The shape this was written for, "01 Arcane Chef 2" stripping to "Arcane
// Chef 2" (a row the same run deletes as title-as-author), no longer reaches
// here: the planner refuses a title-as-author target as target-is-junk
// before a merge is planned, flag on or off. This remains the backstop for
// any other plan that removes a merge's target (a junk or unmatched delete,
// a placeholder merge).
//
// One pass on purpose: a merge dropped here leaves its source alive, which
// could in principle re-admit a merge into that source, but that source still
// carries the numbering this op exists to remove, so merging into it would be
// junk into junk. The dropped rows are reported and left for a later run.
func dropMergesIntoRemovedRows(plans []authorStripPlan, report *authorStripMergeReport, log *slog.Logger) []authorStripPlan {
	removed := make(map[int]string, len(plans))
	for _, pl := range plans {
		removed[pl.from.ID] = pl.reason
	}
	kept := plans[:0]
	for _, pl := range plans {
		if pl.into != nil {
			if reason, gone := removed[pl.into.ID]; gone {
				report.MergeTargetRemoved++
				if pl.reason == "merge" {
					report.Mergeable--
				}
				log.Info("author-strip-merge: not merging into a row this run removes",
					"from_id", pl.from.ID, "from", pl.from.Name,
					"into_id", pl.into.ID, "into", pl.into.Name, "into_reason", reason)
				continue
			}
		}
		kept = append(kept, pl)
	}
	return kept
}

// isRealAuthor reports whether author id exists and is not junk by name
// (authorjunk.ClassifyName). A lookup that fails or finds nothing answers false:
// a credit that cannot be shown to be a person does not count as the book's
// remaining author, so the book is held rather than left to it.
func isRealAuthor(store interface {
	GetAuthorByID(id int) (*database.Author, error)
}, id int) bool {
	a, err := store.GetAuthorByID(id)
	if err != nil || a == nil || a.ID != id {
		return false
	}
	return !authorjunk.ClassifyName(a.Name).Junk()
}

// unlinkAndDeleteAuthorVia removes a junk author from every book that credits it
// and then deletes the row, returning the number of books rewritten and the
// IDs of those books left with no credit once every row in doomed (the run's
// whole delete set) is gone. With dryRun set it walks the same credits and
// returns the same answer without writing anything. The write itself removes
// only from's credit: rows still doomed but not yet processed keep theirs
// until their own turn, so their primary-author rewrite still finds the book.
//
// This is mergeAuthorInto's shape without a destination, and it exists because
// store.DeleteAuthor alone is NOT safe for an author that has books: it sweeps
// the book_authors junction but leaves the denormalized book.AuthorID pointing
// at the row it just deleted. That single missing step is the whole mechanism
// of the 2026-08-24 incident, where two entity handlers stranded ~212 authors'
// books behind ids that no longer resolve.
//
// A book is NEVER left without an author (owner decision 2026-10-21; this used
// to be the intended outcome). A book whose only author credit is from, with no
// surviving or soon-relinked author, keeps the credit and is returned in held;
// when held is not empty the row is NOT deleted (a delete would sweep the
// credit), so a later run can finish once evidence or a real author exists.
// relinked holds books the title-as-author relink gives a real author in this
// same run (a dry run has not written them yet), which are not at risk.
//
// A book whose author the user locked (author_name) is left exactly as it is,
// whatever other credits it has, and is returned in lockHeld; like a held book it
// keeps the row from being deleted. The check runs in a dry run too. A lock set
// that cannot be read is an error before that book is written or the row is
// deleted. The credits and the primary are written in one commit that reads the
// lock again inside it, so a lock saved after the check above holds that write
// whole (the book is then returned in lockHeld) and nothing is ever put back.
//
// It takes a reader and a writer, so the native kind reaches it through its run's
// gated writer and HEAD's shell through the plugin's store.
func unlinkAndDeleteAuthorVia(ctx context.Context, store authorStripMergeStore, writer authorStripMergeWriter, from database.Author, doomed map[int]bool, relinked map[string]bool, dryRun bool, log *slog.Logger) (unlinked int, held, lockHeld []string, err error) {

	// ForRelink, not WithRole: the trash is included, because DeleteAuthor
	// below sweeps the author out of trashed books' junction rows too.
	books, err := store.GetBooksByAuthorIDForRelinkCore(from.ID)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("get books for author %d: %w", from.ID, err)
	}

	for _, book := range books {
		if ctx.Err() != nil {
			return unlinked, held, lockHeld, ctx.Err()
		}
		bookAuthors, err := store.GetBookAuthors(book.ID)
		if err != nil {
			// Do NOT fall through to DeleteAuthor after this: dropping the row
			// while a book still credits it is precisely the orphaning this
			// function exists to avoid.
			return unlinked, held, lockHeld, fmt.Errorf("get book authors for %s: %w", book.ID, err)
		}

		// The user's lock comes before anything about this book is decided or
		// written. Locked: the book keeps every credit and its primary, and the
		// row stays (the book still names it). Unreadable: the run stops here,
		// before this book is written and before the row is deleted.
		locks, lerr := database.LoadFieldLocks(store, book.ID)
		if lerr != nil {
			return unlinked, held, lockHeld, fmt.Errorf("book %s NOT unlinked: %w", book.ID, lerr)
		}
		if locks.Locked(database.FieldKeyAuthorName) {
			lockHeld = append(lockHeld, book.ID)
			continue
		}

		var remaining []database.BookAuthor
		survivors := 0
		for _, ba := range bookAuthors {
			if ba.AuthorID == from.ID {
				continue
			}
			// A survivor is an author-role credit (a narrator is never one) whose
			// author is not itself junk by name: the same test the junk-author
			// repair uses (hasOtherRealAuthorCredit), so the two never disagree.
			if !doomed[ba.AuthorID] && isPrimaryAuthorRole(ba.Role) && isRealAuthor(store, ba.AuthorID) {
				survivors++
			}
			ba.Position = len(remaining)
			remaining = append(remaining, ba)
		}
		// A book is held only if nothing survives in the junction AND
		// its denormalized primary does not name some third, living author
		// (junction and AuthorID are known to diverge on this library; a book
		// whose primary is not being touched keeps that credit).
		keepsPrimary := book.AuthorID != nil && *book.AuthorID != from.ID && !doomed[*book.AuthorID] &&
			isRealAuthor(store, *book.AuthorID)
		// A trashed book does not hold the row: it is not in the library, and a
		// junk row that only trashed books still credit would otherwise stay
		// for ever.
		if survivors == 0 && !keepsPrimary && !relinked[book.ID] && !book.IsSoftDeleted() {
			// The only author credit: kept, not removed.
			held = append(held, book.ID)
			continue
		}
		if dryRun {
			unlinked++
			continue
		}

		// Move the denormalized primary off the row being deleted along with the
		// credits: promote the first surviving credit, or clear it when nothing is
		// left. Hydrate the full row rather than writing the BookCore projection,
		// whose heavy fields are nil and whose guard-preserved Author would still
		// name the deleted row (STOREFID W5d-1).
		primaryNamesFrom := book.AuthorID != nil && *book.AuthorID == from.ID
		var promoted *database.Author
		if primaryNamesFrom && len(remaining) > 0 {
			survivor, err := store.GetAuthorByID(remaining[0].AuthorID)
			if err != nil {
				return unlinked, held, lockHeld, fmt.Errorf("load surviving author %d for %s: %w", remaining[0].AuthorID, book.ID, err)
			}
			promoted = survivor
		}
		// ONE commit for the credits and the primary, with the user's lock read
		// inside it (database.ModifyBookCreditsRespectingLocks): a lock saved
		// before the commit holds the whole write, so there is no credit write to
		// put back and no window between two writes. It also covers the book whose
		// junk row is a co-author, where no primary is rewritten at all.
		//
		// What was decided above (the survivors, whether the book is held, who is
		// promoted) was decided on the credits and primary as READ. The write is a
		// compare-and-set against them: a writer that changed either since makes
		// this write something nobody decided, so it is refused and the run stops
		// with the row kept (a re-run decides again). Nothing is ever written back
		// from the earlier read.
		//
		// Every failure below returns BEFORE DeleteAuthor, and a failed commit
		// wrote nothing, so GetBooksByAuthorIDForRelinkCore still lists this book
		// on a re-run. Deleting anyway would leave a book naming a row that no
		// longer exists, the 2026-08-24 mechanism, while the summary said failed=0.
		written, heldKeys, err := database.ModifyBookCreditsRespectingLocks(writer, store, book.ID, func(cur *database.Book, credits *database.BookCreditsEdit) error {
			// The whole primary is compared, not whether it names from: a primary that
			// was a third author and is nil now (or another author) names from in
			// neither read, yet the write below, decided on the first, would leave
			// the book with no author at all.
			if !slices.Equal(credits.Authors, bookAuthors) || !samePrimary(cur.AuthorID, book.AuthorID) {
				return errUnlinkInputsChanged
			}
			credits.Authors = slices.Clone(remaining)
			if primaryNamesFrom {
				cur.AuthorID = nil
				cur.Author = nil
				if promoted != nil {
					id := promoted.ID
					cur.AuthorID = &id
					cur.Author = promoted
				}
			}
			return nil
		})
		switch {
		case len(heldKeys) > 0:
			lockHeld = append(lockHeld, book.ID)
			continue
		case errors.Is(err, errUnlinkInputsChanged):
			return unlinked, held, lockHeld, fmt.Errorf("book %s NOT unlinked: its credits or primary author changed since they were read: %w", book.ID, err)
		case err != nil:
			return unlinked, held, lockHeld, fmt.Errorf("unlink book %s: %w", book.ID, err)
		case written == nil:
			return unlinked, held, lockHeld, fmt.Errorf("hydrate book %s for the unlink: not found", book.ID)
		}
		unlinked++
	}

	if dryRun || len(held) > 0 || len(lockHeld) > 0 {
		return unlinked, held, lockHeld, nil
	}
	if err := store.VerifyAuthorUnlinked(from.ID); err != nil {
		return unlinked, held, lockHeld, err
	}
	if err := writer.DeleteAuthor(from.ID); err != nil {
		return unlinked, held, lockHeld, fmt.Errorf("delete author %d: %w", from.ID, err)
	}
	return unlinked, held, lockHeld, nil
}

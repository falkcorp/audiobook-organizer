// file: internal/plugins/maintenance/narrator_split_joined.go
// guid: b580d009-3cf0-45d9-bf1b-18f6e1f6c33d

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/falkcorp/audiobook-organizer/internal/authormerge"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/operations/runcap"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/falkcorp/audiobook-organizer/internal/util"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
	"github.com/falkcorp/mediacore/tasks"
)

// --- split-joined-narrators ---
//
// Until 2026-09-23 most write paths stored a provider's or tag's whole cast as
// ONE narrator entity ("Dorrie Sacks, Jeff Hays, ..."), so ABS showed one chip
// for eight people. The store now keeps the junction per person on every
// write that changes a book's narrator text, but books already linked to a
// joined entity keep that link until something rewrites their narrator. This
// op repairs them: every narrator whose name util.SplitCreditNames breaks into
// two or more people is "joined"; each book crediting one gets that credit
// replaced, in place, by the people it names; and the joined entity, once no
// book links it, is deleted. A single name carrying its role ("Read by Ray
// Porter", "Ray Porter (Narrator)") is handled the same way: its books credit
// "Ray Porter" instead.
//
// The splitter keeps "Surname, Given" whole, so "Le Guin, Ursula" is not a
// joined name. Each credit then goes through util.CleanNarratorCredit with the
// BOOK's authors (owner rules 2026-09-23): translators, editors and
// introducers are dropped, a leading "By:" is stripped, and the book's own
// authors are dropped when a real narrator remains. A credit that is a URL, or
// that names only the book's authors, is NOT split: that book keeps its joined
// credit and is listed under held_for_review, since the text cannot tell a
// self-read from a mis-tagged author. A book with NO linked author is held
// the same way (book_has_no_authors): with nothing to check against, the
// author-drop rule cannot run, and splitting would keep an author credited as
// a narrator.
//
// A book_narrators row whose book no longer exists is an ORPHAN link, left by
// DeleteBook before it tore the junction row down. It is not a book: it is
// never previewed or split, the dry run counts it (orphan_links), and apply
// clears it (ledgered as narrator_orphan_unlink, book re-checked first). An
// orphan still linking a joined entity would otherwise hold that entity
// undeletable forever.
//
// Guards, as in purge-empty-narrators:
//   - DRY RUN by default. The report lists the joined names, what each splits
//     into, and how many books credit it.
//   - Scan stand-down on apply, with the per-item lease check.
//   - Each book's credits are RE-READ right before its rewrite, so a credit a
//     concurrent writer changed since the bulk read is rewritten from its
//     current value, not the stale one.
//   - A joined entity is deleted only after a live link re-check says zero.
//   - Undo-ledger row before every write, fail closed. A split book and a
//     deleted joined entity are journaled as the narrator merge's rows
//     (undo.ChangeTypeNarratorMergeCredits / ...Delete), so undoing the run
//     from Activity puts both back. An orphan unlink is record-only: its book
//     no longer exists.
//   - The book's narrator text changes with its credits, in one commit, when it
//     names the same people the credits did. A text that says something else is
//     left alone.
//
// SEQUENTIAL on purpose: each rewrite and each delete is a pebble.Sync commit,
// and DeleteNarrator sweeps the whole junction. The population is small (157
// joined names of 961 in production on 2026-09-22), so a pool would only add
// interleaving with no speed to win.

const splitJoinedSampleLimit = 100

// splitJoinedPreviewLimit caps the per-book preview. It is set well above the
// 306 books production had on 2026-09-23 so the review sees every book, while
// keeping a pathological store from producing an unbounded result.
const splitJoinedPreviewLimit = 2000

var errSplitJoinedStandDownLost = errors.New("split-joined-narrators: scan stand-down lease lost; remaining work abandoned")

type splitJoinedNarratorsParams struct {
	// Apply, if true, rewrites credits and deletes emptied joined entities.
	// Default false: report only.
	Apply bool `json:"apply"`
	// Limit caps how many books are rewritten in one run (0 = no cap). A run
	// resumed after a restart counts the books its interrupted attempt took
	// against the same Limit (run_cap.go).
	Limit int `json:"limit"`
}

// joinedNarratorSample describes a joined entity. RawSplit is the name split
// on separators only, BEFORE the per-book rules drop authors, translators and
// the like; what a book would actually get is in splitBookPreview.
type joinedNarratorSample struct {
	NarratorID int      `json:"narrator_id"`
	Name       string   `json:"name"`
	RawSplit   []string `json:"raw_split"`
	Books      int      `json:"books"`
}

// splitBookPreview is what one book's narrator credits would become: the
// ordered names before and after, and the pieces of a joined credit the rules
// removed. Held credits stay in After unchanged.
type splitBookPreview struct {
	BookID  string   `json:"book_id"`
	Title   string   `json:"title"`
	Authors []string `json:"authors"`
	Before  []string `json:"before"`
	After   []string `json:"after"`
	Dropped []string `json:"dropped,omitempty"`
}

type heldSplitCredit struct {
	BookID string `json:"book_id"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

type splitJoinedReport struct {
	TotalNarrators int                    `json:"total_narrators"`
	Joined         int                    `json:"joined"`
	JoinedSample   []joinedNarratorSample `json:"joined_sample,omitempty"`
	BooksAffected  int                    `json:"books_affected"`
	// HeldForReview counts (book, joined credit) pairs left unsplit because
	// the credit is junk or names only the book's authors. Reported in the
	// dry run too.
	HeldForReview       int               `json:"held_for_review"`
	HeldForReviewSample []heldSplitCredit `json:"held_for_review_sample,omitempty"`
	// BooksPreview lists, for every affected book up to
	// splitJoinedPreviewLimit, what its credits would become. Built in the
	// dry run and before an apply from the same splitCredits call the apply
	// makes, so it shows the rules' effect rather than the raw split.
	BooksPreview []splitBookPreview `json:"books_preview,omitempty"`
	// BooksWithDrops counts books where the rules removed at least one piece
	// of a joined credit (an author, a translator, ...).
	BooksWithDrops int `json:"books_with_drops"`
	// OrphanLinks counts book_narrators rows linking a joined narrator whose
	// book no longer exists. Apply clears them.
	OrphanLinks        int      `json:"orphan_links"`
	OrphanLinkSample   []string `json:"orphan_link_sample,omitempty"`
	OrphanLinksCleared int      `json:"orphan_links_cleared"`
	OrphanClearFailed  int      `json:"orphan_links_clear_failed"`
	// Apply only.
	BooksRewritten int `json:"books_rewritten"`
	BooksUnchanged int `json:"books_unchanged"`
	BooksFailed    int `json:"books_failed"`
	// BooksGone counts books deleted between the review pass and their
	// rewrite: nothing is written for them.
	BooksGone        int    `json:"books_gone,omitempty"`
	JournalFailed    int    `json:"journal_failed"`
	NarratorsDeleted int    `json:"narrators_deleted"`
	NarratorsHeld    int    `json:"narrators_held_still_linked"`
	NarratorsFailed  int    `json:"narrators_delete_failed"`
	Aborted          string `json:"aborted,omitempty"`
}

func (r splitJoinedReport) summary() string {
	s := fmt.Sprintf("narrators=%d joined=%d books_affected=%d orphan_links=%d held_for_review=%d rewritten=%d unchanged=%d failed=%d "+
		"orphans_cleared=%d orphan_clear_failed=%d journal_failed=%d joined_deleted=%d joined_held(still linked)=%d joined_delete_failed=%d",
		r.TotalNarrators, r.Joined, r.BooksAffected, r.OrphanLinks, r.HeldForReview, r.BooksRewritten, r.BooksUnchanged, r.BooksFailed,
		r.OrphanLinksCleared, r.OrphanClearFailed, r.JournalFailed, r.NarratorsDeleted, r.NarratorsHeld, r.NarratorsFailed)
	if r.Aborted != "" {
		s += " ABORTED: " + r.Aborted
	}
	return s
}

func (p *Plugin) splitJoinedNarratorsDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.split-joined-narrators",
		Preview:     sdk.PreviewSpec{Params: splitJoinedNarratorsParams{}},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Split joined narrators",
		Description: "Finds narrator entries that are a whole cast in one name (\"A, B & C\"), relinks every " +
			"book crediting one to the individual people, and deletes the joined entry once nothing links " +
			"it. \"Surname, Given\" names are left whole. DRY-RUN BY DEFAULT: pass apply=true to write. " +
			"limit caps books rewritten per run. Holds the scan stand-down on apply. Idempotent.",
		// ResumeRestart with a checkpoint (run_cap.go): the writes are
		// idempotent (CreateNarrator gets or creates by name, each book is
		// re-read and skipped when nothing changes), but a rewritten book leaves
		// BooksLinkingNarrators, so a plain re-run took the NEXT limit books,
		// for up to twice the approved count. A resume takes what limit has
		// left. The native kind derives ResumeContinue from this (t6g5Resume).
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.split-joined-narrators",
		Cancellable:     true,
		Timeout:         30 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runSplitJoinedNarrators,
	}
}

func (p *Plugin) runSplitJoinedNarrators(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	resume, rawParams, err := headRunCap(rawParams, reporter)
	if err != nil {
		return err
	}
	var params splitJoinedNarratorsParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	report, err := p.splitJoinedNarratorsResumed(ctx, params, reporter, resume)
	// Persist the report even when the run failed: a partial apply's counts
	// and the dry run's per-book preview are what the owner reviews, and until
	// 2026-09-23 this discarded them, so GET /operations/:id/result had
	// nothing and the preview existed only in memory.
	if serr := registry.ReporterSetResult(reporter, report); serr != nil {
		reporter.Logger().Warn("split-joined-narrators: report not persisted", "err", serr)
	}
	return err
}

// joinedNarrator is a narrator record to repair.
type joinedNarrator struct {
	// Name is the record's name; Credit is what is read as the credit: Name, or
	// Name with its two people separated where only the library can tell them
	// apart.
	Name, Credit string
	// First is set with a rewritten Credit: the first of the two.
	First string
}

// joinedNarrators finds the narrator records to repair, by ID: a name that is
// two or more people, one person's name with a role written into it ("Read by
// X", "X (Narrator)"), or no narrator at all ("X (eds.)").
//
// "Steve Blum, Logic" reads as "Surname, Given" to the splitter, and nothing in
// the text says otherwise. The library does: "Steve Blum" is a narrator of his
// own, so the part after the comma is somebody else.
func joinedNarrators(narrators []database.Narrator) map[int]joinedNarrator {
	known := make(map[string]bool, len(narrators))
	for _, n := range narrators {
		if len(strings.Fields(n.Name)) > 1 && !strings.Contains(n.Name, ",") {
			known[util.FoldKey(n.Name)] = true
		}
	}
	out := make(map[int]joinedNarrator)
	for _, n := range narrators {
		if strings.TrimSpace(n.Name) == "" {
			continue
		}
		j := joinedNarrator{Name: n.Name, Credit: n.Name}
		people, verdict := util.CleanNarratorCredit(n.Name, nil)
		if verdict == util.NarratorCreditPeople && len(people) == 1 {
			if l, r, ok := strings.Cut(people[0], ","); ok && !strings.Contains(r, ",") &&
				!nameSuffixes[util.FoldKey(r)] && known[util.FoldKey(l)] {
				j.First, j.Credit = strings.TrimSpace(l), strings.TrimSpace(l)+" & "+strings.TrimSpace(r)
				out[n.ID] = j
				continue
			}
		}
		// Junk (a URL) counts only when it splits, as before: it is then held.
		if len(util.SplitCreditNames(n.Name)) > 1 || verdict == util.NarratorCreditEmpty ||
			(verdict == util.NarratorCreditPeople && (len(people) != 1 || people[0] != n.Name)) {
			out[n.ID] = j
		}
	}
	return out
}

// nameSuffixes follow a comma without starting another name.
var nameSuffixes = map[string]bool{"jr": true, "sr": true, "ii": true, "iii": true, "iv": true, "phd": true, "md": true}

// splitNarratorText is the book's narrator text after its credits went from
// before to after. It changes only when it names exactly the people before did;
// otherwise the text and the credits already disagreed, and it is returned as is.
func splitNarratorText(text string, before, after []string) string {
	if strings.TrimSpace(text) == "" || util.FoldKey(text) != util.FoldKey(strings.Join(before, " ")) {
		return text
	}
	if out := strings.Join(after, ", "); slices.Equal(util.SplitCreditNames(out), after) {
		return out
	}
	return strings.Join(after, " & ") // a comma would be read as "Surname, Given"
}

// splitCredits returns rows with every joined credit replaced, in its
// position, by the narrators util.CleanNarratorCredit finds in it for this
// book. A joined credit whose verdict is not NarratorCreditPeople is KEPT as
// is and returned in held. resolve maps a person to a narrator ID; it is not
// called for held credits, so a dry run can pass a resolver that only
// records. A narrator credited twice is kept at its first position. Positions
// and roles are renumbered from 0. changed is false when nothing was split.
func splitCredits(bookID string, rows []database.BookNarrator, joined map[int]joinedNarrator, bookAuthors []string,
	resolve func(string) (int, error)) (out []database.BookNarrator, changed bool, held []heldSplitCredit, err error) {
	ordered := append([]database.BookNarrator(nil), rows...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Position < ordered[j].Position })
	var ids []int
	seen := make(map[int]bool)
	add := func(id int) {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, r := range ordered {
		j, isJoined := joined[r.NarratorID]
		if !isJoined {
			add(r.NarratorID)
			continue
		}
		people, verdict := util.CleanNarratorCredit(j.Credit, bookAuthors)
		reason := ""
		switch {
		case verdict != util.NarratorCreditPeople:
			reason = splitVerdictReason(verdict)
		case len(bookAuthors) == 0:
			reason = splitReasonNoAuthors
		case j.First != "" && slices.ContainsFunc(bookAuthors, func(a string) bool { return util.FoldKey(a) == util.FoldKey(j.First) }):
			reason = splitReasonAlias
		}
		if reason != "" {
			held = append(held, heldSplitCredit{BookID: bookID, Name: j.Name, Reason: reason})
			add(r.NarratorID)
			continue
		}
		changed = true
		for _, person := range people {
			id, rerr := resolve(person)
			if rerr != nil {
				return nil, false, held, fmt.Errorf("resolve %q: %w", person, rerr)
			}
			add(id)
		}
	}
	if !changed {
		return rows, false, held, nil
	}
	out = make([]database.BookNarrator, 0, len(ids))
	for i, id := range ids {
		role := "narrator"
		if i > 0 {
			role = "co-narrator"
		}
		out = append(out, database.BookNarrator{BookID: bookID, NarratorID: id, Role: role, Position: i})
	}
	return out, true, held, nil
}

// narratorNames lists a credit list's names in order.
func narratorNames(rows []database.BookNarrator, nameOf map[int]string) []string {
	ordered := append([]database.BookNarrator(nil), rows...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Position < ordered[j].Position })
	out := make([]string, 0, len(ordered))
	for _, r := range ordered {
		out = append(out, nameOf[r.NarratorID])
	}
	return out
}

// splitJournal is the run's ledger writer in the shape authormerge.Step takes.
type splitJournal struct{ w narratorPurger }

func (j splitJournal) CreateOperationChange(c *database.OperationChange) error {
	return j.w.RecordOperationChange(c)
}

// previewSplit renders one book's before/after credits by name. Dropped lists
// the separator-split pieces of each joined credit that did not survive
// verbatim into after: removed as an author or a role credit, or rewritten
// (a "By:" prefix stripped), in which case the cleaned name is in After.
func previewSplit(b *database.Book, authors []string, before, after []database.BookNarrator,
	joined map[int]joinedNarrator, nameOf map[int]string) splitBookPreview {
	pv := splitBookPreview{BookID: b.ID, Title: b.Title, Authors: append([]string(nil), authors...)}
	sort.Strings(pv.Authors)
	pv.Before = narratorNames(before, nameOf)
	pv.After = narratorNames(after, nameOf)
	kept := make(map[string]bool, len(pv.After))
	for _, n := range pv.After {
		kept[n] = true
	}
	for _, r := range before {
		j, isJoined := joined[r.NarratorID]
		if !isJoined || kept[j.Name] {
			continue
		}
		for _, piece := range util.SplitCreditNames(j.Credit) {
			if !kept[piece] {
				pv.Dropped = append(pv.Dropped, piece)
			}
		}
	}
	return pv
}

// splitReasonNoAuthors holds a credit on a book with no linked author: the
// author-drop rule has nothing to check against, so a split could keep an
// author credited as a narrator.
const splitReasonNoAuthors = "book_has_no_authors"

// splitReasonAlias holds "D.M. Rhodes, Razzmatazz" on a book by D.M. Rhodes:
// the second name may be the author's own pen name, not another narrator.
const splitReasonAlias = "second_name_may_be_the_authors_alias"

func splitVerdictReason(v util.NarratorCreditVerdict) string {
	switch v {
	case util.NarratorCreditJunk:
		return "not_a_list_of_people"
	case util.NarratorCreditAllAuthors:
		return "names_only_the_books_authors"
	case util.NarratorCreditEmpty:
		return "no_narrator_left_after_cleaning"
	}
	return "unknown"
}

// bookAuthorNamesForSplit reads the names of every author credited on b
// (join plus author_id column). Fails closed: an incomplete list would turn
// an author into a narrator.
func bookAuthorNamesForSplit(store narratorSplitAuthorReader, b *database.Book) ([]string, error) {
	ids := make(map[int]bool)
	if b.AuthorID != nil && *b.AuthorID > 0 {
		ids[*b.AuthorID] = true
	}
	links, err := store.GetBookAuthors(b.ID)
	if err != nil {
		return nil, fmt.Errorf("read book authors: %w", err)
	}
	for _, l := range links {
		if l.AuthorID > 0 {
			ids[l.AuthorID] = true
		}
	}
	var names []string
	for id := range ids {
		a, err := store.GetAuthorByID(id)
		if err != nil {
			return nil, fmt.Errorf("read author %d: %w", id, err)
		}
		if a != nil {
			names = append(names, a.Name)
		}
	}
	return names, nil
}

// splitJoinedNarratorsKind is the native kind of maintenance.split-joined-narrators (F5-10).
const splitJoinedNarratorsKind tasks.Kind = "books.maintenance.split-joined-narrators"

// narratorSplitAuthorReader is the author reads that keep an author from
// becoming a narrator (bookAuthorNamesForSplit).
type narratorSplitAuthorReader interface {
	GetBookAuthors(bookID string) ([]database.BookAuthor, error)
	GetAuthorByID(id int) (*database.Author, error)
}

// narratorSplitReader is the reads the split makes.
type narratorSplitReader interface {
	narratorSplitAuthorReader
	ListNarrators() ([]database.Narrator, error)
	// BooksLinkingNarrators lists, per book, the whole credit list of every
	// book that links one of ids, failing closed (database.BooksLinkingNarrators).
	BooksLinkingNarrators(ids map[int]bool) (map[string][]database.BookNarrator, error)
	GetBookByID(id string) (*database.Book, error)
	GetBookNarrators(bookID string) ([]database.BookNarrator, error)
	NarratorLinkCount(narratorID int) (int, error)
}

// narratorSplitWriter is the writes the split makes beyond the purge's
// (narratorPurger: ledger rows, narrator delete, authors-cache invalidation).
type narratorSplitWriter interface {
	narratorPurger
	CreateNarrator(name string) (*database.Narrator, error)
	SetBookNarrators(bookID string, narrators []database.BookNarrator) error
	// ModifyBookCredits writes a book's narrator text and its credit list in
	// one commit.
	ModifyBookCredits(bookID string, fn func(book *database.Book, credits *database.BookCreditsEdit) error) (*database.Book, database.BookCreditsEdit, error)
}

// splitJoinedNarratorsEnv is what the split's core needs from its engine.
type splitJoinedNarratorsEnv struct {
	t6g5Base
	Lease t6g5LeaseFunc
	// Resume is what earlier attempts of this run spent of Limit (run_cap.go).
	Resume runcap.Resume
}

// splitJoinedNarratorsResumed is the v2 shell: HEAD's "database not
// initialized" check, then the shared core. resume is what an interrupted
// earlier attempt of the run spent of Limit (zero for a fresh run).
func (p *Plugin) splitJoinedNarratorsResumed(ctx context.Context, params splitJoinedNarratorsParams, reporter sdk.Reporter, resume runcap.Resume) (splitJoinedReport, error) {
	if p.deps.OpsStore() == nil {
		return splitJoinedReport{}, fmt.Errorf("database not initialized")
	}
	env := splitJoinedNarratorsEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, params.Apply), Lease: p.t6g5HeadLease(reporter), Resume: resume}
	return splitJoinedNarratorsCore(ctx, params, env)
}

// splitJoinedNarratorsKind builds the native kind. It writes narrator rows and
// each book's credits and row in one commit (ModifyBookCredits, which carries
// the author, cache and index rows of a book write), and their undo-ledger rows;
// pkg/ops has no narrator constant, so those count as books. HEAD declares none.
// The params decode into HEAD's struct after the mode key (apply) is refused.
func (p *Plugin) splitJoinedNarratorsKind(deps t6g5Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	// Each book is rewritten with it held (internal/booklock), so the kind runs
	// beside the scan and waits only for the book it is writing.
	// PreviewReads: the dry run is measured to write nothing
	// (maintenance_previews_write_nothing_test.go).
	eff := tasks.Writes(tasks.Res("books", string(ops.ResBooks)), tasks.Res("books", string(ops.ResAuthors)), tasks.Res("books", string(ops.ResOperations)), tasks.Res("books", string(ops.ResMetadataCache)), tasks.Res("books", string(ops.ResIndexes))).PerItem(t6g3Res(ops.ResBooks), t6g3Res(ops.ResMetadataCache), t6g3Res(ops.ResIndexes)).PreviewReads()
	return tasks.Task(splitJoinedNarratorsKind, tasks.TaskSpec[json.RawMessage, splitJoinedReport]{
		Common: t6g5Common(p.splitJoinedNarratorsDef(), splitJoinedNarratorsKind, eff, sched),
		Run: func(rc *tasks.RC, raw json.RawMessage) (splitJoinedReport, error) {
			var params splitJoinedNarratorsParams
			if err := t6g5DecodeParams(splitJoinedNarratorsKind, raw, &params, t6g5ModeKeys...); err != nil {
				return splitJoinedReport{}, err
			}
			base, err := t6g5NativeBase(splitJoinedNarratorsKind, rc, deps, true)
			if err != nil {
				return splitJoinedReport{}, err
			}
			resume, err := nativeRunCap(rc)
			if err != nil {
				return splitJoinedReport{}, fmt.Errorf("split-joined-narrators: %w", err)
			}
			return splitJoinedNarratorsCore(rc.Context(), params, splitJoinedNarratorsEnv{t6g5Base: base, Lease: t6g5NativeLease(rc, deps), Resume: resume})
		},
	})
}

// splitJoinedNarratorsCore is the shared body of both shells. The mode is
// env.Live; params.Apply is not read.
func splitJoinedNarratorsCore(ctx context.Context, params splitJoinedNarratorsParams, env splitJoinedNarratorsEnv) (splitJoinedReport, error) {
	store := env.Store
	if params.Limit < 0 {
		return splitJoinedReport{}, fmt.Errorf("split-joined-narrators: limit must be >= 0, got %d", params.Limit)
	}
	log := env.Logger
	log.Info("split-joined-narrators start", "apply", env.Live, "limit", params.Limit)

	env.Progress(0, 3, "Listing narrators…")
	narrators, err := store.ListNarrators()
	if err != nil {
		return splitJoinedReport{}, fmt.Errorf("list narrators: %w", err)
	}
	joined := joinedNarrators(narrators)
	report := splitJoinedReport{TotalNarrators: len(narrators), Joined: len(joined)}
	if len(joined) == 0 {
		env.Progress(3, 3, "no joined narrators — "+report.summary())
		return report, nil
	}

	env.Progress(1, 3, "Finding books that credit joined narrators…")
	ids := make(map[int]bool, len(joined))
	for id := range joined {
		ids[id] = true
	}
	books, err := store.BooksLinkingNarrators(ids)
	if err != nil {
		return report, fmt.Errorf("split-joined-narrators: %w", err)
	}
	// Separate orphan links (the book row is gone) from real books before
	// anything is counted, so every figure below is about books that exist.
	bookByID := make(map[string]*database.Book, len(books))
	var orphans []string
	for bookID := range books {
		b, berr := store.GetBookByID(bookID)
		if berr != nil {
			return report, fmt.Errorf("split-joined-narrators: book %s: read book: %w", bookID, berr)
		}
		if b == nil {
			orphans = append(orphans, bookID)
			delete(books, bookID)
			continue
		}
		bookByID[bookID] = b
	}
	sort.Strings(orphans)
	report.OrphanLinks = len(orphans)
	for _, id := range orphans {
		if len(report.OrphanLinkSample) >= splitJoinedSampleLimit {
			break
		}
		report.OrphanLinkSample = append(report.OrphanLinkSample, id)
	}
	report.BooksAffected = len(books)

	perNarrator := make(map[int]int)
	for _, rows := range books {
		counted := make(map[int]bool)
		for _, r := range rows {
			if ids[r.NarratorID] && !counted[r.NarratorID] {
				counted[r.NarratorID] = true
				perNarrator[r.NarratorID]++
			}
		}
	}
	joinedList := make([]database.Narrator, 0, len(joined))
	for _, n := range narrators {
		if _, ok := joined[n.ID]; ok {
			joinedList = append(joinedList, n)
		}
	}
	sort.Slice(joinedList, func(i, j int) bool {
		if perNarrator[joinedList[i].ID] != perNarrator[joinedList[j].ID] {
			return perNarrator[joinedList[i].ID] > perNarrator[joinedList[j].ID]
		}
		return joinedList[i].ID < joinedList[j].ID
	})
	for _, n := range joinedList {
		if len(report.JoinedSample) >= splitJoinedSampleLimit {
			break
		}
		report.JoinedSample = append(report.JoinedSample, joinedNarratorSample{
			NarratorID: n.ID, Name: n.Name, RawSplit: util.SplitCreditNames(joined[n.ID].Credit), Books: perNarrator[n.ID],
		})
	}

	// Per-book review pass, run in the dry run AND before an apply so both
	// report the same held set. It resolves nothing: the resolver only hands
	// out placeholder IDs so splitCredits can dedupe.
	sortedBooks := make([]string, 0, len(books))
	for id := range books {
		sortedBooks = append(sortedBooks, id)
	}
	sort.Strings(sortedBooks)
	authorsByBook := make(map[string][]string, len(books))
	placeholder := make(map[string]int)
	nameOf := make(map[int]string, len(narrators))
	for _, n := range narrators {
		nameOf[n.ID] = n.Name
	}
	dryResolve := func(name string) (int, error) {
		if id, ok := placeholder[name]; ok {
			return id, nil
		}
		placeholder[name] = -1 - len(placeholder)
		nameOf[placeholder[name]] = name
		return placeholder[name], nil
	}
	for _, bookID := range sortedBooks {
		b := bookByID[bookID]
		authors, aerr := bookAuthorNamesForSplit(store, b)
		if aerr != nil {
			return report, fmt.Errorf("split-joined-narrators: book %s: %w", bookID, aerr)
		}
		authorsByBook[bookID] = authors
		next, _, heldHere, serr := splitCredits(bookID, books[bookID], joined, authors, dryResolve)
		if serr != nil {
			return report, fmt.Errorf("split-joined-narrators: book %s preview: %w", bookID, serr)
		}
		preview := previewSplit(b, authors, books[bookID], next, joined, nameOf)
		if len(preview.Dropped) > 0 {
			report.BooksWithDrops++
		}
		if len(report.BooksPreview) < splitJoinedPreviewLimit {
			report.BooksPreview = append(report.BooksPreview, preview)
		}
		report.HeldForReview += len(heldHere)
		for _, h := range heldHere {
			if len(report.HeldForReviewSample) < splitJoinedSampleLimit {
				report.HeldForReviewSample = append(report.HeldForReviewSample, h)
			}
		}
	}
	log.Info("split-joined-narrators classified", "joined", report.Joined, "books_affected", report.BooksAffected,
		"orphan_links", report.OrphanLinks,
		"held_for_review", report.HeldForReview, "books_with_drops", report.BooksWithDrops, "sample", report.JoinedSample,
		"held_for_review_sample", report.HeldForReviewSample)

	if !env.Live {
		env.Progress(3, 3, "DRY RUN (nothing written) — "+report.summary())
		return report, nil
	}

	lease, sdErr := env.Lease(ctx, "split-joined-narrators apply")
	if sdErr != nil {
		return report, fmt.Errorf("split-joined-narrators: could not acquire scan stand-down; refusing to write: %w", sdErr)
	}
	defer lease.Release()
	opID := env.OpID
	defer func() {
		if report.BooksRewritten > 0 || report.NarratorsDeleted > 0 {
			env.Writer.InvalidateAuthorsCache()
		}
	}()

	// Limit counts the books the apply takes over every attempt of the run, so
	// a resume after a restart takes only what is left (run_cap.go).
	budget := env.Resume.Budget(params.Limit)
	bookIDs := sortedBooks
	if left, unlimited := budget.Remaining(); !unlimited && len(bookIDs) > left {
		bookIDs = bookIDs[:left]
	}
	if budget.Resumed() {
		log.Info("split-joined-narrators: resumed; books already taken against limit",
			"spent", budget.Prior(), "limit", params.Limit, "taking_now", len(bookIDs))
	}

	resolved := make(map[string]int)
	resolve := func(name string) (int, error) {
		if id, ok := resolved[name]; ok {
			return id, nil
		}
		n, err := env.Writer.CreateNarrator(name)
		if err != nil {
			return 0, err
		}
		if n == nil {
			return 0, fmt.Errorf("store returned no narrator")
		}
		resolved[name] = n.ID
		nameOf[n.ID] = n.Name
		return n.ID, nil
	}

	env.Progress(2, 3, fmt.Sprintf("Rewriting %d books…", len(bookIDs)))
	prog := t6g5NewProgress(env.t6g5Base, len(bookIDs))
	prog.Start(fmt.Sprintf("Rewriting %d books…", len(bookIDs)))
	for i, bookID := range bookIDs {
		if err := ctx.Err(); err != nil {
			prog.Done("cancelled — " + report.summary())
			return report, err
		}
		if lease.Lost() {
			report.Aborted = errSplitJoinedStandDownLost.Error()
			prog.Done(report.summary())
			return report, errSplitJoinedStandDownLost
		}
		// The book's slot of limit is spent and checkpointed before it is
		// written, so a resume never takes it again.
		if terr := budget.Take(); terr != nil {
			prog.Done(report.summary())
			return report, fmt.Errorf("split-joined-narrators: %w", terr)
		}
		// The book is held (internal/booklock) from the re-read until its
		// credits are written, so the scan and other writers of this book wait
		// for it and nothing else waits for the run. A book deleted since the
		// review pass is skipped (BooksGone).
		func() {
			release, lerr := booklock.Hold(ctx, bookID)
			if lerr != nil {
				report.BooksFailed++
				log.Warn("split-joined-narrators: could not lock the book, book skipped", "book_id", bookID, "err", lerr)
				return
			}
			defer release()
			if b, berr := store.GetBookByID(bookID); berr == nil && b == nil {
				report.BooksGone++
				return
			}
			// Re-read: the bulk scan may be minutes old. This pass creates the
			// narrators the split needs, outside the store's write below.
			current, rerr := store.GetBookNarrators(bookID)
			if rerr != nil {
				report.BooksFailed++
				log.Warn("split-joined-narrators: re-read failed, book skipped", "book_id", bookID, "err", rerr)
				return
			}
			if _, changed, _, serr := splitCredits(bookID, current, joined, authorsByBook[bookID], resolve); serr != nil {
				report.BooksFailed++
				log.Warn("split-joined-narrators: resolve failed, book skipped", "book_id", bookID, "err", serr)
				return
			} else if !changed {
				report.BooksUnchanged++
				return
			}
			var void func() error
			journalFailed, wrote := false, false
			_, _, werr := env.Writer.ModifyBookCredits(bookID, func(b *database.Book, credits *database.BookCreditsEdit) error {
				before := append([]database.BookNarrator(nil), credits.Narrators...)
				next, changed, _, serr := splitCredits(bookID, before, joined, authorsByBook[bookID], func(name string) (int, error) {
					if id, ok := resolved[name]; ok {
						return id, nil
					}
					return 0, errors.New("the credits changed while the book was held")
				})
				if serr != nil {
					return serr
				}
				if !changed {
					return database.ErrSkipBookWrite
				}
				text := ""
				if b.Narrator != nil {
					text = *b.Narrator
				}
				newText := splitNarratorText(text, narratorNames(before, nameOf), narratorNames(next, nameOf))
				row, jerr := undo.NewNarratorMergeCreditsRow(bookID,
					undo.NarratorCredits{Narrator: text, Narrators: &before},
					undo.NarratorCredits{Narrator: newText, Narrators: &next})
				if jerr == nil {
					void, jerr = authormerge.Step(splitJournal{env.Writer}, opID, row)
				}
				if jerr != nil {
					journalFailed = true
					return jerr
				}
				credits.Narrators = next
				if newText != text {
					b.Narrator = &newText
				}
				wrote = true
				return nil
			})
			if werr != nil {
				if void != nil {
					_ = void()
				}
				if journalFailed {
					report.JournalFailed++
				} else {
					report.BooksFailed++
				}
				log.Warn("split-joined-narrators: book NOT rewritten", "book_id", bookID, "journal_failed", journalFailed, "err", werr)
				return
			}
			if !wrote {
				report.BooksUnchanged++
				return
			}
			report.BooksRewritten++
		}()
		if (i+1)%50 == 0 {
			prog.StepN(i+1, fmt.Sprintf("Rewrote %d/%d…", report.BooksRewritten, len(bookIDs)))
		}
	}

	// Clear orphan links: junction rows for books that no longer exist.
	// Re-checked per row, so a book created under that ID since the review
	// pass is left alone.
	for _, bookID := range orphans {
		if err := ctx.Err(); err != nil {
			prog.Done("cancelled — " + report.summary())
			return report, err
		}
		if lease.Lost() {
			report.Aborted = errSplitJoinedStandDownLost.Error()
			prog.Done(report.summary())
			return report, errSplitJoinedStandDownLost
		}
		// The id is held (internal/booklock) across the re-check and the clear,
		// so a book the scan creates under it meanwhile is not cleared.
		func() {
			release, lerr := booklock.Hold(ctx, bookID)
			if lerr != nil {
				report.OrphanClearFailed++
				log.Warn("split-joined-narrators: could not lock the orphan's id, row kept", "book_id", bookID, "err", lerr)
				return
			}
			defer release()
			if b, berr := store.GetBookByID(bookID); berr != nil || b != nil {
				if berr != nil {
					report.OrphanClearFailed++
					log.Warn("split-joined-narrators: orphan re-check failed, row kept", "book_id", bookID, "err", berr)
				}
				return
			}
			current, rerr := store.GetBookNarrators(bookID)
			if rerr != nil {
				report.OrphanClearFailed++
				log.Warn("split-joined-narrators: orphan re-read failed, row kept", "book_id", bookID, "err", rerr)
				return
			}
			if len(current) == 0 {
				return
			}
			before, _ := json.Marshal(current)
			if jerr := env.Writer.RecordOperationChange(&database.OperationChange{
				ID:          ulid.Make().String(),
				OperationID: opID,
				BookID:      bookID,
				ChangeType:  undo.ChangeTypeNarratorOrphanUnlink,
				FieldName:   "book_narrators",
				OldValue:    string(before),
				NewValue:    "[]",
			}); jerr != nil {
				report.JournalFailed++
				log.Warn("split-joined-narrators: undo-ledger write failed, orphan row kept", "book_id", bookID, "err", jerr)
				return
			}
			if werr := env.Writer.SetBookNarrators(bookID, []database.BookNarrator{}); werr != nil {
				report.OrphanClearFailed++
				log.Warn("split-joined-narrators: orphan clear failed (its ledger row was already written)", "book_id", bookID, "err", werr)
				return
			}
			report.OrphanLinksCleared++
		}()
	}

	// Delete joined entities nothing links any more. A limited run leaves
	// some linked; they are held, and the next run finishes them.
	for _, n := range joinedList {
		if err := ctx.Err(); err != nil {
			prog.Done("cancelled — " + report.summary())
			return report, err
		}
		if lease.Lost() {
			report.Aborted = errSplitJoinedStandDownLost.Error()
			prog.Done(report.summary())
			return report, errSplitJoinedStandDownLost
		}
		links, lerr := store.NarratorLinkCount(n.ID)
		if lerr != nil {
			prog.Done(report.summary())
			return report, fmt.Errorf("split-joined-narrators: re-check narrator %d before delete: %w", n.ID, lerr)
		}
		if links > 0 {
			report.NarratorsHeld++
			continue
		}
		row, jerr := undo.NewNarratorMergeDeleteRow(n, 0)
		var void func() error
		if jerr == nil {
			void, jerr = authormerge.Step(splitJournal{env.Writer}, opID, row)
		}
		if jerr != nil {
			report.JournalFailed++
			log.Warn("split-joined-narrators: undo-ledger write failed, narrator NOT deleted", "narrator_id", n.ID, "err", jerr)
			continue
		}
		if derr := env.Writer.DeleteNarrator(n.ID); derr != nil {
			_ = void()
			report.NarratorsFailed++
			log.Warn("split-joined-narrators: delete failed", "narrator_id", n.ID, "err", derr)
			continue
		}
		report.NarratorsDeleted++
	}

	log.Info("split-joined-narrators complete", "summary", report.summary())
	prog.Done(report.summary())
	return report, nil
}

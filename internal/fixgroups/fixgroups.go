// file: internal/fixgroups/fixgroups.go
// guid: 10c45b80-83fd-4884-846b-246e0f977a38

// Package fixgroups is the one table that puts every library fix into a group.
//
// The owner asked (2026-12-21) for a few operations such as "Fix authors" in
// place of a long list of separate fixes: the default run does every member,
// and an advanced view ticks only some. This table is that list. Each group
// names its members in the order a run executes them, because a later member
// reads what an earlier one wrote (the credits backfill after the author id
// repair).
//
// Every registered kind of the three fix families (Repairs-lane fixers
// books.repairs.*, the manual maintenance jobs and the books.maintenance.*
// kinds) is either a member of exactly one group here or listed in NotFixers
// with a reason. internal/plugins/maintenance's TestFixGroups_EveryKindIsListed
// fails the build otherwise, so a new fix cannot be added without its author
// reading the group it belongs to first. Before adding a fixer, read that
// group's members: when one already covers the same rows, extend it instead.
//
// Design: docs/plans/2026-12-21-grouped-fix-operations.md.
package fixgroups

import "slices"

// GroupID names a group. The group's operation kind is KindPrefix+ID.
type GroupID string

// KindPrefix is the kind of a group's own operation up to its id: the group
// "authors" runs as "books.fix.authors".
const KindPrefix = "books.fix."

// The groups, in display order.
const (
	Authors    GroupID = "authors"
	Titles     GroupID = "titles"
	Series     GroupID = "series"
	Duplicates GroupID = "duplicates"
	Versions   GroupID = "versions"
	Files      GroupID = "files"
	Metadata   GroupID = "metadata"
	Indexes    GroupID = "indexes"
)

// Member is one operation of a group.
//
// A Check run of the group previews every member except a NeedsInput or Held
// one. A Fix run runs, in order, every member that is not FixOff, NeedsInput or
// Held, unless the person ticked it in the advanced view (a FixOff member can be
// ticked; NeedsInput and Held ones cannot).
type Member struct {
	// Kind is the registered kind the group starts.
	Kind string
	// CheckOnly marks a report: it finds problems and changes no book, so the
	// card labels it a report. It runs in the group's mode like any member.
	CheckOnly bool
	// FixOff, when not empty, keeps the member out of a default Fix run and is
	// the reason the advanced view shows: it merges or removes library data,
	// spends AI or network money, rewrites audio files, or is very slow. Bulk
	// trash, merge and purge stay the owner's call (project rule), so every
	// member that merges or removes books says so here.
	FixOff string
	// NeedsInput, when not empty, says what the member needs that a group run
	// cannot supply (an uploaded list, a path, a book id). The advanced view
	// shows it disabled with this text; a group run never starts it.
	NeedsInput string
	// Held, when not empty, says why the member must not run at all for now.
	Held string
}

// Group is one operation of the "Fix library" list.
type Group struct {
	ID GroupID
	// Title is the operation's name ("Fix authors and narrators").
	Title string
	// Summary is one plain sentence for the card.
	Summary string
	// Members run in this order.
	Members []Member
}

// Kind is the group's own operation kind.
func (g Group) Kind() string { return KindPrefix + string(g.ID) }

// Defaults are the kinds a default run of mode fix (true) or check (false)
// starts, in order.
func (g Group) Defaults(fix bool) []string {
	var out []string
	for _, m := range g.Members {
		if m.NeedsInput != "" || m.Held != "" {
			continue
		}
		if fix && m.FixOff != "" {
			continue
		}
		out = append(out, m.Kind)
	}
	return out
}

// Member returns the member running kind, if the group has it.
func (g Group) Member(kind string) (Member, bool) {
	for _, m := range g.Members {
		if m.Kind == kind {
			return m, true
		}
	}
	return Member{}, false
}

func on(kind string) Member         { return Member{Kind: kind} }
func check(kind string) Member      { return Member{Kind: kind, CheckOnly: true} }
func off(kind, why string) Member   { return Member{Kind: kind, FixOff: why} }
func input(kind, why string) Member { return Member{Kind: kind, NeedsInput: why} }

// rp is a Repairs-lane fixer's kind (internal/repairs KindPrefix + its id).
func rp(fixerID string) string { return "books.repairs." + fixerID }

// mt is a books.maintenance kind.
func mt(id string) string { return "books.maintenance." + id }

// Reasons shared by several members.
const (
	whyMerges  = "Merges or removes books. Check first, then tick it to apply."
	whyAI      = "Uses the AI provider, which costs money."
	whyNetwork = "Fetches from metadata providers for every book."
	whyFiles   = "Rewrites audio files on disk."
	whySlow    = "Reads every audio file; takes hours."
)

var groups = []Group{
	{
		ID:      Authors,
		Title:   "Fix authors and narrators",
		Summary: "Cleans up author and narrator names and credits, and links each book to the right author.",
		Members: []Member{
			on(mt("author-conjunction-repair")),
			on(rp("maintenance.repair-junk-authors")),
			on(rp("maintenance.repair-combined-author-credits")),
			on(mt("author-strip-merge")),
			on(mt("tombstone-cleanup")),
			on(mt("author-id-repair")),
			on(rp("maintenance.resolve-author-conflicts")),
			on(mt("author-path-link")),
			on(mt("author-asin-backfill")),
			on(mt("credits-backfill")),
			on(mt("resolve-production-authors")),
			on(mt("fix-author-narrator-swap")),
			on(mt("fix-read-by-narrator")),
			on(mt("split-joined-narrators")),
			on(mt("refetch-missing-authors")),
			check(mt("author-split-scan")),
			check(mt("author-title-fragment-scan")),
			check(mt("author-whitespace-collision-report")),
			check(mt("unknown-author-audit")),
			check(mt("credit-census")),
			off(mt("ai-dedup-batch"), whyAI),
			off(mt("purge-empty-authors"), "Deletes author records that no book credits."),
			off(mt("purge-empty-narrators"), "Deletes narrator records that no book credits."),
			input(mt("author-duplicate-merge"), "Needs a confirmed list of author pairs to merge."),
		},
	},
	{
		ID:      Titles,
		Title:   "Fix titles",
		Summary: "Repairs titles that came from junk tags, chapter names or the wrong part of a folder name.",
		Members: []Member{
			on(rp("maintenance.repair-junk-titles")),
			on(rp("maintenance.reparse-folder-names")),
			on(rp("maintenance.repair-swapped-title-author")),
			on(mt("title-backfill")),
			on(mt("title-repair")),
			on(rp("maintenance.scan-title-revert")),
		},
	},
	{
		ID:      Series,
		Title:   "Fix series",
		Summary: "Merges duplicate series, removes empty or fake ones, and moves book numbers out of series names.",
		Members: []Member{
			on(mt("series-denumber")),
			on(rp("maintenance.author-named-series")),
			off(rp("maintenance.missing-series"), "Gives books a series read from their history, tags or folder. Check first, then tick it to apply."),
			on(rp("dedup.series-prune")),
			on(mt("series-phantom-repair")),
			on(mt("cleanup-series")),
		},
	},
	{
		ID:      Duplicates,
		Title:   "Fix duplicates and split books",
		Summary: "Finds duplicate copies and books split into pieces, and merges them once you tick them.",
		Members: []Member{
			check(mt("scan-duplicate-files")),
			check(mt("scan-metadata-hash-dups")),
			check(mt("scan-chapter-groups")),
			on(mt("dedupe-book-file-rows")),
			off(rp("fragment-consolidation"), whyMerges),
			off(rp("folder-books"), "Splits folder-sized books into several books. Check first, then tick it to apply."),
			off(rp("consolidation-leftovers"), whyMerges),
			off(rp("duplicate-copies"), whyMerges),
			off(rp("maintenance.merge-cleanup"), "Undoes merges it thinks were mistaken. Check first, then tick it to apply."),
			off(rp("maintenance.partial-download-copies"), whyMerges),
			off(mt("merge-same-path-dupes"), whyMerges),
			off(mt("fs-regroup-xml"), whyMerges),
			off(mt("dedup-books"), whyMerges),
			off(mt("purge-unknown-author-duplicates"), whyMerges),
			off(mt("dedup-exact-triage"), "Changes the review state of every exact-match candidate at once."),
			off(mt("regroup-shattered-ai"), "Replaces the waiting folder group review cards; it changes no books."),
			input(mt("merge-chapter-groups"), "Applied from the Chapter Consolidation card, which shows each group first."),
		},
	},
	{
		ID:      Versions,
		Title:   "Fix versions",
		Summary: "Picks the main copy of each book and keeps its versions linked and dated correctly.",
		Members: []Member{
			on(rp("version-group-primary-repair")),
			on(mt("version-group-primary-repair")),
			on(mt("fix-version-groups")),
			on(mt("normalize-primary-flags")),
			on(mt("repoint-version-primary")),
			on(rp("maintenance.relink-pre-fix-imports")),
			on(rp("maintenance.added-at-from-source")),
			on(rp("maintenance.stale-merge-marks")),
			on(rp("maintenance.hidden-copies")),
			off(rp("maintenance.link-copies"), "Hides every listed copy of a book but one. Check first, then tick it to apply."),
			check(mt("version-group-primary-report")),
			off(rp("retired-versions"), "Retires trashed books into the copy that survived. Check first, then tick it to apply."),
		},
	},
	{
		ID:      Files,
		Title:   "Fix files and paths",
		Summary: "Finds missing and moved files, relinks them, and repairs file records and permissions.",
		Members: []Member{
			on(rp("reconcile.missing-files")),
			on(rp("maintenance.book-folder-size")),
			on(rp("maintenance.book-path")),
			on(mt("missing-file-repoint")),
			on(mt("mark-missing-files")),
			on(mt("recover-missing-files")),
			on(mt("repoint-missing-to-folder-audio")),
			on(mt("repoint-unrecorded-renames")),
			on(mt("relink-unlinked-books")),
			on(mt("probe-directory-books")),
			on(mt("backfill-book-files")),
			on(mt("enrich-book-files")),
			on(mt("fix-file-modes")),
			on(mt("cleanup-empty-folders")),
			check(mt("missing-file-audit")),
			check(mt("missing-file-repair")),
			check(mt("orphan-book-files-cleanup")),
			check(mt("orphan-book-files-repoint-plan")),
			check(mt("file-integrity-check")),
			check(mt("filepath-collision-report")),
			check(mt("book-shape-report")),
			off(rp("maintenance.late-files"), "Copies files into library copies that miss some, which may have been left out on purpose. Check first, then tick it to apply."),
			off(rp("maintenance.wrong-file-hashes"), "Reads every suspect file to check its checksum. Check first, then tick it to apply."),
			off(mt("cleanup-organize-mess"), "Moves files that organize left in the wrong place."),
			off(mt("malformed-m4b-remux"), whyFiles),
			off(mt("malformed-m4b-transcode"), whyFiles+" Very slow."),
			input(mt("build-folder-book-files"), "Needs the book to build file records for."),
			input(mt("move-book-file-rows"), "Needs the file records and the book to move them to."),
			input(mt("repoint-book-file-rows"), "Needs the file to point the records at."),
			input(mt("rewrite-path-prefix"), "Needs the old and new folder paths."),
		},
	},
	{
		ID:      Metadata,
		Title:   "Fix metadata and tags",
		Summary: "Fills gaps in metadata, tags, durations, chapters and covers, and fixes book review states.",
		Members: []Member{
			on(rp("maintenance.auto-filled-status")),
			on(rp("maintenance.refetch-lost-candidates")),
			on(rp("maintenance.tag-franchise")),
			on(rp("maintenance.version-twin-metadata")),
			off(rp("maintenance.outdated-file-names"), "Queues every listed book for a rewrite of its audio files' tags. Check first, then tick it to apply."),
			on(mt("tag-backfill")),
			on(mt("external-id-backfill")),
			on(mt("name-identifiers-backfill")),
			on(mt("duration-backfill")),
			on(mt("chapters-backfill")),
			on(mt("folder-cover-backfill")),
			on(mt("recompute-book-aggregates")),
			on(mt("backfill-metadata-source-hash")),
			on(mt("scan-composer-tags")),
			check(mt("scan-duration-mismatch")),
			off(mt("backfill-file-hashes"), whySlow),
			off(mt("chapters-provider"), "Fetches chapter lists from the network and transcribes narration to check them; slow."),
			off(mt("chapters-verify"), "Transcribes narration to check chapters; slow."),
			off(mt("cover-text-read"), whyAI),
			off(mt("metadata-refresh"), whyNetwork),
			off(mt("bulk-write-back"), whyFiles),
			off(mt("movement-atom-cleanup"), whyFiles),
			input(mt("revert-metadata-fetch"), "Needs the fetch to revert."),
		},
	},
	{
		ID:      Indexes,
		Title:   "Check indexes and records",
		Summary: "Verifies and rebuilds the lookup indexes and repairs stale bookkeeping records.",
		Members: []Member{
			on(mt("book-atpath-index-backfill")),
			on(mt("book-hash-index-repair")),
			on(mt("bookfile-acoustid-index-repair")),
			on(mt("review-status-index-repair")),
			on(mt("ident-index-rebuild")),
			on(mt("opchange-book-index-rebuild")),
			on(mt("activity-filter-index-backfill")),
			on(mt("repair-library-state")),
			on(rp("maintenance.import-library-state")),
			on(mt("repair-merged-user-state")),
			on(mt("repair-transcribe-status")),
			on(mt("backfill-sync-ids")),
			on(mt("backfill-merge-undo-pointers")),
			on(mt("clear-apply-rename-failures")),
			check(mt("book-atpath-index-verify")),
			check(mt("combine-journal-check")),
			check(mt("review-hold-payload-check")),
			off(mt("booksig-recovery-audit"), "Restores descriptions from snapshots; read its check first."),
		},
	},
}

// Why a registered kind is not a fix.
const (
	// Housekeeping: scheduled cleanup of the app's own data, not library repair.
	Housekeeping = "housekeeping"
	// Tool: an import, a migration, a pipeline or an action that needs input.
	Tool = "tool"
	// Child: a batch a parent operation starts; never started on its own.
	Child = "child batch"
)

// NotFixers are the registered kinds of the fix families that are not fixes,
// with the reason. They keep their own place (schedules, tools, their parent).
var NotFixers = map[string]string{
	mt("cleanup-activity-log"):         Housekeeping,
	mt("compact-activity-log"):         Housekeeping,
	mt("nightly-compact-activity-log"): Housekeeping,
	mt("recompact-activity-digests"):   Housekeeping,
	mt("prune-ai-journal"):             Housekeeping,
	mt("reports-prune"):                Housekeeping,
	mt("metadata-cache-reap"):          Housekeeping,
	mt("temp-file-cleanup"):            Housekeeping,
	mt("transcode-temp-cleanup"):       Housekeeping,
	mt("trash-cleanup"):                Housekeeping,
	mt("purge-deleted"):                Housekeeping,
	mt("cleanup-old-backups"):          Housekeeping,
	mt("aux-store-compact"):            Housekeeping,
	mt("sweep-pebble-metrics-ttl"):     Housekeeping,
	mt("prune-book-snapshots"):         Housekeeping,
	mt("retention-and-hygiene"):        Housekeeping,
	mt("library-optimize"):             Housekeeping,

	"books.itunes.clone-into-library":     Tool,
	mt("bulk-deluge-import"):              Tool,
	mt("user-merge"):                      Tool,
	mt("file-provenance-capture"):         Tool,
	mt("file-provenance-export"):          Tool,
	mt("booksig-sidecar-migrate"):         Tool,
	mt("author-books-legacy-retire"):      Tool,
	mt("authority-build"):                 Tool,
	mt("transcribe-book-intros"):          Tool,
	mt("transcribe-file-intros"):          Tool,
	mt("reparse-file-intros"):             Tool,
	mt("intro-migrate-single-file"):       Tool,
	mt("extract-wav-clips"):               Tool,
	mt("auto-match-transcribed"):          Tool,
	rp("maintenance.audible-read-status"): Tool,
	rp("master-list-import"):              Tool,
	rp("maintenance.owner-ratings"):       Tool, // one move of the ratings from before each person had their own
	mt("transcribe-file-intros.batch"):    Child,
	mt("intro-migrate-single-file.batch"): Child,
	mt("extract-wav-clips.batch"):         Child,
}

// Groups returns the groups in display order. The slice and the members are
// copies; the table cannot be changed through them.
func Groups() []Group {
	out := make([]Group, len(groups))
	for i, g := range groups {
		g.Members = slices.Clone(g.Members)
		out[i] = g
	}
	return out
}

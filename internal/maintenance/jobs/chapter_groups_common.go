// file: internal/maintenance/jobs/chapter_groups_common.go
// guid: c619d4b3-ba60-4e76-b0ea-a5ff309d39f7

package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

var chapterLog = logger.New("chapter-groups")

// Defaults the chapter jobs advertise in DefaultParams and apply when a key is
// omitted. They are what both jobs hardcoded before the params were honoured.
const (
	chapterDefaultMinFiles           = 2
	chapterDefaultMaxPerFileDuration = 600
)

// chapterGroupSelection is one reviewed group a real merge is asked to apply:
// exactly the members a dry-run preview returned, and that preview's
// fingerprint of them. A real merge merges ONLY these and never runs detection
// to decide what to merge (the sibling of dedup.BulkSplitBookMergeItem).
type chapterGroupSelection struct {
	PrimaryBookID string   `json:"primary_book_id"`
	BookIDs       []string `json:"book_ids"`
	Fingerprint   string   `json:"fingerprint"`
	// AllowLowConfidence is the operator's per-group acknowledgement that a
	// LOW-confidence group should merge anyway. Without it the merge refuses
	// a low group server-side (verifyChapterSelection).
	AllowLowConfidence bool `json:"allow_low_confidence,omitempty"`
}

// chapterGroupParams is the operator-facing parameter shape shared by
// scan-chapter-groups and merge-chapter-groups. dry_run is resolved by the
// dispatcher and arrives through Run's dryRun argument; it is decoded here only
// so the result can echo the effective params.
type chapterGroupParams struct {
	DryRun             bool   `json:"dry_run"`
	MinFiles           int    `json:"min_files"`
	MaxPerFileDuration int    `json:"max_per_file_duration"`
	PathPrefix         string `json:"path_prefix"`
	// Groups is the reviewed set a real merge applies. Required when
	// dry_run is false; ignored by a dry run and by the scan.
	Groups []chapterGroupSelection `json:"groups,omitempty"`
}

// decodeChapterGroupParams reads the run's own params. A blob that does not
// decode is an error, never a silent fall-back to defaults.
func decodeChapterGroupParams(ctx context.Context) (chapterGroupParams, error) {
	return parseChapterGroupParams(maintenance.RawParamsFromCtx(ctx))
}

func parseChapterGroupParams(raw json.RawMessage) (chapterGroupParams, error) {
	p := chapterGroupParams{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return p, fmt.Errorf("decode chapter-group params: %w", err)
		}
	}
	if p.MinFiles <= 0 {
		p.MinFiles = chapterDefaultMinFiles
	}
	if p.MaxPerFileDuration <= 0 {
		p.MaxPerFileDuration = chapterDefaultMaxPerFileDuration
	}
	return p, nil
}

// chapterMemberSnapshot is what a preview saw of one member; the group
// fingerprint is computed over these, and a real merge recomputes it.
type chapterMemberSnapshot struct {
	BookID    string `json:"book_id"`
	Title     string `json:"title"`
	FileCount int    `json:"file_count"`
	Duration  int    `json:"duration"`
	UpdatedAt string `json:"updated_at"`
	// Files is "id|path" for each of the member's files, sorted: a file
	// swapped, added or moved on disk after the preview changes the
	// fingerprint even when the count does not.
	Files []string `json:"files"`
}

// chapterGroupOutcome is one group as the Maintenance card renders it. The
// merge-only fields are empty on a scan.
type chapterGroupOutcome struct {
	PrimaryBookID string   `json:"primary_book_id"`
	BookIDs       []string `json:"book_ids"`
	SourceBookIDs []string `json:"source_book_ids"`
	CommonTitle   string   `json:"common_title"`
	TotalDuration float64  `json:"total_duration"`
	FileCount     int      `json:"file_count"`
	Directory     string   `json:"directory"`
	// Detection detail (scanner.ChapterGroup): each member's position in
	// BookIDs order, the missing positions, the "N of M" total, how many
	// durations are known, and why the detector grouped it.
	IndexLabels    []string `json:"index_labels,omitempty"`
	Gaps           []string `json:"gaps,omitempty"`
	DeclaredTotal  int      `json:"declared_total,omitempty"`
	DurationsKnown int      `json:"durations_known"`
	Confidence     string   `json:"confidence,omitempty"`
	Reasons        []string `json:"reasons,omitempty"`
	// Per-member review detail, parallel to BookIDs: title, file base
	// name, duration in seconds (0 = unknown).
	MemberTitles    []string                `json:"member_titles,omitempty"`
	MemberFiles     []string                `json:"member_files,omitempty"`
	MemberDurations []int                   `json:"member_durations,omitempty"`
	Members         []chapterMemberSnapshot `json:"members,omitempty"`
	// Fingerprint identifies exactly what the preview saw; a real merge of
	// this group must send it back and is refused if the members changed.
	Fingerprint string `json:"fingerprint,omitempty"`

	// Status is would_merge / would_skip / blocked (dry run) or merged /
	// partial / failed / drifted / blocked / selection_mismatch (real run).
	// Empty on a scan (or "blocked" for a detector-blocked group).
	Status string `json:"status,omitempty"`
	// Blockers name why the group is never merged: a detection blocker
	// (non-primary versions, iTunes library, duplicate or sparse positions,
	// disagreeing authors or totals), or user data or metadata on a source
	// that the merge cannot carry onto the primary.
	Blockers []string `json:"blockers,omitempty"`
	// MetadataFills names the fields (asin, narrator, series, author) the
	// merge copies from the sources onto the primary's EMPTY fields.
	MetadataFills []string `json:"metadata_fills,omitempty"`
	// PrimaryTitle is the primary's title before the merge.
	PrimaryTitle string `json:"primary_title,omitempty"`
	// TitleAction: "set" (a filename-derived title replaced by CommonTitle),
	// "kept" (curated title left alone), "kept_locked" (user field lock).
	TitleAction string `json:"title_action,omitempty"`
	BooksMerged int    `json:"books_merged,omitempty"`
	FilesMoved  int    `json:"files_moved,omitempty"`
	JournalID   string `json:"journal_id,omitempty"`
	// UndoOperationID is the operation the merge journaled its undo pointer
	// under: reverting it (POST /operations/:id/revert) undoes this group's
	// merge. It is the run's own id, or, for a run with none, the id the merge
	// minted for itself (merge.UndoOperationID).
	UndoOperationID string   `json:"undo_operation_id,omitempty"`
	Errors          []string `json:"errors,omitempty"`
}

// chapterGroupsResult is the structured payload both jobs persist on their
// operation (GET /operations/:id/result).
type chapterGroupsResult struct {
	Job                          string                `json:"job"`
	DryRun                       bool                  `json:"dry_run"`
	Params                       chapterGroupParams    `json:"params"`
	GroupsFound                  int                   `json:"groups_found"`
	TotalBooksAffected           int                   `json:"total_books_affected"`
	GroupsSkippedDuplicateCopies int                   `json:"groups_skipped_duplicate_copies"`
	GroupsSkippedNotSequence     int                   `json:"groups_skipped_not_sequence"`
	BooksSkippedNotSingleFile    int                   `json:"books_skipped_not_single_file"`
	BooksExcluded                int                   `json:"books_excluded"`
	BooksMerged                  int                   `json:"books_merged"`
	BooksSkipped                 int                   `json:"books_skipped"`
	GroupsFailed                 int                   `json:"groups_failed"`
	GroupsBlocked                int                   `json:"groups_blocked"`
	GroupsDrifted                int                   `json:"groups_drifted"`
	GroupsSelectionMismatch      int                   `json:"groups_selection_mismatch"`
	Groups                       []chapterGroupOutcome `json:"groups"`
}

// jobsBookManualOnly runs the whole-book owner-manual check
// (applygate.BookManualOnly) over books in order and returns what held the
// first held one ("" = none). A read failure is returned as an error: the
// caller must leave the books alone without counting them as owner-manual.
//
// files serves the books' book_file rows. A caller that already read them
// (merge-chapter-groups' chapterGroupState.files) passes
// applygate.ManualOnlyFilesByBook over those rows, so the check sees exactly
// the rows the group's fingerprint was built from and makes no second read;
// a caller that has not passes the store.
func jobsBookManualOnly(store maintenance.JobStore, files applygate.ManualOnlyFilesReader, books ...*database.Book) (string, error) {
	r := applygate.ManualOnlyReaders{Files: files, Series: store, Authors: store, Tags: store}
	for _, b := range books {
		if b == nil {
			continue
		}
		held, detail, err := applygate.BookManualOnly(r, b)
		if err != nil {
			return "", fmt.Errorf("book %s: %w", b.ID, err)
		}
		if held {
			return "book " + b.ID + ": " + detail, nil
		}
	}
	return "", nil
}

// chapterExcluder returns the detection Exclude hook: the owner's manual-only
// libraries (Doctor Who / Big Finish / Torchwood), never bulk-applied and so
// not even reported. It reads the path alone because detection walks the
// whole library with no store; it is a cheap pre-filter, NOT the decision.
// merge-chapter-groups runs the whole-book check (jobsBookManualOnly) on
// every member of a group before it previews or merges it, and
// repoint-version-primary on both sides of a pair.
func chapterExcluder() func(*database.BookCore) bool {
	return func(b *database.BookCore) bool { return applygate.IsOwnerManualOnly(b.FilePath, "") }
}

// chapterProtector returns the detection Protected hook: the active iTunes
// library. Its chapter splits are detected and REPORTED (blocked), but
// merge.GuardITunesProtected refuses any merge touching it, so they are never
// offered. An unreadable iTunes config is an error: protecting nothing would
// be the unsafe direction.
func chapterProtector() (func(*database.BookCore) string, error) {
	roots, err := merge.ITunesProtectedRoots(config.Snapshot().ITunes)
	if err != nil {
		return nil, fmt.Errorf("resolve iTunes library roots: %w", err)
	}
	return func(b *database.BookCore) string {
		p := filepath.Clean(b.FilePath)
		for _, r := range roots {
			if p == r || strings.HasPrefix(p, r+string(filepath.Separator)) {
				return "in the active iTunes library"
			}
		}
		return ""
	}, nil
}

// chapterDetectOptionsForRun builds the detector options with both hooks.
func chapterDetectOptionsForRun(p chapterGroupParams) (scanner.ChapterDetectOptions, error) {
	protect, err := chapterProtector()
	if err != nil {
		return scanner.ChapterDetectOptions{}, err
	}
	return scanner.ChapterDetectOptions{
		MinFiles:           p.MinFiles,
		MaxPerFileDuration: p.MaxPerFileDuration,
		PathPrefix:         p.PathPrefix,
		Exclude:            chapterExcluder(),
		Protected:          protect,
	}, nil
}

// detectChapterGroupsForRun loads every book and runs the detector with the
// run's params and exclusions. Used by the scan and the dry-run preview only:
// a real merge never detects to decide what to merge.
func detectChapterGroupsForRun(ctx context.Context, store maintenance.JobStore, p chapterGroupParams) (scanner.ChapterDetection, error) {
	det, _, err := detectChapterGroupsForRunWithBooks(ctx, store, p)
	return det, err
}

// detectChapterGroupsForRunWithBooks is detectChapterGroupsForRun plus the very
// rows detection ran on. A caller that has to reason about books detection did
// NOT group (repoint-version-primary reads each member's version-group twin,
// which is a lone single-chapter record below MinFiles and so never in a
// detected group) must use this: loading the library a second time would give
// it a DIFFERENT snapshot, and a decision made by joining two snapshots can
// describe a pair that never existed at one instant.
func detectChapterGroupsForRunWithBooks(ctx context.Context, store maintenance.JobStore, p chapterGroupParams) (scanner.ChapterDetection, []database.BookCore, error) {
	opts, err := chapterDetectOptionsForRun(p)
	if err != nil {
		return scanner.ChapterDetection{}, nil, err
	}
	books, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return scanner.ChapterDetection{}, nil, err
	}
	if err := ctx.Err(); err != nil {
		return scanner.ChapterDetection{}, nil, err
	}
	return scanner.DetectChapterGroupsWithOptions(books, opts), books, nil
}

// newChapterGroupOutcome is a detected group as the card renders it. A group
// the detector blocked carries Status "blocked" and its Blockers, and no
// fingerprint, so it can never be sent back for a merge.
func newChapterGroupOutcome(g scanner.ChapterGroup) chapterGroupOutcome {
	out := chapterGroupOutcome{
		PrimaryBookID:   g.PrimaryBookID,
		BookIDs:         g.BookIDs,
		SourceBookIDs:   append([]string(nil), g.BookIDs[1:]...),
		CommonTitle:     g.CommonTitle,
		TotalDuration:   g.TotalDuration,
		FileCount:       g.FileCount,
		Directory:       g.Directory,
		IndexLabels:     g.IndexLabels,
		Gaps:            g.Gaps,
		DeclaredTotal:   g.DeclaredTotal,
		DurationsKnown:  g.DurationsKnown,
		Confidence:      g.Confidence,
		Reasons:         g.Reasons,
		MemberTitles:    g.MemberTitles,
		MemberFiles:     g.MemberFiles,
		MemberDurations: g.MemberDurations,
	}
	if len(g.Blockers) > 0 {
		out.Status = "blocked"
		out.Blockers = g.Blockers
	}
	return out
}

// applyDetectionCounts copies the detector's counters onto a result.
func (r *chapterGroupsResult) applyDetectionCounts(det scanner.ChapterDetection) {
	r.GroupsFound = len(det.Groups)
	r.GroupsBlocked = len(det.Blocked)
	r.GroupsSkippedDuplicateCopies = det.SkippedDuplicateCopies
	r.GroupsSkippedNotSequence = det.SkippedNotSequence
	r.BooksSkippedNotSingleFile = det.SkippedNotSingleFile
	r.BooksExcluded = det.SkippedExcluded
}

// chapterGroupState is a fresh read of one group's members.
type chapterGroupState struct {
	books   []*database.Book               // in BookIDs order
	files   map[string][]database.BookFile // by book id
	members []chapterMemberSnapshot
}

// readChapterGroup reads every member and its files. Any read failure fails
// the group: an audit record or fingerprint built on a partial read would
// describe a merge that is not the one about to happen.
func readChapterGroup(store maintenance.JobStore, bookIDs []string) (*chapterGroupState, error) {
	st := &chapterGroupState{files: make(map[string][]database.BookFile, len(bookIDs))}
	for _, id := range bookIDs {
		b, err := store.GetBookByID(id)
		if err != nil || b == nil {
			return nil, fmt.Errorf("member %s not readable: %v", id, err)
		}
		files, err := store.GetBookFiles(id)
		if err != nil {
			return nil, fmt.Errorf("files of %s not readable: %w", id, err)
		}
		st.books = append(st.books, b)
		st.files[id] = files
		m := chapterMemberSnapshot{BookID: id, Title: b.Title, FileCount: len(files)}
		if b.Duration != nil {
			m.Duration = *b.Duration
		}
		if b.UpdatedAt != nil {
			m.UpdatedAt = b.UpdatedAt.UTC().Format(time.RFC3339Nano)
		}
		for _, f := range files {
			m.Files = append(m.Files, f.ID+"|"+f.FilePath)
		}
		sort.Strings(m.Files)
		st.members = append(st.members, m)
	}
	return st, nil
}

// chapterFingerprint hashes the member snapshots in order.
func chapterFingerprint(members []chapterMemberSnapshot) string {
	h := sha256.New()
	for _, m := range members {
		parts := []string{m.BookID, m.Title, strconv.Itoa(m.FileCount), strconv.Itoa(m.Duration), m.UpdatedAt}
		for _, part := range append(parts, m.Files...) {
			h.Write([]byte(part))
			h.Write([]byte{0x1f})
		}
		h.Write([]byte{0x1e})
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// chapterFileOrder is the merged book's play order: members in chapter order,
// each member's files by (disc, track, path).
func chapterFileOrder(st *chapterGroupState) []string {
	var out []string
	for _, b := range st.books {
		files := append([]database.BookFile(nil), st.files[b.ID]...)
		sort.SliceStable(files, func(i, j int) bool {
			if files[i].DiscNumber != files[j].DiscNumber {
				return files[i].DiscNumber < files[j].DiscNumber
			}
			if files[i].TrackNumber != files[j].TrackNumber {
				return files[i].TrackNumber < files[j].TrackNumber
			}
			return util.NaturalLess(files[i].FilePath, files[j].FilePath)
		})
		for _, f := range files {
			out = append(out, f.ID)
		}
	}
	return out
}

// chapterMergeAudit is the per-group audit record a real merge writes as an
// OperationResult row (GET /operations/:id/results), keyed by the primary. The
// undo itself is the combine journal JournalID names (merge.Service.UndoCombine);
// this row is what lets an operator review a merge without reading the journal.
type chapterMergeAudit struct {
	PrimaryBookID      string              `json:"primary_book_id"`
	PrimaryTitleBefore string              `json:"primary_title_before"`
	NewTitle           string              `json:"new_title,omitempty"`
	TitleAction        string              `json:"title_action"`
	SourceBookIDs      []string            `json:"source_book_ids"`
	SourceTitles       map[string]string   `json:"source_titles"`
	MovedFileIDs       map[string][]string `json:"moved_file_ids"`
	FileOrder          []string            `json:"file_order"`
	Fingerprint        string              `json:"fingerprint"`
	BooksMerged        int                 `json:"books_merged"`
	FilesMoved         int                 `json:"files_moved"`
	JournalID          string              `json:"journal_id,omitempty"`
	Errors             []string            `json:"errors,omitempty"`
}

// chapterFileCountBlockers refuses a group with a member that is not a
// single-file record: the detector reads that off FilePath, and this checks
// it against the real book_file rows (a book an earlier merge already made
// multi-file keeps an audio-file FilePath).
func chapterFileCountBlockers(st *chapterGroupState) []string {
	var out []string
	for _, b := range st.books {
		if n := len(st.files[b.ID]); n != 1 {
			out = append(out, fmt.Sprintf("%s: has %d files, not one (not a single-file chapter record)", b.ID, n))
		}
	}
	return out
}

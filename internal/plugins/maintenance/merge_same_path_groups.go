// file: internal/plugins/maintenance/merge_same_path_groups.go
// guid: 7da4cff3-cb74-4b3f-a31f-c4786508cc20

// The approved-list mode of maintenance.merge-same-path-dupes.
//
// The op's own search groups books by book.file_path and only sees single-file
// books. A 2026-12-22 census found the common shape is wider: multi-file books
// whose file records name the same files, each under its own book path. Which
// entry is the better one was decided outside the op, per group, so the op takes
// the decision as a list ({"groups":[{"keep_id":..,"retire_ids":[..]}]}) and
// decides only whether retiring those entries can lose audio.
//
// A group passes when, read from the store and the disk now:
//
//   - every book in it is live, and none is marked merged into another book
//     that is not the one kept;
//   - each retired book names at least one file, there on disk, that the kept
//     book names too: a shared path is the proof the two are one book, never
//     title, author or length;
//   - every file on disk that a retired book names is one the kept book also
//     names, in a row not marked missing. A matching hash under another path is
//     not enough: that would retire the only entry for a second copy;
//   - a retired book whose own path is a file on disk that is not among its
//     records holds the group, unless the kept book names that file;
//   - no other book loses its main-version mark. The merge joins the version
//     groups of all its books and leaves only the kept one main, and
//     Audiobookshelf lists only main versions, so an unlisted book that is main
//     in one of those groups would disappear there.
//
// The stored hashes are not compared, unlike the single-file search: one path is
// one file, and rows that disagree about it are stale records of the same audio.
// A path that cannot be read, other than "not there", holds the group.
//
// Before the merge, the kept book's empty details (cover, description, ASIN,
// ...: versionprimary's carry-over) are filled from the retired ones. A value it
// has, and a field a person locked, never change. An author or series only a
// retired book has is reported, not copied.
//
// The merge itself is the op's: losers go to the trash with their file records,
// nothing on disk changes, and the run is undone from the Operations page.

package maintenance

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"syscall"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

// mergeSamePathGroup is one approved group.
type mergeSamePathGroup struct {
	KeepID    string   `json:"keep_id"`
	RetireIDs []string `json:"retire_ids"`
}

// validateApprovedGroups refuses a malformed list whole. A book named twice has
// no single answer to "keep or retire", and two groups sharing one could not be
// checked apart.
func validateApprovedGroups(groups []mergeSamePathGroup) error {
	seen := map[string]int{}
	for i, g := range groups {
		if g.KeepID == "" || len(g.RetireIDs) == 0 {
			return fmt.Errorf("groups[%d] needs a keep_id and at least one retire_ids entry", i)
		}
		for _, id := range append([]string{g.KeepID}, g.RetireIDs...) {
			if id == "" {
				return fmt.Errorf("groups[%d] has an empty book id", i)
			}
			if first, dup := seen[id]; dup {
				return fmt.Errorf("book %s is named twice (groups[%d] and groups[%d])", id, first, i)
			}
			seen[id] = i
		}
	}
	return nil
}

// approvedVerdict is one group's answer: bucket is "mergeable", "held",
// "refused-itunes" or "read-error".
type approvedVerdict struct {
	bucket    string
	reason    string
	shared    string // the first file on disk both sides name
	keptLacks []string
}

// planApprovedGroups checks each listed group on the bounded pool. It only reads.
func planApprovedGroups(ctx context.Context, store mergeSamePathStore, params mergeSamePathParams, env mergeSamePathDupesEnv) (mergeSamePathPlan, []plannedMerge, error) {
	plan := mergeSamePathPlan{Apply: env.Live, approved: true}
	if params.PathPrefix != "" {
		return plan, nil, errors.New("merge-same-path-dupes: groups and pathPrefix cannot be used together")
	}
	if err := validateApprovedGroups(params.Groups); err != nil {
		return plan, nil, fmt.Errorf("merge-same-path-dupes: %w", err)
	}
	groups := params.Groups
	verdicts := make([]approvedVerdict, len(groups))
	prog := t6g5NewProgress(env.t6g5Base, len(groups))
	prog.Start(fmt.Sprintf("Checking %d approved group(s)…", len(groups)))
	err := env.Items(ctx, len(groups), t6g5ItemsOpts{
		Pool:      missingFileStatPool(),
		Collect:   true,
		PureLabel: func(i, t int) string { return fmt.Sprintf("Checked %d/%d groups", i+1, t) },
	}, func(_ context.Context, i int) error {
		// Each worker writes only its own slot.
		verdicts[i] = checkApprovedGroup(store, groups[i])
		return nil
	})
	if err != nil {
		return plan, nil, fmt.Errorf("check approved groups: %w", err)
	}

	var mergeable []plannedMerge
	for i, g := range groups {
		v := verdicts[i]
		plan.SharedPaths++
		plan.RecordsInShared += 1 + len(g.RetireIDs)
		plan.BooksScanned += 1 + len(g.RetireIDs)
		if v.bucket == "mergeable" {
			plan.Mergeable++
			if len(v.keptLacks) > 0 {
				plan.KeptLacks++
			}
			mergeable = append(mergeable, plannedMerge{
				path: v.shared, primaryID: g.KeepID, loserIDs: g.RetireIDs, reason: v.reason, keptLacks: v.keptLacks,
				recheck: func([]string) string {
					if again := checkApprovedGroup(store, g); again.bucket != "mergeable" {
						return again.reason
					}
					return ""
				},
				carry: func() error { return carryApprovedDetails(store, env.Writer, g) },
			})
			continue
		}
		switch v.bucket {
		case "refused-itunes":
			plan.RefusedITunes++
		case "read-error":
			plan.ReadError++
		default:
			plan.Held++
		}
		plan.record(mergeGroupDecision{Path: v.shared, Bucket: v.bucket, PrimaryID: g.KeepID, LoserIDs: g.RetireIDs, Reason: v.reason})
	}
	return plan, mergeable, nil
}

// checkApprovedGroup reads one group's books, file records and files, and says
// whether retiring all but the kept one can lose audio.
func checkApprovedGroup(store mergeSamePathStore, g mergeSamePathGroup) approvedVerdict {
	held := func(format string, a ...any) approvedVerdict {
		return approvedVerdict{bucket: "held", reason: fmt.Sprintf(format, a...)}
	}
	ids := append([]string{g.KeepID}, g.RetireIDs...)
	books := make([]*database.Book, 0, len(ids))
	rows := make(map[string][]database.BookFile, len(ids))
	for _, id := range ids {
		b, err := store.GetBookByID(id)
		if err != nil {
			return approvedVerdict{bucket: "read-error", reason: "could not read book " + id + ": " + err.Error()}
		}
		switch {
		case b == nil:
			return held("book %s does not exist", id)
		case b.IsSoftDeleted():
			return held("book %s is in the trash", id)
		case b.MergedIntoBookID != nil && *b.MergedIntoBookID != "" && (id == g.KeepID || *b.MergedIntoBookID != g.KeepID):
			return held("book %s is marked merged into %s", id, *b.MergedIntoBookID)
		}
		files, err := store.GetBookFiles(id)
		if err != nil {
			return approvedVerdict{bucket: "read-error", reason: "could not read book_files for " + id + ": " + err.Error()}
		}
		if database.AnyProvisional(files) {
			return held("book %s has files that have not been scanned yet", id)
		}
		books, rows[id] = append(books, b), files
	}
	if err := merge.GuardITunesProtectedLoaded(books, rows); err != nil {
		if errors.Is(err, merge.ErrITunesProtected) {
			return approvedVerdict{bucket: "refused-itunes", reason: err.Error()}
		}
		return approvedVerdict{bucket: "read-error", reason: err.Error()}
	}

	hidden, err := versionsLosingMain(store, books)
	if err != nil {
		return approvedVerdict{bucket: "read-error", reason: err.Error()}
	}
	if len(hidden) > 0 {
		return held("the merge would take the main-version mark from %s, which is not in the list", strings.Join(hidden, ", "))
	}

	keep := books[0]
	keepRows := map[string]bool{} // path -> some row for it is not marked missing
	for _, f := range rows[keep.ID] {
		keepRows[f.FilePath] = keepRows[f.FilePath] || !f.Missing
	}
	out := approvedVerdict{bucket: "mergeable"}
	retired := 0
	for _, b := range books[1:] {
		shared := 0
		for _, f := range rows[b.ID] {
			there, err := regularFile(f.FilePath)
			if err != nil {
				return held("could not tell whether a file of %s is there: %v", b.ID, err)
			}
			if !there {
				continue // nothing to lose; the row stays on the trashed book
			}
			present, named := keepRows[f.FilePath]
			switch {
			case !named:
				return held("book %s also has %s, which the kept book %s does not", b.ID, f.FilePath, keep.ID)
			case !present:
				return held("%s is there, but the kept book %s marks it missing", f.FilePath, keep.ID)
			}
			if out.shared == "" {
				out.shared = f.FilePath
			}
			shared++
		}
		if shared == 0 {
			return held("book %s shares no file on disk with the kept book %s", b.ID, keep.ID)
		}
		// Its own path may lead to audio no record of it names. (A folder is only
		// where the files checked above live.)
		if fi, err := os.Stat(b.FilePath); err == nil && fi.Mode().IsRegular() && b.FilePath != keep.FilePath {
			if present, named := keepRows[b.FilePath]; !named || !present {
				return held("book %s has audio at its own path %s, which the kept book %s does not name", b.ID, b.FilePath, keep.ID)
			}
		} else if err != nil && !notThere(err) && b.FilePath != "" {
			return held("could not tell whether the audio of %s is there: %v", b.ID, err)
		}
		retired++
		cp := versionprimary.PlanCarryOver(keep, b)
		for _, f := range cp.Fills {
			out.keptLacks = append(out.keptLacks, f.Field)
		}
		if keep.AuthorID == nil && b.AuthorID != nil {
			out.keptLacks = append(out.keptLacks, "author")
		}
		if keep.SeriesID == nil && b.SeriesID != nil {
			out.keptLacks = append(out.keptLacks, "series")
		}
	}
	slices.Sort(out.keptLacks)
	out.keptLacks = slices.Compact(out.keptLacks)
	out.reason = fmt.Sprintf("the kept book names every file on disk of the %d retired", retired)
	return out
}

// samePathHistorySource names the op on the history rows of a filled detail.
const samePathHistorySource = "merge-same-path-dupes"

// carryApprovedDetails fills the kept book's empty details from the books about
// to be retired, the best described first, with a history row per field.
func carryApprovedDetails(store mergeSamePathStore, writer mergeSamePathMerger, g mergeSamePathGroup) error {
	keep, err := store.GetBookByID(g.KeepID)
	if err != nil || keep == nil {
		return fmt.Errorf("copy details: read kept book %s: found=%v: %w", g.KeepID, keep != nil, err)
	}
	var donors []*database.Book
	needed := false
	for _, id := range g.RetireIDs {
		b, err := store.GetBookByID(id)
		if err != nil || b == nil {
			return fmt.Errorf("copy details: read %s: found=%v: %w", id, b != nil, err)
		}
		donors = append(donors, b)
		needed = needed || len(versionprimary.PlanCarryOver(keep, b).Fills) > 0
	}
	if !needed {
		return nil
	}
	locks, ok := database.AsCapability[database.MetadataFieldStateReader](store)
	if !ok {
		return errors.New("copy details: the store cannot read which fields are locked")
	}
	slices.SortStableFunc(donors, func(a, b *database.Book) int {
		return versionprimary.MetadataScore(b) - versionprimary.MetadataScore(a)
	})
	w := repairs.NewWriter(writer, writer, samePathHistorySource, "bulk_update", samePathHistorySource+"-")
	if _, err := w.Modify(g.KeepID, func(row *database.Book) error {
		_, lerr := database.ApplyRespectingLocks(locks, row, func(b *database.Book) {
			for _, d := range donors {
				versionprimary.ApplyCarryOver(b, d)
			}
		})
		return lerr
	}); err != nil {
		return fmt.Errorf("copy details to %s: %w", g.KeepID, err)
	}
	return nil
}

// recordMetadataChange writes one history row through a store that can.
func recordMetadataChange(store OpsStore, rec *database.MetadataChangeRecord) error {
	h, ok := database.AsCapability[repairs.HistoryRecorder](store)
	if !ok {
		return errors.New("the store cannot record metadata history")
	}
	return h.RecordMetadataChange(rec)
}

// versionsLosingMain are the live books outside the group that are main versions
// in a version group one of its books belongs to.
func versionsLosingMain(store mergeSamePathStore, books []*database.Book) ([]string, error) {
	listed, groups := map[string]bool{}, map[string]bool{}
	for _, b := range books {
		listed[b.ID] = true
		if b.VersionGroupID != nil && *b.VersionGroupID != "" {
			groups[*b.VersionGroupID] = true
		}
	}
	var out []string
	for _, gid := range slices.Sorted(maps.Keys(groups)) {
		members, err := store.GetBooksByVersionGroup(gid)
		if err != nil {
			return nil, fmt.Errorf("could not read version group %s: %w", gid, err)
		}
		for i := range members {
			m := &members[i]
			// An unset mark counts as main, as it does everywhere the list is read.
			if !listed[m.ID] && !m.IsSoftDeleted() && (m.IsPrimaryVersion == nil || *m.IsPrimaryVersion) {
				out = append(out, m.ID)
			}
		}
	}
	return out, nil
}

// regularFile reports whether path is a file on disk. Only "not there" is a no;
// any other failure is an error, because it is not proof the file is gone. A
// folder is an error too: a record naming one says nothing about which audio it
// means.
func regularFile(path string) (bool, error) {
	if path == "" {
		return false, nil
	}
	fi, err := os.Stat(path)
	switch {
	case notThere(err):
		return false, nil
	case err != nil:
		return false, err
	case !fi.Mode().IsRegular():
		return false, fmt.Errorf("%s is not a file", path)
	}
	return true, nil
}

func notThere(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

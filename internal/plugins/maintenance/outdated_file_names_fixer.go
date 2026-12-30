// file: internal/plugins/maintenance/outdated_file_names_fixer.go
// guid: 1381fa7f-af11-4abb-ae9a-3967cf196758

package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/policy"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// outdatedNamesFixerID is the Repairs-lane id of the outdated file names fixer.
const outdatedNamesFixerID = "maintenance.outdated-file-names"

// Classes of an outdated file names row.
const (
	// onClassRenamed: the app wrote this book's files before, and the library's
	// name has changed since.
	onClassRenamed = "renamed_since_written"
	// onClassNeverWritten: the app never wrote this book's files; they hold what
	// they came with.
	onClassNeverWritten = "never_written"
)

// Skip kinds of an outdated file names row.
const (
	onSkipGone    = "gone"
	onSkipCurrent = "up_to_date"
	onSkipHeld    = "held_no_writeback"
	onSkipOutside = "outside_library"
	onSkipError   = "error"
)

// outdatedNamesFixer lists the books whose audio files hold another author,
// narrator or series than the library, and marks the chosen ones for the
// background tag writer.
//
// Since 2026-12-29 a rename or a merge marks its books itself
// (store.markRenamedForTags and the merge packages). The ones made before left
// the old name in the files, and nothing else looks for them.
//
// The plan reads one audio file per book. A book already waiting for the writer
// is not a row. Apply writes no file: it sets the book's mark, and the writer
// (library.write-back-pending) does the rest under its own rules.
type outdatedNamesFixer struct{ p *Plugin }

func newOutdatedNamesFixer(p *Plugin) *outdatedNamesFixer { return &outdatedNamesFixer{p: p} }

var _ repairs.Fixer = (*outdatedNamesFixer)(nil)

func (f *outdatedNamesFixer) ID() string    { return outdatedNamesFixerID }
func (f *outdatedNamesFixer) Title() string { return "Fix files that hold an old author or series" }
func (f *outdatedNamesFixer) Description() string {
	return "Books whose audio files hold another author, narrator or series than the library, for example because " +
		"the author was renamed or merged before renames reached the files. The trial reads one file of each book and " +
		"changes nothing. Apply queues the chosen books for \"Write pending metadata\", which then writes all of a " +
		"book's changed details into its files. renamed_since_written books were written by the app before; " +
		"never_written books still hold the tags they came with, so read a sample first. Books tagged " +
		policy.TagNoWriteback + " and files outside the library folder are listed but never queued."
}

// Meta implements repairs.Fixer.
func (f *outdatedNamesFixer) Meta() repairs.Meta {
	return repairs.Meta{
		Group:   repairs.GroupMetadata,
		Rank:    5,
		Summary: "Finds files that still hold an old author, narrator or series name.",
	}
}

// Writes implements repairs.Fixer: only the books' marks, through Modify.
func (f *outdatedNamesFixer) Writes() []bookres.Resource { return nil }

// onWaiting reports a book the background writer already has to write.
func onWaiting(b *database.BookCore) bool {
	return b.MetadataUpdatedAt != nil && (b.LastWrittenAt == nil || b.LastWrittenAt.Before(*b.MetadataUpdatedAt))
}

// Plan lists every live book whose first present file holds another name. It
// writes nothing.
func (f *outdatedNamesFixer) Plan(ctx context.Context, _ json.RawMessage, rep repairs.Reporter) ([]repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	store := st.OpsStore()
	if store == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	all, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return nil, fmt.Errorf("GetAllBooksCore: %w", err)
	}
	books := slices.DeleteFunc(all, func(b database.BookCore) bool { return b.IsRetired() || onWaiting(&b) })
	rows := make([]*repairs.Row, len(books))
	var done atomic.Int64
	// Each worker reads one book and writes only rows[i].
	runErr := taskkit.RunItems(ctx, rep, indexesOf(len(books)), func(_ context.Context, i int) error {
		defer done.Add(1)
		row, err := f.look(st, books[i].ID, books[i].Title)
		if err != nil {
			row = onSkipped(books[i].ID, books[i].Title, onSkipError, err.Error())
		}
		if row.Skipped != onSkipCurrent && row.Skipped != onSkipGone {
			rows[i] = &row
		}
		return nil
	}, taskkit.ItemsOptions{
		Concurrency: titleRepairWorkers(),
		ErrMode:     taskkit.ErrModeCollect,
		// Label runs inside the workers: it reads only the atomic.
		Label: func(_, total int) string { return fmt.Sprintf("Reading file tags %d/%d", done.Load(), total) },
	})
	if runErr != nil {
		return nil, runErr
	}
	var out []repairs.Row
	for _, r := range rows {
		if r != nil {
			out = append(out, *r)
		}
	}
	return out, nil
}

// Replan reads the book and its file again.
func (f *outdatedNamesFixer) Replan(ctx context.Context, _ json.RawMessage, planned repairs.Row, _ repairs.Reporter) (repairs.Row, error) {
	st := f.p.fixerStores(ctx)
	if st.OpsStore() == nil {
		return repairs.Row{}, fmt.Errorf("database not initialized")
	}
	return f.look(st, planned.RowID, planned.Title)
}

func onSkipped(id, title, kind, why string) repairs.Row {
	r := repairs.Row{RowID: id, BookIDs: []string{id}, Title: title, Skipped: kind, SkipReason: why, Reason: why, Risk: repairs.RiskReview}
	r.Fingerprint = onFingerprint(kind, why)
	return r
}

func onFingerprint(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])[:32]
}

// onFields are the compared tags and what the lane calls them.
var onFields = []struct{ tag, label string }{{"artist", "author"}, {"narrator", "narrator"}, {"series", "series"}}

// look decides one book's row.
func (f *outdatedNamesFixer) look(st FixerStores, id, title string) (repairs.Row, error) {
	store := st.OpsStore()
	b, err := store.GetBookByID(id)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read book %s: %w", id, err)
	}
	if b == nil || b.IsRetired() {
		return onSkipped(id, title, onSkipGone, "the book was removed, moved to the trash or merged into another book"), nil
	}
	if core := b.Core(); onWaiting(&core) {
		return onSkipped(id, b.Title, onSkipCurrent, "the book is already waiting to be written"), nil
	}
	files, err := store.GetBookFiles(id)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read the files of book %s: %w", id, err)
	}
	present := 0
	for i := range files {
		if !files[i].Missing && files[i].FilePath != "" {
			present++
		}
	}
	if present == 0 {
		return onSkipped(id, b.Title, onSkipCurrent, "the book has no audio file"), nil
	}
	// The files a write-back reaches. A book with one recorded file can have a
	// second copy at its own path (metafetch.FilesToWrite), and either can be the
	// one holding the old name. Of a book in several parts one is enough.
	owners, ok := database.AsCapability[database.BookFilePathLookup](store)
	if !ok {
		return repairs.Row{}, fmt.Errorf("the store has no book_file path lookup")
	}
	paths, err := metafetch.FilesToWrite(owners, b, files)
	if err != nil {
		return repairs.Row{}, err
	}
	if present > 1 {
		paths = []string{slices.Min(paths)}
	}

	names := map[string]string{}
	names["artist"], names["narrator"] = metafetch.PeopleTags(store, b)
	if b.SeriesID != nil {
		s, err := store.GetSeriesByID(*b.SeriesID)
		if err != nil {
			return repairs.Row{}, fmt.Errorf("read series %d: %w", *b.SeriesID, err)
		}
		if s != nil {
			names["series"] = s.Name
		}
	}
	var path string
	var held map[string]string
	for _, path = range paths {
		if held, err = metafetch.OutdatedNames(path, names); err != nil {
			return repairs.Row{}, err
		}
		if len(held) > 0 {
			break
		}
	}
	if len(held) == 0 {
		return onSkipped(id, b.Title, onSkipCurrent, "the file holds the library's names"), nil
	}

	r := repairs.Row{RowID: id, BookIDs: []string{id}, Title: b.Title, Author: names["artist"],
		Current: map[string]string{}, Proposed: map[string]string{}, Class: onClassNeverWritten, Risk: repairs.RiskReview,
		Evidence: []string{"file read: " + path}}
	written := ""
	if b.LastWrittenAt != nil {
		r.Class, r.Risk = onClassRenamed, repairs.RiskLow
		written = b.LastWrittenAt.UTC().Format(time.RFC3339Nano)
	}
	var differ []string
	for _, fd := range onFields {
		if old, ok := held[fd.tag]; ok {
			r.Current[fd.label], r.Proposed[fd.label] = old, names[fd.tag]
			differ = append(differ, fd.label)
		}
	}
	r.Reason = "the audio file holds another " + strings.Join(differ, ", ") + " than the library"
	tags, err := st.BookTagReader().GetBookTagsDetailed(id)
	if err != nil {
		return repairs.Row{}, fmt.Errorf("read the tags of book %s: %w", id, err)
	}
	switch {
	case slices.ContainsFunc(tags, func(t database.BookTag) bool { return t.Tag == policy.TagNoWriteback }):
		r.Skipped, r.SkipReason = onSkipHeld, "the book is tagged "+policy.TagNoWriteback
	case !pathutil.IsUnderRoot(f.p.deps.RootDir(), path):
		// Writing such a book back would make a library copy of it.
		r.Skipped, r.SkipReason = onSkipOutside, "the file is outside the library folder"
	}
	r.Fingerprint = onFingerprint(r.Class, r.Skipped, path, written, onJoin(r.Current), onJoin(r.Proposed))
	return r, nil
}

func onJoin(m map[string]string) string {
	var sb strings.Builder
	for _, k := range slices.Sorted(maps.Keys(m)) {
		fmt.Fprintf(&sb, "%s=%q;", k, m[k])
	}
	return sb.String()
}

// Apply marks the book for the background writer.
func (f *outdatedNamesFixer) Apply(_ context.Context, w *repairs.Writer, fresh repairs.Row) error {
	_, err := w.ModifyLive(fresh.RowID, func(b *database.Book) error {
		now := time.Now()
		b.MetadataUpdatedAt = &now
		return nil
	})
	return err
}

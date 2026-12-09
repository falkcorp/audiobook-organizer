// file: internal/diagnostics/sections.go
// version: 1.0.0
// guid: 3f0c8a71-6d2e-4b95-a1c4-8e7d20b9f563
// last-edited: 2026-12-09

package diagnostics

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"runtime"
	"strings"
	"time"

	coredx "github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/rbac"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/itunes"
)

// The books sections of core's diagnostics bundle (core.diagnostics.export,
// F8-04a). They are HEAD's whole diagnostics zip, split by what HEAD's
// categories selected: HEAD's "general" category is every section, and the
// SPA's other categories name a subset (web/src/services/coreTasks.ts,
// DIAGNOSTICS_SECTIONS_OF_CATEGORY).
const (
	// SectionSystem is system_info.json: platform and library counts.
	SectionSystem = "books.system"
	// SectionLibrary is books.jsonl, authors.json, series.json and batch.jsonl
	// (the AI batch request lines), which every HEAD category carried.
	SectionLibrary = "books.library"
	// SectionLogs is logs.json, the last 24 hours of the server's activity log,
	// narrowed to what the requester may read.
	SectionLogs = "books.logs"
	// SectionOperations is operations.json, the newest operation rows and core
	// task runs, narrowed to what the requester may read.
	SectionOperations = "books.operations"
	// SectionVersions is version_groups.json.
	SectionVersions = "books.versions"
	// SectionITunes is itunes_albums.json, the configured iTunes library's
	// tracks grouped by album.
	SectionITunes = "books.itunes"
	// SectionMissingFields is missing_fields.json, the books with no title,
	// author or series.
	SectionMissingFields = "books.missing_fields"
)

// exportCategory is what system_info.json and batch.jsonl name as the export's
// category. HEAD's start route defaulted to "general" and core's start carries
// no category: the sections a request names are its selection.
const exportCategory = "general"

// Narrowing is what one bundle's books sections are narrowed by, resolved from
// the run's viewer (the actor's live permissions capped by the start request's
// snapshot) when a section is written.
type Narrowing struct {
	// Options narrows the operation and log rows to what the viewer may read.
	Options ExportOptions
	// Requires are the core scopes the narrowing read as held: the scopes of
	// every narrowing atom the viewer holds. Each section records them on the
	// bundle (coredx.RequireOnDownload), so the download serves the section
	// only to a downloader who still holds them all, as HEAD served its zip
	// only to a caller holding every atom of its NarrowedTo record. A bundle
	// built for a wider reader is never served to a narrower one.
	Requires []rbac.Permission
}

// Resolve returns the service the sections read and the narrowing for the
// viewer v. It is called when a section is written, not at boot: the books
// server that owns both is built after the module registers its sections.
type Resolve func(ctx context.Context, v coredx.Viewer) (*Service, Narrowing, error)

// ErrNoResolve is the refusal of a section with no Resolve.
var ErrNoResolve = errors.New("diagnostics: the books sections have no resolver")

// Sections is books' sections of the diagnostics bundle (Registrar.Diagnostics).
// perm is every section's requirement (HEAD's export route gate, the
// settings.manage atom's route requirement); a viewer that does not meet it
// gets no books section, and the download checks it again.
func Sections(perm rbac.Requirement, resolve Resolve) []coredx.Section {
	type body func(ctx context.Context, ds *Service, n Narrowing, w coredx.Writer) error
	sec := func(name string, write body) coredx.Section {
		return coredx.Section{Name: name, Perm: perm, Write: func(ctx context.Context, w coredx.Writer, v coredx.Viewer) error {
			if resolve == nil {
				return ErrNoResolve
			}
			ds, n, err := resolve(ctx, v)
			if err != nil {
				return err
			}
			if len(n.Requires) > 0 {
				if err := coredx.RequireOnDownload(w, n.Requires...); err != nil {
					return err
				}
			}
			return write(ctx, ds, n, w)
		}}
	}
	return []coredx.Section{
		sec(SectionSystem, func(_ context.Context, ds *Service, _ Narrowing, w coredx.Writer) error {
			return ds.writeSystemInfo(w)
		}),
		sec(SectionLibrary, func(ctx context.Context, ds *Service, _ Narrowing, w coredx.Writer) error {
			return ds.writeLibrary(ctx, w)
		}),
		sec(SectionLogs, func(_ context.Context, ds *Service, n Narrowing, w coredx.Writer) error {
			return ds.writeLogs(w, n.Options.Log)
		}),
		sec(SectionOperations, func(_ context.Context, ds *Service, n Narrowing, w coredx.Writer) error {
			return ds.writeOperations(w, n.Options.Operation, n.Options.CoreRuns)
		}),
		sec(SectionVersions, func(ctx context.Context, ds *Service, _ Narrowing, w coredx.Writer) error {
			return ds.writeVersionGroups(ctx, w)
		}),
		sec(SectionITunes, func(_ context.Context, ds *Service, _ Narrowing, w coredx.Writer) error {
			return ds.writeITunesAlbums(w)
		}),
		sec(SectionMissingFields, func(ctx context.Context, ds *Service, _ Narrowing, w coredx.Writer) error {
			return ds.writeMissingFields(ctx, w)
		}),
	}
}

// bookPageSize is how many books one GetAllBooksCore page reads.
const bookPageSize = 10000

// eachBook pages through every book, stopping at the first error, which it
// yields (with a zero book) as the last pair. A cancelled ctx is an error.
func (ds *Service) eachBook(ctx context.Context) iter.Seq2[database.BookCore, error] {
	return func(yield func(database.BookCore, error) bool) {
		for offset := 0; ; offset += bookPageSize {
			if err := ctx.Err(); err != nil {
				yield(database.BookCore{}, err)
				return
			}
			page, err := ds.db.GetAllBooksCore(bookPageSize, offset)
			if err != nil {
				yield(database.BookCore{}, err)
				return
			}
			if len(page) == 0 {
				return
			}
			for _, b := range page {
				if !yield(b, nil) {
					return
				}
			}
		}
	}
}

func (ds *Service) writeSystemInfo(w coredx.Writer) error {
	bookCount, _ := ds.db.CountPrimaryBooks()
	authorCount, _ := ds.db.CountAuthors()
	seriesCount, _ := ds.db.CountSeries()
	return w.JSON("system_info.json", systemInfo{
		OS:          runtime.GOOS,
		Arch:        runtime.GOARCH,
		GoVersion:   runtime.Version(),
		BookCount:   bookCount,
		AuthorCount: authorCount,
		SeriesCount: seriesCount,
		Category:    exportCategory,
	})
}

// writeLibrary writes books.jsonl (streamed, one slim book a line), authors.json,
// series.json and batch.jsonl. batch.jsonl's request lines hold the whole
// library, so the books are read once into the slim form it needs and
// books.jsonl streams from that.
func (ds *Service) writeLibrary(ctx context.Context, w coredx.Writer) error {
	var slim []SlimBook
	for b, err := range ds.eachBook(ctx) {
		if err != nil {
			return fmt.Errorf("list books: %w", err)
		}
		slim = append(slim, ToSlimBook(b))
	}
	if err := coredx.WriteJSONL(w, "books.jsonl", func(yield func(SlimBook) bool) {
		for _, b := range slim {
			if !yield(b) {
				return
			}
		}
	}); err != nil {
		return err
	}
	if err := ds.writeAuthors(w); err != nil {
		return err
	}
	if err := ds.writeSeries(w); err != nil {
		return err
	}
	data, err := BuildBatchJSONL(exportCategory, "", slim, nil, nil, nil)
	if err != nil {
		return err
	}
	return w.File("batch.jsonl", bytes.NewReader(data))
}

func (ds *Service) writeAuthors(w coredx.Writer) error {
	authors, err := ds.db.GetAllAuthors()
	if err != nil {
		return err
	}
	bookCounts, err := ds.db.GetAllAuthorBookCounts()
	if err != nil {
		bookCounts = map[int]int{}
	}
	fileCounts, err := ds.db.GetAllAuthorFileCounts()
	if err != nil {
		fileCounts = map[int]int{}
	}
	result := make([]authorWithCounts, len(authors))
	for i, a := range authors {
		result[i] = authorWithCounts{Author: a, BookCount: bookCounts[a.ID], FileCount: fileCounts[a.ID]}
	}
	return w.JSON("authors.json", result)
}

func (ds *Service) writeSeries(w coredx.Writer) error {
	series, err := ds.db.GetAllSeries()
	if err != nil {
		return err
	}
	bookCounts, err := ds.db.GetAllSeriesBookCounts()
	if err != nil {
		bookCounts = map[int]int{}
	}
	fileCounts, err := ds.db.GetAllSeriesFileCounts()
	if err != nil {
		fileCounts = map[int]int{}
	}
	result := make([]seriesWithCounts, len(series))
	for i, s := range series {
		result[i] = seriesWithCounts{Series: s, BookCount: bookCounts[s.ID], FileCount: fileCounts[s.ID]}
	}
	return w.JSON("series.json", result)
}

// logWindow is how far back logs.json reaches.
const logWindow = 24 * time.Hour

// writeLogs writes logs.json: the newest 10000 activity-log lines from the last
// 24 hours, each through redact (nil keeps every line whole). A line redact
// leaves out is counted on the bundle (coredx.OmitRows) and said in
// logs_withheld.txt, as HEAD's zip said it.
func (ds *Service) writeLogs(w coredx.Writer, redact func(database.SystemActivityLog) (database.SystemActivityLog, bool)) error {
	logs, err := ds.db.GetSystemActivityLogs("", 10000)
	if err != nil {
		logs = []database.SystemActivityLog{}
	}
	cutoff := time.Now().Add(-logWindow)
	filtered := make([]database.SystemActivityLog, 0, len(logs))
	withheld := 0
	for _, l := range logs {
		if !l.CreatedAt.After(cutoff) {
			continue
		}
		if redact != nil {
			var keep bool
			if l, keep = redact(l); !keep {
				withheld++
				continue
			}
		}
		filtered = append(filtered, l)
	}
	if err := w.JSON("logs.json", filtered); err != nil {
		return err
	}
	if withheld == 0 {
		return nil
	}
	coredx.OmitRows(w, withheld)
	return w.File("logs_withheld.txt", strings.NewReader(fmt.Sprintf(
		"%d log line(s) from the last 24 hours were left out of logs.json: they name a user or come from a user-data subsystem, and the account that requested this export may not read them.\n", withheld)))
}

// writeOperations writes operations.json: the newest 100 v2 operation rows,
// each through redact (nil keeps every row whole), then coreRuns' rows (nil:
// none). A failed core listing is said in operations_core_error.txt, not
// fatal; rows redact leaves out are counted and said in
// operations_withheld.txt.
func (ds *Service) writeOperations(w coredx.Writer, redact func(database.OperationV2Row) (database.OperationV2Row, bool), coreRuns func() ([]database.OperationV2Row, error)) error {
	ops, err := ds.db.ListOperationsV2Since(time.Time{}, 100)
	if err != nil {
		ops = []database.OperationV2Row{}
	}
	withheld := 0
	if redact != nil {
		kept := make([]database.OperationV2Row, 0, len(ops))
		for _, op := range ops {
			if op, keep := redact(op); keep {
				kept = append(kept, op)
			} else {
				withheld++
			}
		}
		ops = kept
	}
	if coreRuns != nil {
		runs, cerr := coreRuns()
		if cerr != nil {
			if err := w.File("operations_core_error.txt", strings.NewReader("listing core task runs failed: "+cerr.Error()+"\n")); err != nil {
				return err
			}
		}
		ops = append(ops, runs...)
	}
	if err := w.JSON("operations.json", ops); err != nil {
		return err
	}
	if withheld == 0 {
		return nil
	}
	coredx.OmitRows(w, withheld)
	return w.File("operations_withheld.txt", strings.NewReader(fmt.Sprintf(
		"%d operation row(s) were left out of operations.json: the account that requested this export may not read them.\n", withheld)))
}

func (ds *Service) writeVersionGroups(ctx context.Context, w coredx.Writer) error {
	groups := map[string][]SlimBook{}
	var order []string
	for b, err := range ds.eachBook(ctx) {
		if err != nil {
			return fmt.Errorf("list books: %w", err)
		}
		if b.VersionGroupID == nil || *b.VersionGroupID == "" {
			continue
		}
		gid := *b.VersionGroupID
		if _, seen := groups[gid]; !seen {
			order = append(order, gid)
		}
		groups[gid] = append(groups[gid], ToSlimBook(b))
	}
	result := make([]versionGroup, 0, len(groups))
	for _, gid := range order {
		result = append(result, versionGroup{GroupID: gid, Books: groups[gid]})
	}
	return w.JSON("version_groups.json", result)
}

func (ds *Service) writeITunesAlbums(w coredx.Writer) error {
	result := []ITunesAlbumSummary{}
	if ds.itunesXMLPath == "" {
		return w.JSON("itunes_albums.json", result)
	}
	lib, err := itunes.ParseLibrary(ds.itunesXMLPath)
	if err != nil {
		return w.JSON("itunes_albums.json", result)
	}
	albums := map[string]int{}
	for _, track := range lib.Tracks {
		album := track.Album
		if album == "" {
			album = "(no album)"
		}
		if i, ok := albums[album]; ok {
			result[i].TrackCount++
			continue
		}
		albums[album] = len(result)
		result = append(result, ITunesAlbumSummary{Album: album, TrackCount: 1, Artist: track.Artist})
	}
	return w.JSON("itunes_albums.json", result)
}

func (ds *Service) writeMissingFields(ctx context.Context, w coredx.Writer) error {
	missing := []missingFieldEntry{}
	for b, err := range ds.eachBook(ctx) {
		if err != nil {
			return fmt.Errorf("list books: %w", err)
		}
		var fields []string
		if b.Title == "" {
			fields = append(fields, "title")
		}
		if b.AuthorID == nil {
			fields = append(fields, "author")
		}
		if b.SeriesID == nil {
			fields = append(fields, "series")
		}
		if len(fields) > 0 {
			missing = append(missing, missingFieldEntry{BookID: b.ID, Title: b.Title, MissingFields: fields})
		}
	}
	return w.JSON("missing_fields.json", missing)
}

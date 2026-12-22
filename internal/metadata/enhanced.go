// file: internal/metadata/enhanced.go
// guid: 7e8d9c0b-1a2f-3e4d-5c6b-7a8d9c0b1a2f

package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
)

// metadataBulkOpConcurrency bounds the worker pool for BatchUpdateMetadata and
// ImportMetadata (CONC-13). Both are request-driven bulk ops that run inline
// on a user-facing HTTP request rather than as a background op with its own
// budget, so concurrency is a small fixed value (fix-pattern #5 in
// docs/audits/2026-07-05-concurrency-single-threaded-hotspots.md) — not
// runtime.NumCPU() — to avoid starving the server on a large payload.
const metadataBulkOpConcurrency = 4

// inertMetadataReporter is a minimal registry.Reporter for BatchUpdateMetadata
// and ImportMetadata, which are synchronous helpers called directly from HTTP
// handlers (see internal/server/handlers/metadata/handler.go) with no live
// operations.Reporter in scope. registry.RunItems's concurrent path only ever
// calls UpdateProgress and SetCurrentItem (see run_items.go's runOne), so the
// remaining methods are safe no-ops.
type inertMetadataReporter struct{}

func (inertMetadataReporter) UpdateProgress(current, total int, message string) error { return nil }
func (inertMetadataReporter) Log(level slog.Level, message string, attrs ...slog.Attr) error {
	return nil
}
func (inertMetadataReporter) Logger() *slog.Logger       { return slog.Default() }
func (inertMetadataReporter) Checkpoint(state any) error { return nil }
func (inertMetadataReporter) IsCanceled() bool           { return false }
func (inertMetadataReporter) RunPhase(ctx context.Context, name string, fn func(context.Context, registry.Reporter) error) error {
	return fn(ctx, inertMetadataReporter{})
}
func (inertMetadataReporter) Trigger(ctx context.Context, eventName string, payload any) error {
	return nil
}
func (inertMetadataReporter) SetCurrentItem(label string) {}

// MetadataUpdate represents a metadata update operation
type MetadataUpdate struct {
	BookID   string         `json:"book_id" binding:"required"`
	Updates  map[string]any `json:"updates" binding:"required"`
	Validate bool           `json:"validate"`
}

// ValidationRule defines a validation constraint
type ValidationRule struct {
	Field           string
	Required        bool
	MinLength       int
	MaxLength       int
	AllowedValues   []string
	CustomValidator func(any) error
}

// ErrTaglibUnavailable is returned when native taglib writing is not compiled in.
var ErrTaglibUnavailable = errors.New("taglib native writer unavailable")

// DefaultValidationRules returns default validation rules for audiobook metadata
func DefaultValidationRules() map[string]ValidationRule {
	return map[string]ValidationRule{
		"title": {
			Field:     "title",
			Required:  true,
			MinLength: 1,
			MaxLength: 500,
		},
		"author": {
			Field:     "author",
			Required:  false,
			MinLength: 0,
			MaxLength: 200,
		},
		"series": {
			Field:     "series",
			Required:  false,
			MinLength: 0,
			MaxLength: 200,
		},
		"narrator": {
			Field:     "narrator",
			Required:  false,
			MinLength: 0,
			MaxLength: 200,
		},
		"format": {
			Field:         "format",
			Required:      false,
			AllowedValues: []string{"m4b", "mp3", "m4a", "aac", "ogg", "flac", "wma"},
		},
		"publishDate": {
			Field:    "publishDate",
			Required: false,
			CustomValidator: func(v any) error {
				str, ok := v.(string)
				if !ok {
					return fmt.Errorf("publishDate must be a string")
				}
				// Try parsing as date (YYYY-MM-DD format)
				_, err := time.Parse("2006-01-02", str)
				if err != nil {
					return fmt.Errorf("publishDate must be in YYYY-MM-DD format")
				}
				return nil
			},
		},
	}
}

// ValidateMetadata validates metadata updates against rules
func ValidateMetadata(updates map[string]any, rules map[string]ValidationRule) []error {
	var errors []error

	for field, value := range updates {
		rule, exists := rules[field]
		if !exists {
			continue // No validation rule for this field
		}

		// Check required
		if rule.Required && (value == nil || value == "") {
			errors = append(errors, fmt.Errorf("field %s is required", field))
			continue
		}

		// Skip further validation if value is nil/empty and not required
		if value == nil || value == "" {
			continue
		}

		// Convert to string for validation
		strValue := fmt.Sprintf("%v", value)

		// Check length constraints
		if rule.MinLength > 0 && len(strValue) < rule.MinLength {
			errors = append(errors, fmt.Errorf("field %s must be at least %d characters", field, rule.MinLength))
		}
		if rule.MaxLength > 0 && len(strValue) > rule.MaxLength {
			errors = append(errors, fmt.Errorf("field %s must be at most %d characters", field, rule.MaxLength))
		}

		// Check allowed values
		if len(rule.AllowedValues) > 0 {
			valid := false
			for _, allowed := range rule.AllowedValues {
				if strings.EqualFold(strValue, allowed) {
					valid = true
					break
				}
			}
			if !valid {
				errors = append(errors, fmt.Errorf("field %s must be one of: %v", field, rule.AllowedValues))
			}
		}

		// Custom validator
		if rule.CustomValidator != nil {
			if err := rule.CustomValidator(value); err != nil {
				errors = append(errors, fmt.Errorf("field %s validation failed: %w", field, err))
			}
		}
	}

	return errors
}

// batchUpdateStore is the store surface BatchUpdateMetadata needs (INIT-3-T4):
// the book reader/writer (embedded database.BookStore, as the parameter was
// before) plus the author/series lookup-or-create helpers and the
// metadata-change recorder used for author/series name → ID resolution.
// Widening the parameter from database.BookStore leaves ImportMetadata (still
// database.BookStore) untouched; the sole production caller passes
// handlers/metadata's MetadataStore, which already embeds database.BookStore
// and declares these methods. No internal/books/store interface, mock, or
// generated file changes — this is a call-signature widening only.
// batchUpdateStore is what this package actually calls, measured by emptying the
// interface and reading the compiler's enumeration: 7 methods. It was a
// pure pass-through of database.* embeds — 56 methods, none declared here.
type batchUpdateStore interface {
	GetBookByID(id string) (*database.Book, error)
	// ModifyBook, not UpdateBook: this apply does store IO between reading a
	// book and writing it, so it pairs ModifyBook with SnapshotBook and
	// MergeBookChanges rather than writing a snapshot back whole.
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
	CreateAuthor(name string) (*database.Author, error)
	GetAuthorByName(name string) (*database.Author, error)
	// ModifyBookAuthors credits every author of a multi-author name.
	ModifyBookAuthors(bookID string, fn func([]database.BookAuthor) ([]database.BookAuthor, error)) ([]database.BookAuthor, error)
	CreateSeries(name string, authorID *int) (*database.Series, error)
	GetSeriesByName(name string, authorID *int) (*database.Series, error)
	RecordMetadataChange(record *database.MetadataChangeRecord) error
}

// BatchUpdateMetadata applies metadata updates to multiple books with validation.
//
// Parallelized via registry.RunItems (CONC-13): each worker processes one
// update (validate → GetBookByID → mutate → UpdateBook) independently. The
// only state shared across workers is the result aggregation (errs,
// successCount), which is guarded by mu so the parallel pass produces the
// same result set as the original serial loop (order-independent — item
// index i is preserved in error messages for identification, but completion
// order across workers is not guaranteed to match input order).
//
// Store-safety: store.UpdateBook (PebbleStore) commits via a Pebble batch
// (safe for concurrent writers) and write-throughs to memdb via memSync,
// which serializes on hashicorp/go-memdb's Txn(true) exclusive writer lock —
// concurrent UpdateBook calls cannot race or corrupt state at this
// concurrency. rules is read-only after construction, so sharing it across
// workers needs no lock.
//
// Author/series resolution (INIT-3-T4) is guarded by resolveMu: GetAuthorByName
// → CreateAuthor (and the series equivalent) is a check-then-create that the
// store does NOT make atomic (nextID is locked, but the existence check and the
// name-index write are not), so two workers resolving the SAME new name at this
// concurrency could otherwise create duplicate author/series rows whose
// name-index points at only one — a data-integrity bug on a prod write path
// (CLAUDE.md concurrency rule: exclusive access where parallel workers must
// never double-create the same row). Serializing only the lookup-or-create
// section is cheap (local Pebble point-gets) and correctness outranks the small
// throughput hit here.
func BatchUpdateMetadata(updates []MetadataUpdate, store batchUpdateStore, validate bool) ([]error, int) {
	rules := DefaultValidationRules()

	var mu sync.Mutex
	var resolveMu sync.Mutex
	var errs []error
	successCount := 0

	// RunItems's fn signature doesn't carry the item's original index, and
	// the error messages below identify updates by their request-payload
	// index — so iterate over indices into updates rather than the updates
	// themselves.
	indices := make([]int, len(updates))
	for i := range indices {
		indices[i] = i
	}

	_ = registry.RunItems(context.Background(), inertMetadataReporter{}, indices, func(_ context.Context, i int) error {
		update := updates[i]

		// Validate if requested
		if validate || update.Validate {
			validationErrors := ValidateMetadata(update.Updates, rules)
			if len(validationErrors) > 0 {
				mu.Lock()
				errs = append(errs, fmt.Errorf("update %d (book %s): %v", i, update.BookID, validationErrors))
				mu.Unlock()
				return nil
			}
		}

		// Get current book
		book, err := store.GetBookByID(update.BookID)
		if err != nil {
			mu.Lock()
			errs = append(errs, fmt.Errorf("update %d: failed to get book %s: %w", i, update.BookID, err))
			mu.Unlock()
			return nil
		}

		// Snapshot the row as read, before any of the mutations below. The
		// author and series resolution further down does store IO, and these
		// workers run concurrently with each other and with scans, so this
		// worker holds `book` across a gap other writers can commit into.
		// MergeBookChanges at the write copies only the fields this worker
		// actually changed onto the freshly re-read row, so a field it never
		// touched keeps whatever landed in the meantime instead of being
		// reverted to this read.
		before, serr := database.SnapshotBook(book)
		if serr != nil {
			mu.Lock()
			errs = append(errs, fmt.Errorf("update %d: failed to snapshot book %s: %w", i, update.BookID, serr))
			mu.Unlock()
			return nil
		}

		// Author/series ID resolutions are buffered here and written to the
		// metadata-history ledger only AFTER the book write lands. Recording
		// them at resolution time produced a history row for a write that
		// could still fail or find the book gone — the same shape as the
		// phantom-repair ledger fixed in #3437.
		var pendingIDs []*pendingIDChange

		// Apply updates. book is the FULL hydrated row from GetBookByID (a
		// direct book:<id> point-get + unmarshal, not a memdb-slim projection),
		// so the merge below sees every field and not a slim projection.
		if title, ok := update.Updates["title"].(string); ok {
			book.Title = title
		}
		// Resolve author name → book.AuthorID (INIT-3-T4). Edge semantics:
		//   - empty/absent name → no change (skip; never clear an existing ID)
		//   - lookup MISS → CreateAuthor, then assign
		//   - store ERROR on lookup/create → FAIL-OPEN: log, leave AuthorID
		//     unset, and still persist the other applied fields (a store hiccup
		//     never aborts the whole apply; only UpdateBook stays fatal-to-item).
		//   - junk name (fails personname.PrepareAuthorNameForCreation) → no
		//     change, same as an empty name; checked BEFORE the lookup so an
		//     existing junk row is not linked either.
		// resolveMu makes the check-then-create atomic across workers.
		authorName, _ := update.Updates["author"].(string)
		if authorName != "" {
			if cleaned, why := personname.PrepareAuthorNameForCreation(authorName); why != "" {
				logger.New("metadata").Warn("BatchUpdateMetadata: book %s: refusing implausible author name %q (%s); leaving AuthorID unchanged",
					logger.SanitizeLogValue(update.BookID), logger.SanitizeLogValue(authorName), why)
				authorName = ""
			} else {
				authorName = cleaned
			}
		}
		// A name naming several people ("J.N. Chaney, Jonathan P. Brazee") is
		// split only into authors that already exist (authorcredit.Resolve):
		// the first is the primary AuthorID and every one is credited after
		// the write. Otherwise the whole string is resolved as before. A
		// combined name whose pieces are all different existing authors is
		// no change, like a junk name.
		var resolvedAuthors []database.Author
		if name := authorName; name != "" {
			resolveMu.Lock()
			authors, aerr := authorcredit.ResolveBook(store, update.BookID, name, authorcredit.PrepareGate)
			resolveMu.Unlock()
			switch {
			case errors.Is(aerr, authorcredit.ErrCombinedCredit):
				logger.New("metadata").Warn("BatchUpdateMetadata: book %s: %q joins existing authors the splitter will not split; leaving AuthorID unchanged",
					logger.SanitizeLogValue(update.BookID), logger.SanitizeLogValue(name))
			case aerr != nil:
				slog.Warn("BatchUpdateMetadata: author resolution failed; leaving AuthorID unset (fail-open)",
					"book", update.BookID, "author", name, "error", aerr)
			case len(authors) > 0:
				resolvedAuthors = authors
				if book.AuthorID == nil || *book.AuthorID != authors[0].ID {
					newID := authors[0].ID
					book.AuthorID = &newID
					pendingIDs = append(pendingIDs, &pendingIDChange{field: "author_id", newID: newID})
				}
			}
		}
		// Resolve series name → book.SeriesID, scoped to the (possibly
		// just-resolved) author. Same edge semantics + fail-open posture.
		if name, ok := update.Updates["series"].(string); ok && name != "" {
			resolveMu.Lock()
			series, serr := store.GetSeriesByName(name, book.AuthorID)
			if serr == nil && series == nil {
				series, serr = store.CreateSeries(name, book.AuthorID)
			}
			resolveMu.Unlock()
			switch {
			case serr != nil:
				slog.Warn("BatchUpdateMetadata: series resolution failed; leaving SeriesID unset (fail-open)",
					"book", update.BookID, "series", name, "error", serr)
			case series != nil && (book.SeriesID == nil || *book.SeriesID != series.ID):
				newID := series.ID
				book.SeriesID = &newID
				pendingIDs = append(pendingIDs, &pendingIDChange{field: "series_id", newID: newID})
			}
		}
		if format, ok := update.Updates["format"].(string); ok {
			book.Format = format
		}

		// Update in database: merge this worker's changes onto the stored row
		// under the book's write stripe.
		written, err := store.ModifyBook(update.BookID, func(cur *database.Book) error {
			// Capture each ledger row's previous value from the row as it
			// stands under the write stripe, not from this worker's snapshot.
			// Another writer may have changed AuthorID/SeriesID since the read
			// above, and the ledger has to name the value actually replaced.
			for _, p := range pendingIDs {
				switch p.field {
				case "author_id":
					p.prev = copyIntPtr(cur.AuthorID)
				case "series_id":
					p.prev = copyIntPtr(cur.SeriesID)
				}
			}
			stored := *cur
			_, merr := database.MergeBookChanges(cur, before, book)
			if merr == nil {
				database.MarkTagChanges(&stored, cur, false)
			}
			return merr
		})
		if err != nil {
			mu.Lock()
			errs = append(errs, fmt.Errorf("update %d: failed to update book %s: %w", i, update.BookID, err))
			mu.Unlock()
			return nil
		}
		if written == nil {
			mu.Lock()
			errs = append(errs, fmt.Errorf("update %d: book %s no longer exists", i, update.BookID))
			mu.Unlock()
			return nil
		}

		// A multi-author name: every author in the junction, add-only, only
		// while the written primary is the name's first author.
		if len(resolvedAuthors) > 1 && written.AuthorID != nil && *written.AuthorID == resolvedAuthors[0].ID {
			if _, cerr := store.ModifyBookAuthors(update.BookID, func(cur []database.BookAuthor) ([]database.BookAuthor, error) {
				next, changed := authorcredit.AddCredits(cur, update.BookID, written.AuthorID, resolvedAuthors)
				if !changed {
					return nil, database.ErrSkipBookAuthorsWrite
				}
				return next, nil
			}); cerr != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("update %d: book %s: co-authors not credited: %w", i, update.BookID, cerr))
				mu.Unlock()
			}
		}

		// The write landed, so the ledger can now claim it. A resolution whose
		// value was already on the stored row changed nothing and gets no row.
		for _, p := range pendingIDs {
			if p.prev != nil && *p.prev == p.newID {
				continue
			}
			recordIDChange(store, update.BookID, p.field, p.prev, p.newID)
		}

		mu.Lock()
		successCount++
		mu.Unlock()
		return nil
	}, registry.RunItemsOptions{Concurrency: metadataBulkOpConcurrency})

	return errs, successCount
}

// writeMetadataToFileInPlace is WriteMetadataToFile for callers that are ALREADY
// inside an outer fileops.WriteTagsSafe and are handing us its temp copy
// (WriteMetadataToFileAtomic). It reports whether the native taglib writer made
// the write (false when it failed and a CLI writer ran, or the CLI writer failed
// too).
//
// It skips the writer's own internal copy-and-rename wrapper. Without this, the
// write-back path wrapped every tag write twice: four full-file SHA-256 passes
// and two full-file copies of the audio per file per write, half of it discarded.
// On NAS-backed audiobooks that redundant I/O dominated write-back time.
//
// Do NOT call this on a live library file — it has no atomic-rename safety net.
// Use WriteMetadataToFile (or WriteMetadataToFileAtomic) for that.
func writeMetadataToFileInPlace(filePath string, metadata map[string]any, config fileops.OperationConfig) (native bool, err error) {
	if taglibAvailable {
		if err := writeMetadataWithTaglibInPlace(filePath, metadata, config); err == nil {
			return true, nil
		}
		// Native failed; fall through to the CLI writers, which manage their own
		// temp files and are safe to run against the caller's temp copy.
	}
	return false, cliTagWriter(filePath, metadata, config)
}

// cliTagWriter is the CLI fallback of writeMetadataToFileInPlace; a variable so
// a test can stand in for AtomicParsley, eyeD3 and metaflac.
var cliTagWriter = writeMetadataViaCLI

// WriteMetadataToFile is WriteMetadataToFileContext with a background
// context, so the write keeps a .bak-* backup when create_backups is on. A
// caller with a context of its own passes it to WriteMetadataToFileContext,
// so a tagger.WithoutBackup opt-out on it holds.
func WriteMetadataToFile(filePath string, metadata map[string]any, config fileops.OperationConfig) error {
	return WriteMetadataToFileContext(context.Background(), filePath, metadata, config)
}

// WriteMetadataToFileContext writes metadata to filePath, with ctx reaching
// the protected-path guard, the native writer and the create_backups
// decision for the CLI fallback, as WriteSingleTagContextVia does for a single
// tag.
//
// The protected-path guard runs FIRST, for every writer below: the path is
// resolved once (tagger.ResolvePathForWrite with the package's safe-write
// deps) and the native writer and the CLI fallback both write the resolved
// path. A refusal (tagger.ErrProtectedPathWrite) is returned at once. Until
// 2026-09-14 the guard ran only inside the native writer, and its refusal
// was treated as a native failure: the CLI writers (AtomicParsley
// --overWrite, eyeD3, metaflac) then rewrote the ORIGINAL protected file.
func WriteMetadataToFileContext(ctx context.Context, filePath string, metadata map[string]any, config fileops.OperationConfig) error {
	target := filePath
	if abs, err := filepath.Abs(filePath); err == nil {
		target = abs
	}
	target, err := tagger.ResolvePathForWrite(ctx, target, packageSafeWriteDeps)
	if err != nil {
		return fmt.Errorf("write metadata to %s: %w", filePath, err)
	}

	// Attempt native writer first if compiled in.
	// Upstream taglib v0.11.1+ writes custom freeform atoms natively for MP4.
	// Do NOT run a CLI writer after a successful taglib write: it would rewrite a
	// file taglib already tagged, and none of them writes the freeform atoms.
	if taglibAvailable {
		nativeErr := writeMetadataWithTaglib(ctx, target, metadata, config)
		if nativeErr == nil {
			return nil
		}
		if errors.Is(nativeErr, tagger.ErrProtectedPathWrite) {
			return nativeErr
		}
		// verify_after_write found a tag missing after the native write. The
		// file is already written and renamed into place, so AtomicParsley,
		// eyeD3 or metaflac would rewrite a file taglib wrote, with a different
		// tag set (none of them writes the AUDIOBOOK_ORGANIZER_* freeform
		// tags): report the failed verification instead.
		if errors.Is(nativeErr, tagger.ErrVerifyAfterWrite) {
			return fmt.Errorf("write metadata to %s: %w", filePath, nativeErr)
		}
		// Native failed; continue with CLI fallback
	}

	// The CLI writers rewrite the file in place, outside fileops.WriteTagsSafe,
	// so its KeepBackup never runs for them: take the create_backups backup
	// here. It must be a COPY (KeepBackupCopy): AtomicParsley --overWrite and
	// friends may rewrite the same inode, and a hardlink would then hold the
	// new bytes. A backup that cannot be taken fails the write, as it does on
	// the native path. A format no CLI writer handles is refused below without
	// touching the file, so it gets no backup.
	var bak string
	var before os.FileInfo
	if cliWriterSupports(target) && tagger.BackupWanted(ctx) {
		var berr error
		if bak, berr = fileops.KeepBackupCopy(target); berr != nil {
			return fmt.Errorf("write metadata to %s: backup before CLI write: %w", filePath, berr)
		}
		var serr error
		if before, serr = os.Stat(target); serr != nil {
			// before stays nil, which fileUnchangedSince reads as "changed", so
			// a failed CLI write keeps the backup rather than dropping it.
			logger.New("metadata").Debug("stat before CLI tag write: %s", logger.SanitizeLogValue(serr.Error()))
		}
		logger.New("metadata").Debug("backup before CLI tag write: %s", logger.SanitizeLogValue(bak))
	}

	// The CLI writers rewrite the file outside fileops.WriteTagsSafe, so the
	// new hashes are recorded on the file's row separately.
	err = writeMetadataViaCLIRecordingHashes(target, metadata, config)
	if err != nil && bak != "" && fileUnchangedSince(target, before) {
		// Nothing was written (the tool is missing, or it refused before
		// touching the file), so the backup only duplicates the live file:
		// drop it, as WriteTagsSafe does after a failed write. If the file
		// changed at all -- a partial write, or the writer's own restore --
		// the backup is kept: it may be the only good copy.
		_ = os.Remove(bak)
	}
	return err
}

// fileUnchangedSince reports whether path is still the same inode with the
// same size and mtime as before. A nil before (it could not be read) counts
// as changed, which keeps the backup.
func fileUnchangedSince(path string, before os.FileInfo) bool {
	if before == nil {
		return false
	}
	now, err := os.Stat(path)
	if err != nil {
		return false
	}
	return os.SameFile(before, now) && now.Size() == before.Size() && now.ModTime().Equal(before.ModTime())
}

// writeMetadataViaCLI dispatches to the per-container CLI writers (AtomicParsley for
// m4b/m4a, eyeD3 for mp3, metaflac for flac; there is no ffmpeg writer). Shared
// by WriteMetadataToFile and writeMetadataToFileInPlace so the format dispatch
// exists once.
func writeMetadataViaCLI(filePath string, metadata map[string]any, config fileops.OperationConfig) error {
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".m4b", ".m4a":
		return writeM4BMetadata(filePath, metadata, config)
	case ".mp3":
		return writeMP3Metadata(filePath, metadata, config)
	case ".flac":
		return writeFLACMetadata(filePath, metadata, config)
	default:
		return fmt.Errorf("unsupported file format: %s", filepath.Ext(filePath))
	}
}

// cliWriterSupports reports whether writeMetadataViaCLI has a writer for
// path's container. Keep it in step with that switch.
func cliWriterSupports(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".m4b", ".m4a", ".mp3", ".flac":
		return true
	}
	return false
}

// cliWriterTags returns the tags the CLI writer for path's container
// (AtomicParsley, eyeD3 or metaflac) sets for metadata, as TagLib names them
// when it reads the file back, or nil for a container with no CLI writer. It
// is a subset of what the native writer sets (the CLI tools write no
// DESCRIPTION, no LABEL, and so on), and a tag whose flag TagLib does not read
// back under a stable name is left out: see the *TagPlan functions. Keep it in
// step with writeMetadataViaCLI.
func cliWriterTags(path string, metadata map[string]any) map[string][]string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".m4b", ".m4a":
		return m4bTagPlan(metadata).want
	case ".mp3":
		return mp3TagPlan(metadata).want
	case ".flac":
		return flacTagPlan(metadata).want
	}
	return nil
}

// cliTagPlan is what one CLI tag writer is asked to do for a metadata map: the
// arguments it passes, and the tags (TagLib property names, as the native
// reader returns them) those arguments set. A writer builds its command line
// from args, and WriteMetadataToFileAtomic verifies the file against want, so
// the two are built at the same place and cannot drift: a flag is added to
// args and its property to want in one step, or a flag whose tag TagLib does not
// read back under a stable name is added to args alone.
type cliTagPlan struct {
	args []string
	want map[string][]string
}

func newCliTagPlan() *cliTagPlan { return &cliTagPlan{want: map[string][]string{}} }

// arg appends command-line arguments the file is not verified against.
func (p *cliTagPlan) arg(args ...string) { p.args = append(p.args, args...) }

// expect records that the arguments set property to value.
func (p *cliTagPlan) expect(property, value string) { p.want[property] = []string{value} }

// m4bTagPlan is the AtomicParsley plan (the arguments after the file and
// --overWrite) for metadata; writeM4BMetadata runs it.
func m4bTagPlan(metadata map[string]any) *cliTagPlan {
	p := newCliTagPlan()

	// --- Standard MP4 atoms ---
	if title, ok := metadata["title"].(string); ok && title != "" {
		p.arg("--title", title)
		p.expect("TITLE", title)
	}
	if artist, ok := metadata["artist"].(string); ok && artist != "" {
		// Album Artist = author (owner rule): readers take aART first, so
		// leaving an old one behind reads the old author back on the next scan.
		p.arg("--artist", artist, "--albumArtist", artist)
		p.expect("ARTIST", artist)
		p.expect("ALBUMARTIST", artist)
	}
	if album, ok := metadata["album"].(string); ok && album != "" {
		p.arg("--album", album)
		p.expect("ALBUM", album)
	}
	if genre, ok := metadata["genre"].(string); ok && genre != "" {
		// Not verified: AtomicParsley stores a standard ID3v1 genre name in the
		// integer gnre atom, which TagLib reads back under the table's spelling.
		p.arg("--genre", genre)
	}
	if year, ok := metadata["year"].(int); ok && year > 0 {
		p.arg("--year", fmt.Sprintf("%d", year))
		p.expect("DATE", fmt.Sprintf("%d", year))
	}
	if track, ok := metadata["track"].(string); ok && track != "" {
		p.arg("--tracknum", track)
		p.expect("TRACKNUMBER", track)
	}
	if desc, ok := metadata["description"].(string); ok && desc != "" {
		p.arg("--description", desc)
	}
	// COMPOSER (©wrt) is never written or blanked (owner rule): blanking it
	// erased owner-set values with no undo record. Narrator goes to the custom
	// NARRATOR atom below.
	// --grouping maps to ©grp; use for series name
	if series, ok := metadata["series"].(string); ok && series != "" {
		p.arg("--grouping", series)
		p.expect("GROUPING", series)
	}

	// --- Reverse-DNS atoms for fields without standard AtomicParsley flags ---
	// These are stored as ----:domain:name atoms. Not verified: AtomicParsley
	// writes them (AtomicParsley -t lists them) but TagLib's property map does
	// not return a freeform atom outside the com.apple.iTunes domain, so the
	// read-back has nothing to compare (probed with TagLib 2.0.2, 2026-10-11).
	const rdnsDomain = "audiobook-organizer"

	rdnsPairs := [][2]string{
		{"NARRATOR", "narrator"},
		{"LANGUAGE", "language"},
		{"PUBLISHER", "publisher"},
		{"SERIES", "series"},
		{"ISBN10", "isbn10"},
		{"ISBN13", "isbn13"},
	}
	for _, pair := range rdnsPairs {
		if val, ok := metadata[pair[1]].(string); ok && val != "" {
			p.arg("--rDNSatom", val, "name="+pair[0], "domain="+rdnsDomain)
		}
	}
	// One coercion for every caller type. This was previously two separate
	// blocks — an int case and a "some callers pass it as string" case — which
	// between them still missed float64 (JSON) and would have appended the atom
	// twice had both ever matched. The other two copies of this logic
	// (buildWriteTagMap, and the custom-tag block above) each handled a
	// different subset, which is how series_index came to be written by some
	// paths and silently dropped by others.
	if si, ok := positiveIntTag(metadata["series_index"]); ok {
		p.arg("--rDNSatom", si, "name=SERIES_INDEX", "domain="+rdnsDomain)
	}

	// --- Custom AUDIOBOOK_ORGANIZER_* reverse-DNS atoms ---
	customPairs := [][2]string{
		{TagBookID, "book_id"}, {TagISBN10, "isbn10"}, {TagISBN13, "isbn13"},
		{TagASIN, "asin"}, {TagOpenLibrary, "open_library_id"},
		{TagHardcover, "hardcover_id"}, {TagGoogleBooks, "google_books_id"},
		{TagEdition, "edition"}, {TagPrintYear, "print_year"},
	}
	for _, pair := range customPairs {
		if val, ok := metadata[pair[1]].(string); ok && val != "" {
			p.arg("--rDNSatom", val, "name="+pair[0], "domain="+rdnsDomain)
		}
	}
	p.arg("--rDNSatom", CustomTagVersion, "name="+TagVersion, "domain="+rdnsDomain)
	return p
}

// writeM4BMetadata writes metadata to M4B/M4A files using AtomicParsley.
// This is the CLI fallback path; the native taglib writer is preferred and
// handles all fields. AtomicParsley supports standard MP4 atoms and custom
// reverse-DNS atoms (--rDNSatom) for extended metadata.
func writeM4BMetadata(filePath string, metadata map[string]any, config fileops.OperationConfig) error {
	// Check if AtomicParsley is available
	if _, err := exec.LookPath("AtomicParsley"); err != nil {
		return fmt.Errorf("AtomicParsley not found in PATH (install: brew install atomicparsley): %w", err)
	}

	slog.Warn("writeM4BMetadata using AtomicParsley CLI fallback for ; native taglib writer is preferred for full tag support", "filePath", filePath)

	// Create backup using safe copy with config
	backupPath := filePath + ".backup"
	if err := fileops.SafeCopy(filePath, backupPath, config); err != nil {
		return fmt.Errorf("backup failed: %w", err)
	}
	defer func() {
		// Clean up backup unless PreserveOriginal is set
		if !config.PreserveOriginal {
			_ = os.Remove(backupPath)
		}
	}()

	// Build AtomicParsley command with metadata updates
	args := append([]string{filePath, "--overWrite"}, m4bTagPlan(metadata).args...)

	cmd := exec.Command("AtomicParsley", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		// Restore from backup on failure
		if restoreErr := fileops.SafeCopy(backupPath, filePath, config); restoreErr != nil {
			return fmt.Errorf("tag write failed and restore failed: write=%w, restore=%v, output=%s", err, restoreErr, output)
		}
		return fmt.Errorf("tag write failed (restored from backup): %w, output: %s", err, output)
	}
	return nil
}

// mp3TagPlan is the eyeD3 plan (the arguments before the file) for metadata;
// writeMP3Metadata runs it.
func mp3TagPlan(metadata map[string]any) *cliTagPlan {
	p := newCliTagPlan()
	if title, ok := metadata["title"].(string); ok && title != "" {
		p.arg("--title", title)
		p.expect("TITLE", title)
	}
	if artist, ok := metadata["artist"].(string); ok && artist != "" {
		// Album Artist (TPE2) = author, as organize and the taglib path write it.
		p.arg("--artist", artist, "--album-artist", artist)
		p.expect("ARTIST", artist)
		p.expect("ALBUMARTIST", artist)
	}
	if album, ok := metadata["album"].(string); ok && album != "" {
		p.arg("--album", album)
		p.expect("ALBUM", album)
	}
	if narrator, ok := metadata["narrator"].(string); ok && narrator != "" {
		// Store narrator in a custom TXXX frame
		p.arg("--user-text-frame=NARRATOR:" + narrator)
		p.expect("NARRATOR", narrator)
	}
	if genre, ok := metadata["genre"].(string); ok && genre != "" {
		// Not verified: eyeD3 maps a genre name to ID3v1's table, so a name in
		// the table reads back in the table's spelling.
		p.arg("--genre", genre)
	}
	if year, ok := metadata["year"].(int); ok && year > 0 {
		// -Y is --release-year: eyeD3 writes TDRL, which TagLib reads as
		// RELEASEDATE (not DATE, the recording year in TDRC).
		p.arg("-Y", fmt.Sprintf("%d", year))
		p.expect("RELEASEDATE", fmt.Sprintf("%d", year))
	}
	if track, ok := metadata["track"].(string); ok && track != "" {
		// eyeD3 takes the number and the total as two flags and rejects "3/12"
		// ("invalid PositiveIntArg value"), which failed the whole write.
		// eyeD3 stores TRCK zero-padded ("03/12"); verification compares
		// TRACKNUMBER numerically, so the canonical "3/12" matches. A value that
		// is not "N" or "N/M" with N > 0 is left unwritten, since eyeD3 would
		// refuse it and fail every other tag with it. There is no disc flag here:
		// the mp3 plan writes no disc number.
		if n, total, ok := splitTrackNumber(track); ok {
			p.arg("-n", n)
			want := n
			if total != "" {
				p.arg("-N", total)
				want = n + "/" + total
			}
			p.expect("TRACKNUMBER", want)
		}
	}
	// Write custom AUDIOBOOK_ORGANIZER_* TXXX frames
	customPairs := [][2]string{
		{TagBookID, "book_id"}, {TagISBN10, "isbn10"}, {TagISBN13, "isbn13"},
		{TagASIN, "asin"}, {TagOpenLibrary, "open_library_id"},
		{TagHardcover, "hardcover_id"}, {TagGoogleBooks, "google_books_id"},
		{TagEdition, "edition"}, {TagPrintYear, "print_year"},
	}
	for _, pair := range customPairs {
		if val, ok := metadata[pair[1]].(string); ok && val != "" {
			p.arg("--user-text-frame=" + pair[0] + ":" + val)
			p.expect(pair[0], val)
		}
	}
	p.arg("--user-text-frame=" + TagVersion + ":" + CustomTagVersion)
	p.expect(TagVersion, CustomTagVersion)
	return p
}

// splitTrackNumber splits a track value "N" or "N/M" into its number and
// optional total, as plain decimal strings without leading zeros. ok is false
// unless N is a positive integer and M, when present, is a positive integer.
func splitTrackNumber(track string) (n, total string, ok bool) {
	numPart, totalPart, hasTotal := strings.Cut(strings.TrimSpace(track), "/")
	nv, err := strconv.Atoi(strings.TrimSpace(numPart))
	if err != nil || nv <= 0 {
		return "", "", false
	}
	n = strconv.Itoa(nv)
	if !hasTotal {
		return n, "", true
	}
	tv, err := strconv.Atoi(strings.TrimSpace(totalPart))
	if err != nil || tv <= 0 {
		return "", "", false
	}
	return n, strconv.Itoa(tv), true
}

// writeMP3Metadata writes metadata to MP3 files using eyeD3
func writeMP3Metadata(filePath string, metadata map[string]any, config fileops.OperationConfig) error {
	// Check if eyeD3 is available
	if _, err := exec.LookPath("eyeD3"); err != nil {
		return fmt.Errorf("eyeD3 not found in PATH (install: pip install eyeD3): %w", err)
	}

	// Create backup
	backupPath := filePath + ".backup"
	if err := fileops.SafeCopy(filePath, backupPath, config); err != nil {
		return fmt.Errorf("backup failed: %w", err)
	}
	defer func() {
		if !config.PreserveOriginal {
			_ = os.Remove(backupPath)
		}
	}()

	// Build eyeD3 command
	args := append(mp3TagPlan(metadata).args, filePath)

	cmd := exec.Command("eyeD3", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		// Restore from backup on failure
		if restoreErr := fileops.SafeCopy(backupPath, filePath, config); restoreErr != nil {
			return fmt.Errorf("tag write failed and restore failed: write=%w, restore=%v, output=%s", err, restoreErr, output)
		}
		return fmt.Errorf("tag write failed (restored from backup): %w, output: %s", err, output)
	}
	return nil
}

// flacTagPlan is the metaflac plan (the removes, then the sets, before the
// file) for metadata; writeFLACMetadata runs it.
func flacTagPlan(metadata map[string]any) *cliTagPlan {
	p := newCliTagPlan()
	// Remove only the tags about to be set, then set them. It used to remove
	// TITLE/ARTIST/ALBUM/GENRE/DATE/NARRATOR unconditionally, so a write that
	// carried only some fields erased the others from the file.
	var removeArgs, setArgs []string
	set := func(tag, value string) {
		removeArgs = append(removeArgs, "--remove-tag="+tag)
		setArgs = append(setArgs, "--set-tag="+tag+"="+value)
		p.expect(tag, value)
	}
	if title, ok := metadata["title"].(string); ok && title != "" {
		set("TITLE", title)
	}
	if artist, ok := metadata["artist"].(string); ok && artist != "" {
		// Album Artist = author, as organize and the taglib path write it.
		set("ARTIST", artist)
		set("ALBUMARTIST", artist)
	}
	if album, ok := metadata["album"].(string); ok && album != "" {
		set("ALBUM", album)
	}
	if narrator, ok := metadata["narrator"].(string); ok && narrator != "" {
		set("NARRATOR", narrator)
	}
	if genre, ok := metadata["genre"].(string); ok && genre != "" {
		set("GENRE", genre)
	}
	if year, ok := metadata["year"].(int); ok && year > 0 {
		set("DATE", fmt.Sprintf("%d", year))
	}
	if track, ok := metadata["track"].(string); ok && track != "" {
		set("TRACKNUMBER", track)
	}
	// Write custom AUDIOBOOK_ORGANIZER_* Vorbis comments
	customPairs := [][2]string{
		{TagBookID, "book_id"}, {TagISBN10, "isbn10"}, {TagISBN13, "isbn13"},
		{TagASIN, "asin"}, {TagOpenLibrary, "open_library_id"},
		{TagHardcover, "hardcover_id"}, {TagGoogleBooks, "google_books_id"},
		{TagEdition, "edition"}, {TagPrintYear, "print_year"},
	}
	for _, pair := range customPairs {
		if val, ok := metadata[pair[1]].(string); ok && val != "" {
			set(pair[0], val)
		}
	}
	set(TagVersion, CustomTagVersion)
	p.args = append(removeArgs, setArgs...)
	return p
}

// writeFLACMetadata writes metadata to FLAC files using metaflac
func writeFLACMetadata(filePath string, metadata map[string]any, config fileops.OperationConfig) error {
	// Check if metaflac is available
	if _, err := exec.LookPath("metaflac"); err != nil {
		return fmt.Errorf("metaflac not found in PATH (install: brew install flac): %w", err)
	}

	// Create backup
	backupPath := filePath + ".backup"
	if err := fileops.SafeCopy(filePath, backupPath, config); err != nil {
		return fmt.Errorf("backup failed: %w", err)
	}
	defer func() {
		if !config.PreserveOriginal {
			_ = os.Remove(backupPath)
		}
	}()

	// One metaflac run applies the removes then the sets in order, so a
	// failure restores from the backup instead of leaving tags removed.
	args := append(flacTagPlan(metadata).args, filePath)

	cmd := exec.Command("metaflac", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		// Restore from backup on failure
		if restoreErr := fileops.SafeCopy(backupPath, filePath, config); restoreErr != nil {
			return fmt.Errorf("tag write failed and restore failed: write=%w, restore=%v, output=%s", err, restoreErr, output)
		}
		return fmt.Errorf("tag write failed (restored from backup): %w, output: %s", err, output)
	}
	return nil
}

// pendingIDChange is one author/series ID resolution waiting on its book write.
//
// BatchUpdateMetadata resolves names to IDs before it writes, so a resolution
// is only a *proposed* change until ModifyBook succeeds. Buffering the ledger
// row until then keeps the metadata history free of entries for writes that
// errored or found the book deleted. prev is filled inside the ModifyBook
// callback from the stored row, so the row names the value actually replaced
// rather than the one this worker read before the write stripe was held.
type pendingIDChange struct {
	field string
	newID int
	prev  *int
}

// copyIntPtr returns a copy of *id, or nil. The pointers handed to the
// ModifyBook callback belong to the store's row; keeping one past the callback
// would alias memory the store owns.
func copyIntPtr(id *int) *int {
	if id == nil {
		return nil
	}
	v := *id
	return &v
}

// recordIDChange records a successful author/series ID resolution as a
// MetadataChangeRecord (old → new) through the shipped metadata-history store,
// so a mis-resolution (name collision → wrong existing author) is auditable and
// reversible. Fail-open: a recording error is logged, never fatal. Previous/new
// values are JSON-encoded to match the existing history writers in
// internal/metafetch (nil previous → "null").
//
// Call this only AFTER the corresponding book write has landed. The ledger is
// an audit trail: a row written before the write can outlive a write that never
// happened, and then claims a change nobody can find in the data.
//
// The legacy enhanced.go history stub (MetadataHistory / RecordMetadataChange /
// GetMetadataHistory) that used to live here was dead code shadowing this
// already-shipped subsystem (database.MetadataChangeRecord + PebbleStore impl +
// live /metadata-history routes + MetadataHistory.tsx) and has been retired
// (INIT-3-T4, spec Decision 6 — no new history storage).
func recordIDChange(store batchUpdateStore, bookID, field string, oldID *int, newID int) {
	prev := jsonEncodeIDPtr(oldID)
	next := jsonEncodeIDPtr(&newID)
	rec := &database.MetadataChangeRecord{
		BookID:        bookID,
		Field:         field,
		PreviousValue: &prev,
		NewValue:      &next,
		ChangeType:    "bulk_update",
		Source:        "manual",
		ChangedAt:     time.Now(),
	}
	if err := store.RecordMetadataChange(rec); err != nil {
		slog.Warn("BatchUpdateMetadata: failed to record ID change history (non-fatal)",
			"book", bookID, "field", field, "error", err)
	}
}

// jsonEncodeIDPtr JSON-encodes a nullable int ID (nil → "null") to match the
// JSON-encoded PreviousValue/NewValue convention of the metadata-history store.
func jsonEncodeIDPtr(id *int) string {
	b, err := json.Marshal(id)
	if err != nil {
		return "null"
	}
	return string(b)
}

// ExportMetadata exports book metadata to a structured format
func ExportMetadata(books []database.BookCore) (map[string]any, error) {
	result := make(map[string]any)

	bookData := make([]map[string]any, 0, len(books))
	for _, book := range books {
		bookData = append(bookData, map[string]any{
			"id":              book.ID,
			"title":           book.Title,
			"author_id":       book.AuthorID,
			"series_id":       book.SeriesID,
			"series_sequence": book.SeriesSequence,
			"format":          book.Format,
			"file_path":       book.FilePath,
			"duration":        book.Duration,
		})
	}

	result["books"] = bookData
	result["count"] = len(books)
	result["exported_at"] = time.Now().Format(time.RFC3339)

	return result, nil
}

// importMetadataStore is the single method ImportMetadata calls. It previously
// took database.BookStore (51 methods), which is the reason several consumer
// interfaces in other packages embed database.BookStore at all.
type importMetadataStore interface {
	CreateBook(book *database.Book) (*database.Book, error)
}

// ImportMetadata imports book metadata from a structured format.
//
// Parallelized via registry.RunItems (CONC-13): each worker processes one
// book entry (decode → validate → CreateBook) independently. The only state
// shared across workers is the result aggregation (errs, importCount),
// guarded by mu so the parallel pass produces the same result set as the
// original serial loop (order-independent — item index i is preserved in
// error messages for identification).
//
// Store-safety: store.CreateBook (PebbleStore) generates its own ULID with a
// call-local monotonic entropy source (no shared/global counter), commits via
// a Pebble batch (safe for concurrent writers), and write-throughs to memdb
// via memSync, which serializes on hashicorp/go-memdb's Txn(true) exclusive
// writer lock — concurrent CreateBook calls cannot race or corrupt state at
// this concurrency.
func ImportMetadata(data map[string]any, store importMetadataStore, validate bool) (int, []error) {
	booksData, ok := data["books"].([]any)
	if !ok {
		return 0, []error{fmt.Errorf("invalid data format: books field missing or invalid")}
	}

	var mu sync.Mutex
	var errs []error
	importCount := 0

	// RunItems's fn signature doesn't carry the item's original index, and
	// the error messages below identify books by their request-payload
	// index — so iterate over indices into booksData rather than the
	// entries themselves.
	indices := make([]int, len(booksData))
	for i := range indices {
		indices[i] = i
	}

	_ = registry.RunItems(context.Background(), inertMetadataReporter{}, indices, func(_ context.Context, i int) error {
		bookData, ok := booksData[i].(map[string]any)
		if !ok {
			mu.Lock()
			errs = append(errs, fmt.Errorf("book %d: invalid book data format", i))
			mu.Unlock()
			return nil
		}

		// Validate if requested
		if validate {
			validationErrors := ValidateMetadata(bookData, DefaultValidationRules())
			if len(validationErrors) > 0 {
				mu.Lock()
				errs = append(errs, fmt.Errorf("book %d: validation failed: %v", i, validationErrors))
				mu.Unlock()
				return nil
			}
		}

		// Create book object
		duration := getIntField(bookData, "duration")
		book := &database.Book{
			Title:          getStringField(bookData, "title"),
			Format:         getStringField(bookData, "format"),
			FilePath:       getStringField(bookData, "file_path"),
			Duration:       &duration,
			AuthorID:       getIntPtrField(bookData, "author_id"),
			SeriesID:       getIntPtrField(bookData, "series_id"),
			SeriesSequence: getIntPtrField(bookData, "series_sequence"),
		}

		// Create or update book
		if _, err := store.CreateBook(book); err != nil {
			mu.Lock()
			if errors.Is(err, database.ErrSeriesNotFound) && book.SeriesID != nil {
				// series_id comes straight from the payload (an export writes
				// only the id, never the series row), so a book whose series
				// was deleted since arrives naming nothing. It is refused on
				// its own, saying which series, and the rest of the payload
				// still imports (the 206 partial result).
				errs = append(errs, fmt.Errorf("book %d: not imported: series_id %d names a series that does not exist: %w", i, *book.SeriesID, err))
			} else {
				errs = append(errs, fmt.Errorf("book %d: failed to import: %w", i, err))
			}
			mu.Unlock()
			return nil
		}

		mu.Lock()
		importCount++
		mu.Unlock()
		return nil
	}, registry.RunItemsOptions{Concurrency: metadataBulkOpConcurrency})

	return importCount, errs
}

// Helper functions for type-safe field extraction
func getStringField(data map[string]any, field string) string {
	if val, ok := data[field].(string); ok {
		return val
	}
	return ""
}

func getIntField(data map[string]any, field string) int {
	if val, ok := data[field].(float64); ok {
		return int(val)
	}
	if val, ok := data[field].(int); ok {
		return val
	}
	return 0
}

func getIntPtrField(data map[string]any, field string) *int {
	if val, ok := data[field].(float64); ok {
		intVal := int(val)
		return &intVal
	}
	if val, ok := data[field].(int); ok {
		return &val
	}
	return nil
}

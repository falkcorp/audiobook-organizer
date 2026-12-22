// file: internal/activity/changelog.go
// guid: 93167949-a587-41e9-8ef9-92d03f86aea6

package activity

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// changelogStore is the narrow slice of database.Store this service uses.
// changelogStore is what this package actually calls, measured by emptying the
// interface and reading the compiler's enumeration: 3 methods. It was a
// pure pass-through of database.* embeds — 42 methods, none of them declared
// here and almost none of them used.
type changelogStore interface {
	GetBookChanges(bookID string) ([]*database.OperationChange, error)
	GetBookChangeHistory(bookID string, limit int) ([]database.MetadataChangeRecord, error)
	GetBookPathHistory(bookID string) ([]database.BookPathChange, error)
}

// ChangeLogEntry represents a single entry in a book's changelog timeline.
type ChangeLogEntry struct {
	Timestamp time.Time      `json:"timestamp"`
	Type      string         `json:"type"` // tag_write, rename, metadata_apply, import, transcode
	Summary   string         `json:"summary"`
	Details   map[string]any `json:"details,omitempty"`
}

// ChangelogService merges history data from multiple sources into a unified changelog.
type ChangelogService struct {
	db changelogStore
}

// NewChangelogService creates a new ChangelogService instance.
func NewChangelogService(db changelogStore) *ChangelogService {
	return &ChangelogService{db: db}
}

// MaxChangelogEntries is the maximum number of entries returned by GetBookChangelog.
const MaxChangelogEntries = 50

// GetBookChangelog returns a merged, time-sorted changelog for the given book.
// It pulls data from book_path_history (renames), metadata_change_history
// (metadata applies/tag writes), and operation_changes (imports/transcodes).
//
// mayRead decides which operation_changes rows the caller may see; a row it
// refuses is left out before the entries are sorted and capped, so a caller
// still gets up to MaxChangelogEntries of what it may read. The HTTP handler
// passes opaccess.Reader.MayReadChange, which keeps a Repairs fixer's rows to
// callers holding the fixer's permissions and rows carrying other users' data
// (listening state and positions) to callers who may manage users. nil
// refuses every operation_changes row: the journal holds other users' data,
// so a caller that names no check gets none of it (the path and metadata
// history are still returned). A caller that may read everything passes a
// function that returns true.
func (svc *ChangelogService) GetBookChangelog(bookID string, mayRead func(*database.OperationChange) bool) ([]ChangeLogEntry, error) {
	if svc.db == nil {
		return nil, fmt.Errorf("database not initialized")
	}

	var entries []ChangeLogEntry

	// 1. Path history → rename entries
	pathHistory, err := svc.db.GetBookPathHistory(bookID)
	if err != nil {
		slog.Warn("changelog GetBookPathHistory", "bookID", bookID, "err", err)
	} else {
		for _, ph := range pathHistory {
			entryType, summary := pathChangeEntry(ph)
			entries = append(entries, ChangeLogEntry{
				Timestamp: ph.CreatedAt,
				Type:      entryType,
				Summary:   summary,
				Details: map[string]any{
					"old_path":    ph.OldPath,
					"new_path":    ph.NewPath,
					"change_type": ph.ChangeType,
				},
			})
		}
	}

	// 2. Metadata change history → metadata_apply and tag_write entries
	// The WHOLE history: the store orders it by field, then time, and
	// applies a limit after that, so a window (it was 100) cut whole fields
	// out of the timeline by name, not by age. The merged timeline below is
	// sorted by time and cut to MaxChangelogEntries, which is the bound.
	metaHistory, err := svc.db.GetBookChangeHistory(bookID, 1<<30)
	if err != nil {
		slog.Warn("changelog GetBookChangeHistory", "bookID", bookID, "err", err)
	} else {
		for _, mh := range metaHistory {
			entryType := "metadata_apply"
			summary := fmt.Sprintf("Metadata applied — %s: %s (%s)", mh.Field, DerefStrDisplay(mh.NewValue), mh.Source)

			switch {
			case mh.ChangeType == database.ChangeTypeSeriesObjectDrop:
				summary = seriesObjectDropSummary(mh)
			case mh.ChangeType == database.ChangeTypeApplyMergeSet:
				summary = "Merged with other copies of the same record"
			case mh.ChangeType == database.ChangeTypeApplyMerge:
				summary = fmt.Sprintf("Merged copies — %s set to %s", mh.Field, DerefStrDisplay(mh.NewValue))
			case mh.ChangeType == "undo" && mh.Field == "apply":
				summary = "Merge with other copies undone"
			case mh.ChangeType == "override" || mh.ChangeType == "clear" || mh.ChangeType == "undo":
				entryType = "tag_write"
				summary = fmt.Sprintf("Tag written — %s set to %s (%s)", mh.Field, DerefStrDisplay(mh.NewValue), mh.ChangeType)
			}

			details := map[string]any{
				"field":       mh.Field,
				"change_type": mh.ChangeType,
				"source":      mh.Source,
			}
			if mh.PreviousValue != nil {
				details["previous_value"] = *mh.PreviousValue
			}
			if mh.NewValue != nil {
				details["new_value"] = *mh.NewValue
			}

			entries = append(entries, ChangeLogEntry{
				Timestamp: mh.ChangedAt,
				Type:      entryType,
				Summary:   summary,
				Details:   details,
			})
		}
	}

	// 3. Operation changes → import and transcode entries
	opChanges, err := svc.db.GetBookChanges(bookID)
	if err != nil {
		slog.Warn("changelog GetBookChanges", "bookID", bookID, "err", err)
	} else {
		for _, oc := range opChanges {
			if oc.Voided {
				continue // a refused write that never happened
			}
			if mayRead == nil || !mayRead(oc) {
				continue
			}
			if undo.IsLedgerOnly(oc) {
				// A Repairs plan record (the decision an apply started from,
				// kept so an interrupted run can be continued) or a refused
				// primary hand-off's note. It changes nothing about the
				// book; it stays visible under the operation's own changes.
				continue
			}
			entryType := "import"
			summary := fmt.Sprintf("Operation change — %s: %s → %s", oc.FieldName, oc.OldValue, oc.NewValue)

			switch oc.ChangeType {
			case undo.ChangeTypeBookPrimaryHandoff:
				entryType = "metadata_apply"
				summary = "Version group handed to another primary"
				if id, ok := undo.HandOffKept(oc); ok {
					summary = fmt.Sprintf("Version group kept %s as its primary", id)
				} else if id, ok := undo.HandOffCrowned(oc); ok && id != "" {
					summary = fmt.Sprintf("Version group primary handed to %s", id)
				}
			case "file_move":
				entryType = "rename"
				summary = fmt.Sprintf("File moved — %s → %s", oc.OldValue, oc.NewValue)
			case "organize_rename":
				entryType = "rename"
				summary = fmt.Sprintf("Organized — %s → %s", oc.OldValue, oc.NewValue)
			case "book_create":
				entryType = "import"
				summary = "Organized version created"
			case "tag_write":
				entryType = "tag_write"
				summary = fmt.Sprintf("Tags written — %s: %s → %s", oc.FieldName, oc.OldValue, oc.NewValue)
			case "metadata_update":
				entryType = "metadata_apply"
				summary = fmt.Sprintf("Metadata updated — %s: %s → %s", oc.FieldName, oc.OldValue, oc.NewValue)
			}

			details := map[string]any{
				"operation_id": oc.OperationID,
				"change_type":  oc.ChangeType,
				"field_name":   oc.FieldName,
				"old_value":    oc.OldValue,
				"new_value":    oc.NewValue,
			}
			if oc.RevertedAt != nil {
				details["reverted_at"] = oc.RevertedAt
			}

			entries = append(entries, ChangeLogEntry{
				Timestamp: oc.CreatedAt,
				Type:      entryType,
				Summary:   summary,
				Details:   details,
			})
		}
	}

	// Sort by timestamp descending (newest first)
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Timestamp.After(entries[j].Timestamp)
	})

	// Limit to MaxChangelogEntries
	if len(entries) > MaxChangelogEntries {
		entries = entries[:MaxChangelogEntries]
	}

	return entries, nil
}

// seriesObjectDropSummary renders a database.ChangeTypeSeriesObjectDrop row:
// the stale embedded series object the store dropped, by name and id, and
// what the row was left with. The generic "Metadata applied" wording would
// read as an apply that set the series to empty.
func seriesObjectDropSummary(mh database.MetadataChangeRecord) string {
	oldName := ""
	if mh.PreviousValue != nil {
		if err := json.Unmarshal([]byte(*mh.PreviousValue), &oldName); err != nil {
			oldName = *mh.PreviousValue
		}
	}
	oldID := "?"
	if mh.PreviousRef != nil && mh.PreviousRef.SeriesID != nil {
		oldID = strconv.Itoa(*mh.PreviousRef.SeriesID)
	}
	linked := "no series id"
	if mh.NewRef != nil && mh.NewRef.SeriesID != nil {
		linked = "series id " + strconv.Itoa(*mh.NewRef.SeriesID)
	}
	return fmt.Sprintf("Stale series object dropped — was %q (series %s); the book keeps %s", oldName, oldID, linked)
}

// pathChangeEntry maps a BookPathChange to a changelog (type, summary) pair.
//
// The change-log frontend (web/src/components/ChangeLog.tsx) only has icons/labels
// for a fixed set of types — rename (📁), import (📦), metadata_apply, tag_write,
// transcode — so this deliberately emits only "import" or "rename" and encodes the
// specific verb in the summary. A "label — detail" em-dash separator matches the
// sibling summaries ("Metadata applied — …").
//
// The historical bug: this loop hardcoded Type "rename" and "Renamed — <old> → <new>"
// for EVERY record, so an import record (OldPath == "", ChangeType "import" written by
// PebbleStore.CreateBook) rendered as "Renamed — → /newpath" — a phantom rename with
// an empty "from". Import records now render as "Imported — /newpath".
func pathChangeEntry(ph database.BookPathChange) (entryType, summary string) {
	// Import records legitimately have no source path (the file was ingested in
	// place, e.g. by the scanner or iTunes importer). Treat any empty-OldPath row
	// as an import regardless of the stored ChangeType.
	if ph.ChangeType == "import" || ph.OldPath == "" {
		return "import", fmt.Sprintf("Imported — %s", ph.NewPath)
	}

	verb := "Moved"
	switch ph.ChangeType {
	case "organize":
		verb = "Organized"
	case "rename":
		verb = "Renamed"
	case "library_copy":
		verb = "Copied to library"
	case "version_swap":
		verb = "Version swapped"
	case "quarantine":
		verb = "Quarantined"
	case "unquarantine":
		verb = "Restored from quarantine"
	case "itunes_path_repair":
		verb = "Path repaired"
	}
	return "rename", fmt.Sprintf("%s — %s → %s", verb, ph.OldPath, ph.NewPath)
}

// DerefStrDisplay safely dereferences a *string, returning "<nil>" for nil pointers (display-oriented).
func DerefStrDisplay(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

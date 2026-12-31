// file: internal/books/store/held_import.go
// guid: c680b635-7144-4970-9125-bd841285c7b9

package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"time"
)

const (
	heldImportPrefix = "held_import:"
	importMemoPrefix = "import_memo:"
)

// The kinds of a HeldNote.
const (
	// HeldDownloading: the files belong to a torrent that is not finished.
	HeldDownloading = "downloading"
	// HeldRecent: written moments ago while the download client did not answer.
	HeldRecent = "recent"
	// HeldUnreadable: neither the tags nor the audio of a new file can be read.
	HeldUnreadable = "unreadable"
	// HeldMissingAudio: part of a file's audio is missing.
	HeldMissingAudio = "missing_audio"
	// HeldMaybeNew: the files look like audio the library has, but may be new.
	HeldMaybeNew = "maybe_new"
	// HeldUnclear: the files could not be given to one book.
	HeldUnclear = "unclear"
	// HeldAudioCheck: a book that is not copied into the library because its audio
	// did not pass the check before organizing.
	HeldAudioCheck = "audio_check"
	// HeldNeedsMetadata: a new book that is not copied into the library because
	// its details are not confirmed (DetailsConfirmed).
	HeldNeedsMetadata = "needs_metadata"
)

// HeldKindWaits reports a kind that settles without anybody's help.
func HeldKindWaits(kind string) bool { return kind == HeldDownloading || kind == HeldRecent }

// HeldNote is one reason files are not in the library.
type HeldNote struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason,omitempty"`
	// Files are the names or paths of the first files; FileCount counts all.
	Files     []string `json:"files,omitempty"`
	FileCount int      `json:"file_count"`
	// Books are the ids of the books the reason names.
	Books []string `json:"books,omitempty"`
}

// HeldImport is what a scan left in one folder for later, or a book organize did
// not copy into the library, and why. It is for people to read; one decision
// uses it: a scan still places a book that waited for its details (NeedsMetadata)
// after the time it has for a new one.
type HeldImport struct {
	// Exactly one of Folder and BookID is set.
	Folder string     `json:"folder,omitempty"`
	BookID string     `json:"book_id,omitempty"`
	Notes  []HeldNote `json:"notes"`
	// Since is when it was first held, LastTried when it was last looked at.
	Since     time.Time `json:"since"`
	LastTried time.Time `json:"last_tried"`
	// DismissedAt is when a person said to stop showing it. It holds while the
	// notes stay the same.
	DismissedAt *time.Time `json:"dismissed_at,omitempty"`
}

// ID is the record's stable id, its key after the prefix.
func (h HeldImport) ID() string {
	if h.BookID != "" {
		return "book:" + h.BookID
	}
	return "folder:" + ScanPendingID(filepath.Clean(h.Folder))
}

// NeedsMetadata reports a book that waits for its details to be confirmed.
func (h HeldImport) NeedsMetadata() bool {
	return h.BookID != "" && slices.ContainsFunc(h.Notes, func(n HeldNote) bool { return n.Kind == HeldNeedsMetadata })
}

// Waits reports that every note settles without anybody's help.
func (h HeldImport) Waits() bool {
	for _, n := range h.Notes {
		if !HeldKindWaits(n.Kind) {
			return false
		}
	}
	return true
}

// HeldImportStore keeps the records, one per folder and one per book.
type HeldImportStore interface {
	// ListHeldImports returns every readable record by ID.
	ListHeldImports(context.Context) (map[string]HeldImport, error)
	// PutHeldImport replaces the record. Since is kept from the one before, and so
	// is DismissedAt when the notes are the same.
	PutHeldImport(context.Context, HeldImport) error
	// DismissHeldImport hides the record until its notes change. It reports
	// whether there is one.
	DismissHeldImport(ctx context.Context, id string, at time.Time) (bool, error)
	DeleteHeldImport(ctx context.Context, id string) error
}

// ImportMemoStore keeps small answers of the import path across a restart, by
// name. A missing one is nil.
type ImportMemoStore interface {
	GetImportMemo(ctx context.Context, name string) ([]byte, error)
	PutImportMemo(ctx context.Context, name string, value []byte) error
}

func (p *PebbleStore) ListHeldImports(ctx context.Context) (map[string]HeldImport, error) {
	out := map[string]HeldImport{}
	cursor := ""
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pairs, next, err := p.ScanPrefixPage(heldImportPrefix, cursor, 1024)
		if err != nil {
			return nil, err
		}
		for _, kv := range pairs {
			var h HeldImport
			if json.Unmarshal(kv.Value, &h) == nil && kv.Key == heldImportPrefix+h.ID() {
				out[h.ID()] = h
			}
		}
		if next == "" {
			return out, nil
		}
		cursor = next
	}
}

func (p *PebbleStore) PutHeldImport(ctx context.Context, h HeldImport) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if (h.BookID == "") == (h.Folder == "") || h.Folder != "" && !filepath.IsAbs(h.Folder) || len(h.Notes) == 0 || h.LastTried.IsZero() {
		return errors.New("incomplete record of held files")
	}
	if h.Folder != "" {
		h.Folder = filepath.Clean(h.Folder)
	}
	h.Since, h.DismissedAt = h.LastTried, nil
	raw, err := p.GetRaw(heldImportPrefix + h.ID())
	if err != nil {
		return err
	}
	var before HeldImport
	if raw != nil && json.Unmarshal(raw, &before) == nil && !before.Since.IsZero() {
		if before.Since.Before(h.Since) {
			h.Since = before.Since
		}
		if sameNotes(before.Notes, h.Notes) {
			h.DismissedAt = before.DismissedAt
		}
	}
	data, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return p.SetRaw(heldImportPrefix+h.ID(), data)
}

// sameNotes reports that two reads of a folder held back the same files for the
// same reasons, in whatever order the workers met them.
func sameNotes(a, b []HeldNote) bool {
	keys := func(notes []HeldNote) []string {
		out := make([]string, len(notes))
		for i, n := range notes {
			n.Files = slices.Sorted(slices.Values(n.Files))
			n.Books = slices.Sorted(slices.Values(n.Books))
			data, _ := json.Marshal(n) //nolint:errcheck // strings and a number always encode
			out[i] = string(data)
		}
		slices.Sort(out)
		return out
	}
	return slices.Equal(keys(a), keys(b))
}

func (p *PebbleStore) DismissHeldImport(ctx context.Context, id string, at time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	raw, err := p.GetRaw(heldImportPrefix + id)
	if err != nil || raw == nil {
		return false, err
	}
	var h HeldImport
	if err := json.Unmarshal(raw, &h); err != nil {
		return false, err
	}
	h.DismissedAt = &at
	data, err := json.Marshal(h)
	if err != nil {
		return false, err
	}
	return true, p.SetRaw(heldImportPrefix+id, data)
}

func (p *PebbleStore) DeleteHeldImport(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.DeleteRaw(heldImportPrefix + id)
}

func (p *PebbleStore) GetImportMemo(ctx context.Context, name string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return p.GetRaw(importMemoPrefix + name)
}

func (p *PebbleStore) PutImportMemo(ctx context.Context, name string, value []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.SetRaw(importMemoPrefix+name, value)
}

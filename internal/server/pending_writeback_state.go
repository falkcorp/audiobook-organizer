// file: internal/server/pending_writeback_state.go
// guid: 45fc3249-28a0-48e6-8748-2718de160f55

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/policy"
	"github.com/falkcorp/mediacore/tasks"
)

const (
	tagWriteStateKey = "tag_writes_state"

	// tagWriteSettle is how long a book must go unedited before its files are
	// written, so edits made one after another end in one write.
	tagWriteSettle = 10 * time.Minute
	// tagWritePlaying is how recently a book was listened to for its files to be
	// left alone: a player reads them in pieces, and a write replaces the file.
	tagWritePlaying = 15 * time.Minute
	// tagWritePause is how long the writer stays off after it stopped itself.
	tagWritePause = 24 * time.Hour
	// tagWriteRetryMax caps the wait of a book that keeps failing.
	tagWriteRetryMax = 7 * 24 * time.Hour
)

// tagWriteRetry is a book the writer could not finish. It is left alone until
// After, unless it was edited again since (Edited is the mark that was tried).
type tagWriteRetry struct {
	Tries  int       `json:"tries"`
	After  time.Time `json:"after"`
	Edited time.Time `json:"edited"`
}

// tagWriteState is what the writer remembers between runs.
type tagWriteState struct {
	// Started: a person started the writer once. Until then it never writes on
	// its own, so an existing library's old edits wait until somebody has
	// decided which books to leave alone (tagWriteHolds).
	Started bool `json:"started,omitempty"`
	// PausedUntil and PausedFor: the writer stopped itself (tagWriteBrake).
	PausedUntil time.Time `json:"paused_until,omitzero"`
	PausedFor   string    `json:"paused_for,omitempty"`
	// UntilDone: a person started the writer, so it goes on outside the
	// maintenance window until nothing is left.
	UntilDone bool                     `json:"until_done,omitempty"`
	Retries   map[string]tagWriteRetry `json:"retries,omitempty"`
}

func (st *tagWriteState) paused(now time.Time) bool { return now.Before(st.PausedUntil) }

// waiting reports whether b must not be tried yet.
func (st *tagWriteState) waiting(b *database.BookCore, now time.Time) bool {
	r, ok := st.Retries[b.ID]
	return ok && now.Before(r.After) && b.MetadataUpdatedAt != nil && !b.MetadataUpdatedAt.After(r.Edited)
}

// unfinished records one more try of b that left its files behind the library.
func (st *tagWriteState) unfinished(id string, edited, now time.Time) {
	r := st.Retries[id]
	if edited.After(r.Edited) {
		r.Tries = 0
	}
	wait := tagWriteRetryMax
	if r.Tries < 3 {
		wait = 24 * time.Hour << r.Tries
	}
	if st.Retries == nil {
		st.Retries = map[string]tagWriteRetry{}
	}
	st.Retries[id] = tagWriteRetry{Tries: r.Tries + 1, After: now.Add(wait), Edited: edited}
}

func readTagWriteSetting(store settingReader, key string, into any) error {
	s, err := store.GetSetting(key)
	if errors.Is(err, database.ErrSettingNotFound) || (err == nil && (s == nil || s.Value == "")) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", key, err)
	}
	if err := json.Unmarshal([]byte(s.Value), into); err != nil {
		return fmt.Errorf("read %s: %w", key, err)
	}
	return nil
}

type settingReader interface {
	GetSetting(key string) (*database.Setting, error)
}

type settingWriter interface {
	settingReader
	SetSetting(key, value, typ string) error
}

func writeTagWriteSetting(store settingWriter, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return store.SetSetting(key, string(raw), "json")
}

func loadTagWriteState(store settingReader) (tagWriteState, error) {
	var st tagWriteState
	return st, readTagWriteSetting(store, tagWriteStateKey, &st)
}

// tagWriteHolds is the books the background writer leaves alone: those with the
// tag policy.TagNoWriteback, which the bulk write-back honours too.
func tagWriteHolds(store interface {
	GetBooksByTag(tag string) ([]string, error)
}) (map[string]bool, error) {
	ids, err := store.GetBooksByTag(policy.TagNoWriteback)
	if err != nil {
		return nil, fmt.Errorf("list books tagged %s: %w", policy.TagNoWriteback, err)
	}
	held := make(map[string]bool, len(ids))
	for _, id := range ids {
		held[id] = true
	}
	return held, nil
}

// tagWriteWindowOpen reports whether the background writer may write now on its
// own: always, when that setting is on, else in the maintenance window.
func tagWriteWindowOpen(now time.Time) bool {
	c := config.Snapshot()
	return c.TagWritesAlways || inMaintenanceWindow(c.Maintenance, now.Hour())
}

// inMaintenanceWindow reports whether hour falls in m's window, which may span
// midnight.
func inMaintenanceWindow(m config.MaintenanceConfig, hour int) bool {
	switch {
	case !m.Enabled:
		return false
	case m.WindowStart < m.WindowEnd:
		return hour >= m.WindowStart && hour < m.WindowEnd
	default:
		return hour >= m.WindowStart || hour < m.WindowEnd
	}
}

// tagWritesAllowed is the schedule's gate: the writer may run now.
func (s *Server) tagWritesAllowed() bool {
	if tagWriteWindowOpen(time.Now()) {
		return true
	}
	store := s.storeForWiring()
	if store == nil {
		return false
	}
	st, err := loadTagWriteState(store)
	return err == nil && st.UntilDone
}

// tagWritesPending is the schedule's idle check: the writer is not paused,
// nothing it must wait for is on, and a book is ready.
func (s *Server) tagWritesPending() (bool, error) {
	head := pendingHead{s}
	books, err := head.PendingBooks()
	if err != nil {
		return false, err
	}
	st, err := head.TagWriteState()
	if err != nil {
		return false, err
	}
	held, err := head.TagWriteHolds()
	if err != nil {
		return false, err
	}
	now := time.Now()
	if !st.Started || st.paused(now) || head.StandAside("") != "" {
		return false, nil
	}
	return len(pickTagWrites(books, held, &st, nil, now, 1)) > 0, nil
}

// tagWriteScanKinds are the runs that read the library's files: the scan's walk,
// the folder batches that do most of its work, one folder's walk and an import.
var tagWriteScanKinds = append(slices.Clone(libraryScanKinds), scanProcessKind, t7KindFor(folderAutoScanOpID), t7KindFor(libraryImportOpID))

// StandAside is why the writer must not write now, or "". runID is the
// writer's own run: a job that waits on it counts, so a writer that has work
// for hours never keeps another job from starting.
func (h pendingHead) StandAside(runID string) string {
	if mfs := h.s.metadataFetchService; mfs != nil && !mfs.ProtectedListLoaded() {
		return "Deluge's list of shared files isn't loaded"
	}
	if h.s.taskClient == nil {
		return ""
	}
	c := h.s.taskClient()
	if c == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), libraryScanProbeTimeout)
	defer cancel()
	// Quiesced too: a scan this run's own hold stopped goes on only once the
	// writer lets go.
	for _, err := range c.Runs(ctx, tasks.RunQuery{Kinds: tagWriteScanKinds, RunFilter: tasks.RunFilter{
		States: []tasks.RunState{tasks.StateQueued, tasks.StateRunning, tasks.StateStopping, tasks.StateInterruptedQuiesced}, Limit: 1,
	}}) {
		if err != nil {
			// Waiting costs two minutes; writing beside a scan is what this prevents.
			coreRunsLog.Warn("tag writer: reading the scan runs failed: %s", logger.SanitizeLogValue(err.Error()))
			return "it could not be checked whether a library scan is on"
		}
		return "a library scan is on"
	}
	if runID == "" {
		return ""
	}
	for r, err := range c.Runs(ctx, tasks.RunQuery{RunFilter: tasks.RunFilter{States: []tasks.RunState{tasks.StateQueued}}}) {
		if err == nil && string(r.BlockedBy) == runID {
			return "another job is waiting"
		}
	}
	return ""
}

func (h pendingHead) TagWriteState() (tagWriteState, error) {
	return loadTagWriteState(h.s.storeForWiring())
}

func (h pendingHead) TagWriteHolds() (map[string]bool, error) {
	return tagWriteHolds(h.s.storeForWiring())
}

func (h pendingHead) Held(id string) (bool, error) {
	return h.s.metadataFetchService.WriteBackHeld(id)
}

func (h pendingHead) SaveTagWriteState(_ context.Context, st tagWriteState) error {
	return writeTagWriteSetting(h.s.storeForWiring(), tagWriteStateKey, st)
}

// WriteSet is the books a write of id may touch: the book and its other copies.
func (h pendingHead) WriteSet(id string) []string { return h.s.applyBookLockSet(id) }

// Playing reports whether anyone listened to one of ids since since.
func (h pendingHead) Playing(ids []string, since time.Time) (bool, error) {
	store := h.s.storeForWiring()
	users, err := store.ListUsers()
	if err != nil {
		return false, fmt.Errorf("list users: %w", err)
	}
	for i := range users {
		for _, id := range ids {
			st, err := store.GetUserBookState(users[i].ID, id)
			if err != nil {
				return false, fmt.Errorf("read listening state of book %s: %w", id, err)
			}
			if st != nil && st.LastActivityAt.After(since) {
				return true, nil
			}
		}
	}
	return false, nil
}

func (h pendingHead) StillPending(id string) (bool, error) {
	b, err := h.s.storeForWiring().GetBookByID(id)
	if err != nil || b == nil {
		return false, err
	}
	core := b.Core()
	return pendingDirty(&core), nil
}

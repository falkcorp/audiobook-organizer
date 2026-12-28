// file: internal/plugins/dedup/lsh_index_build_test.go
// guid: c1cf5590-1bc1-4f88-9031-62333bcb593f

package dedup

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"
	"math/rand"
	"sync"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fingerprint"
)

// synthRawLSH generates a synthetic raw chromaprint for testing.
// Uses a deterministic RNG to produce repeatable results.
func synthRawLSH(seed int64, frames int) []byte {
	rng := rand.New(rand.NewSource(seed))
	raw := make([]byte, frames*4)
	for i := range frames {
		binary.LittleEndian.PutUint32(raw[i*4:], rng.Uint32())
	}
	return raw
}

// mockLSHStore is a test double for LSHIndexStore. It tracks calls to
// PutLSHEntries and HasLSHIndex so the op-level test can assert correct
// behavior without a real PebbleDB instance.
//
// Note: mockLSHStore only needs to satisfy the LSHIndexStore interface
// (used via type assertion inside runLSHIndexBuild), not database.Store.
type mockLSHStore struct {
	files        []database.BookFileCore
	indexedFiles map[string]bool // HasLSHIndex returns true for these IDs
	mu           sync.Mutex      // guards putCalls (written concurrently by RunItems workers)
	putCalls     []string        // fileIDs passed to PutLSHEntries
	flagSet      bool

	// hydrateFiles simulates the raw-Pebble GetBookFiles(bookID) read that
	// the hydrate path uses to obtain the real AcoustIDFingerprint bytes —
	// BookFileCore (from GetAllBookFilesCore) never carries that field at
	// all. Keyed by BookID.
	hydrateFiles map[string][]database.BookFile
	// hydrateErr, when non-nil, makes GetBookFiles fail for every book —
	// simulates a Pebble read error during hydrate.
	hydrateErr error
}

// GetBookFiles simulates the raw-Pebble read used to hydrate the real
// AcoustIDFingerprint bytes for a BookFileCore candidate. A real
// PebbleStore.GetBookFiles never goes through memdb, so it always returns
// full rows — the mock mirrors that by returning hydrateFiles as-is.
func (m *mockLSHStore) GetBookFiles(bookID string) ([]database.BookFile, error) {
	if m.hydrateErr != nil {
		return nil, m.hydrateErr
	}
	return m.hydrateFiles[bookID], nil
}

// database.Store compliance: use nil for the plugin.store field — the
// type assertion path in runLSHIndexBuild casts to LSHIndexStore directly.

func (m *mockLSHStore) GetAllBookFilesCore() ([]database.BookFileCore, error) {
	return m.files, nil
}
func (m *mockLSHStore) HasLSHIndex(id string) bool {
	return m.indexedFiles[id]
}
func (m *mockLSHStore) PutLSHEntries(fileID, _ string, _ []fingerprint.Subprint, _ []byte) error {
	m.mu.Lock()
	m.putCalls = append(m.putCalls, fileID)
	m.mu.Unlock()
	return nil
}
func (m *mockLSHStore) IsLSHIndexBuilt() bool {
	return m.flagSet
}
func (m *mockLSHStore) SetLSHIndexBuilt() error {
	m.flagSet = true
	return nil
}
func (m *mockLSHStore) GetSetting(_ string) (*database.Setting, error) {
	return nil, nil
}
func (m *mockLSHStore) SetSetting(_, _, _ string) error {
	return nil
}

// fakeReporter is a minimal sdk.Reporter that satisfies the interface.
type fakeReporter struct{}

func (f *fakeReporter) UpdateProgress(_, _ int, _ string) error { return nil }
func (f *fakeReporter) Log(_ slog.Level, _ string, _ ...slog.Attr) error {
	return nil
}
func (f *fakeReporter) Logger() *slog.Logger { return slog.Default() }
func (f *fakeReporter) Checkpoint(_ any) error {
	return nil
}
func (f *fakeReporter) IsCanceled() bool { return false }
func (f *fakeReporter) RunPhase(_ context.Context, _ string, fn func(context.Context, taskkit.Reporter) error) error {
	return fn(context.Background(), f)
}
func (f *fakeReporter) Trigger(_ context.Context, _ string, _ any) error { return nil }
func (f *fakeReporter) SetCurrentItem(_ string)                          {}

// pluginWithMockStore creates a Plugin whose store satisfies LSHIndexStore
// via type assertion without needing to implement database.Store. We rely on
// the fact that p.store is a database.Store interface; for tests we can cast
// to any and let the type assertion in runLSHIndexBuild handle it.
//
// The trick: we wrap the mock in a helper type that embeds *database.MockStore
// from the mocks package and overrides only the LSHIndexStore methods — but
// that's heavyweight. Instead, because runLSHIndexBuild does:
//
//	lshStore, ok := p.store.(LSHIndexStore)
//
// …and p.store is just a database.Store interface, we can set p.store to a
// value that satisfies database.Store AND LSHIndexStore. Using mockLSHStoreAdapter
// which embeds a stub database.Store and adds the LSH methods.
type mockLSHStoreAdapter struct {
	database.Store // embed to satisfy the interface; methods we need are on the mock
	inner          *mockLSHStore
}

// Override only the LSHIndexStore methods (plus GetBookFiles, used by the
// hydrate path — it is part of database.BookFileStore/database.Store, not
// LSHIndexStore, but runLSHIndexBuild calls it via p.store directly).
func (a *mockLSHStoreAdapter) GetAllBookFilesCore() ([]database.BookFileCore, error) {
	return a.inner.GetAllBookFilesCore()
}
func (a *mockLSHStoreAdapter) GetBookFiles(bookID string) ([]database.BookFile, error) {
	return a.inner.GetBookFiles(bookID)
}
func (a *mockLSHStoreAdapter) HasLSHIndex(id string) bool {
	return a.inner.HasLSHIndex(id)
}
func (a *mockLSHStoreAdapter) PutLSHEntries(fileID, bookID string, subs []fingerprint.Subprint, bands []byte) error {
	return a.inner.PutLSHEntries(fileID, bookID, subs, bands)
}
func (a *mockLSHStoreAdapter) IsLSHIndexBuilt() bool {
	return a.inner.IsLSHIndexBuilt()
}
func (a *mockLSHStoreAdapter) SetLSHIndexBuilt() error {
	return a.inner.SetLSHIndexBuilt()
}
func (a *mockLSHStoreAdapter) GetSetting(key string) (*database.Setting, error) {
	return a.inner.GetSetting(key)
}
func (a *mockLSHStoreAdapter) SetSetting(k, v, dt string) error {
	return a.inner.SetSetting(k, v, dt)
}

// TestLSHIndexBuild_OpIndexesAllWithFingerprints verifies that the op:
//   - calls PutLSHEntries for files with fingerprints
//   - skips files without a fingerprint
//   - skips files that already have an LSH index entry (resumable)
//   - sets the completion flag on success
func TestLSHIndexBuild_OpIndexesAllWithFingerprints(t *testing.T) {
	fp := synthRawLSH(42, 57600)

	ms := &mockLSHStore{
		files: []database.BookFileCore{
			{ID: "file-1", BookID: "book-1", AcoustIDFingerprintDurationSec: 1800},
			{ID: "file-2", BookID: "book-2", AcoustIDFingerprintDurationSec: 1800},
			{ID: "file-3", BookID: "book-3"}, // no fp (DurationSec==0)
			{ID: "file-4", BookID: "book-4", AcoustIDFingerprintDurationSec: 1800},
		},
		indexedFiles: map[string]bool{
			"file-4": true, // already indexed — should be skipped
		},
		hydrateFiles: map[string][]database.BookFile{
			"book-1": {{ID: "file-1", BookID: "book-1", AcoustIDFingerprint: fp, AcoustIDFPVersion: fingerprint.PrintEncodingVersion}},
			"book-2": {{ID: "file-2", BookID: "book-2", AcoustIDFingerprint: fp, AcoustIDFPVersion: fingerprint.PrintEncodingVersion}},
		},
	}

	// Build a Plugin using the adapter as its store.
	// engine is nil — runLSHIndexBuild doesn't use it (no engine guard in this op).
	p := &chainPlugin{
		Plugin: &Plugin{store: &mockLSHStoreAdapter{inner: ms}},
	}

	err := p.runLSHIndexBuild(context.Background(), json.RawMessage("{}"), &fakeReporter{})
	if err != nil {
		t.Fatalf("runLSHIndexBuild: %v", err)
	}

	// file-1 and file-2 should be indexed; file-3 (no fp) and file-4 (already indexed) skipped.
	indexed := make(map[string]bool)
	for _, id := range ms.putCalls {
		indexed[id] = true
	}
	if !indexed["file-1"] {
		t.Errorf("file-1 not indexed")
	}
	if !indexed["file-2"] {
		t.Errorf("file-2 not indexed")
	}
	if indexed["file-3"] {
		t.Errorf("file-3 (no fingerprint) should NOT be indexed")
	}
	if indexed["file-4"] {
		t.Errorf("file-4 (already indexed) should NOT be re-indexed (skipped by HasLSHIndex)")
	}

	if !ms.flagSet {
		t.Errorf("completion flag not set after successful op run")
	}
}

// TestLSHIndexBuild_OpEmptyLibrary verifies the op exits cleanly on an
// empty store (no panic, correct "nothing to index" path).
func TestLSHIndexBuild_OpEmptyLibrary(t *testing.T) {
	ms := &mockLSHStore{
		files:        nil,
		indexedFiles: map[string]bool{},
	}
	p := &chainPlugin{Plugin: &Plugin{store: &mockLSHStoreAdapter{inner: ms}}}

	err := p.runLSHIndexBuild(context.Background(), json.RawMessage("{}"), &fakeReporter{})
	if err != nil {
		t.Fatalf("runLSHIndexBuild on empty store: %v", err)
	}
	if len(ms.putCalls) != 0 {
		t.Errorf("expected 0 PutLSHEntries calls, got %d", len(ms.putCalls))
	}
}

// TestLSHIndexBuild_OpNonLSHStore verifies a helpful error is returned
// when the plugin's store doesn't implement LSHIndexStore.
func TestLSHIndexBuild_OpNonLSHStore(t *testing.T) {
	// Use a nil store — p.store.(LSHIndexStore) will fail.
	p := &chainPlugin{Plugin: &Plugin{store: nil}}
	err := p.runLSHIndexBuild(context.Background(), json.RawMessage("{}"), &fakeReporter{})
	if err == nil {
		t.Fatal("expected error when store doesn't implement LSHIndexStore, got nil")
	}
}

// TestLSHIndexBuild_EnqueuesFingerRescanForNoFPBooks verifies that books
// whose files lack a fingerprint trigger an acoustid.fingerprint-rescan
// enqueue, and that book IDs are deduplicated (multiple files per book
// produce exactly one entry).
func TestLSHIndexBuild_EnqueuesFingerRescanForNoFPBooks(t *testing.T) {
	fp := synthRawLSH(42, 57600)

	ms := &mockLSHStore{
		files: []database.BookFileCore{
			{ID: "file-1", BookID: "book-has-fp", AcoustIDFingerprintDurationSec: 1800},
			{ID: "file-2", BookID: "book-nofp-a"},
			{ID: "file-3", BookID: "book-nofp-a"}, // same book → deduplicated
			{ID: "file-4", BookID: "book-nofp-b"},
		},
		indexedFiles: map[string]bool{},
		hydrateFiles: map[string][]database.BookFile{
			"book-has-fp": {{ID: "file-1", BookID: "book-has-fp", AcoustIDFingerprint: fp, AcoustIDFPVersion: fingerprint.PrintEncodingVersion}},
		},
	}

	reg := &mockRegistry{}
	p := &chainPlugin{
		Plugin:   &Plugin{store: &mockLSHStoreAdapter{inner: ms}},
		registry: reg,
	}

	if err := p.runLSHIndexBuild(context.Background(), json.RawMessage("{}"), &fakeReporter{}); err != nil {
		t.Fatalf("runLSHIndexBuild: %v", err)
	}

	// Exactly one EnqueueOp call should have been made.
	if len(reg.enqueuedDefs) != 1 {
		t.Fatalf("expected 1 EnqueueOp call, got %d", len(reg.enqueuedDefs))
	}
	if reg.enqueuedDefs[0] != "acoustid.fingerprint-rescan" {
		t.Errorf("expected acoustid.fingerprint-rescan, got %s", reg.enqueuedDefs[0])
	}

	// Params must contain 2 unique book IDs (book-nofp-a deduped).
	params, ok := reg.enqueuedParams[0].(map[string]any)
	if !ok {
		t.Fatalf("params not map[string]any")
	}
	bookIDs, ok := params["book_ids"].([]string)
	if !ok {
		t.Fatalf("book_ids not []string")
	}
	if len(bookIDs) != 2 {
		t.Errorf("expected 2 unique book IDs, got %d: %v", len(bookIDs), bookIDs)
	}
	// file-1 (book-has-fp) must NOT be in the list.
	for _, id := range bookIDs {
		if id == "book-has-fp" {
			t.Errorf("book-has-fp (has fingerprint) should not appear in fingerprint-rescan book_ids")
		}
	}
}

// TestLSHIndexBuild_NoEnqueueWhenAllHaveFingerprints verifies that no
// fingerprint-rescan is enqueued when every file already has a fingerprint.
func TestLSHIndexBuild_NoEnqueueWhenAllHaveFingerprints(t *testing.T) {
	fp := synthRawLSH(7, 57600)

	ms := &mockLSHStore{
		files: []database.BookFileCore{
			{ID: "f1", BookID: "b1", AcoustIDFingerprintDurationSec: 1800},
			{ID: "f2", BookID: "b2", AcoustIDFingerprintDurationSec: 1800},
		},
		indexedFiles: map[string]bool{},
		hydrateFiles: map[string][]database.BookFile{
			"b1": {{ID: "f1", BookID: "b1", AcoustIDFingerprint: fp, AcoustIDFPVersion: fingerprint.PrintEncodingVersion}},
			"b2": {{ID: "f2", BookID: "b2", AcoustIDFingerprint: fp, AcoustIDFPVersion: fingerprint.PrintEncodingVersion}},
		},
	}

	reg := &mockRegistry{}
	p := &chainPlugin{
		Plugin:   &Plugin{store: &mockLSHStoreAdapter{inner: ms}},
		registry: reg,
	}

	if err := p.runLSHIndexBuild(context.Background(), json.RawMessage("{}"), &fakeReporter{}); err != nil {
		t.Fatalf("runLSHIndexBuild: %v", err)
	}

	if len(reg.enqueuedDefs) != 0 {
		t.Errorf("expected no EnqueueOp calls when all files have fingerprints, got %d", len(reg.enqueuedDefs))
	}
}

// TestLSHIndexBuild_SkipsPermanentlyFailedBooksFromEnqueue verifies that books
// whose noFP files are ALL permanently failed (FingerprintFailedAt != nil) are
// NOT enqueued for fingerprint-rescan. This prevents an infinite retry loop for
// structurally impossible files (too short, corrupt, DRM-protected).
//
// A book is only enqueued if at least one of its noFP files has
// FingerprintFailedAt == nil (i.e., was never tried).
func TestLSHIndexBuild_SkipsPermanentlyFailedBooksFromEnqueue(t *testing.T) {
	fp := synthRawLSH(42, 57600)
	now := time.Now()

	ms := &mockLSHStore{
		files: []database.BookFileCore{
			// book-has-fp: has fingerprint → indexed
			{ID: "file-1", BookID: "book-has-fp", AcoustIDFingerprintDurationSec: 1800},
			// book-perm-fail: noFP but ALL files permanently failed → no enqueue
			{ID: "file-2", BookID: "book-perm-fail", FingerprintFailedAt: &now},
			{ID: "file-3", BookID: "book-perm-fail", FingerprintFailedAt: &now},
			// book-never-tried: noFP, never attempted → should be enqueued
			{ID: "file-4", BookID: "book-never-tried"},
		},
		indexedFiles: map[string]bool{},
		hydrateFiles: map[string][]database.BookFile{
			"book-has-fp": {{ID: "file-1", BookID: "book-has-fp", AcoustIDFingerprint: fp, AcoustIDFPVersion: fingerprint.PrintEncodingVersion}},
		},
	}

	reg := &mockRegistry{}
	p := &chainPlugin{
		Plugin:   &Plugin{store: &mockLSHStoreAdapter{inner: ms}},
		registry: reg,
	}

	if err := p.runLSHIndexBuild(context.Background(), json.RawMessage("{}"), &fakeReporter{}); err != nil {
		t.Fatalf("runLSHIndexBuild: %v", err)
	}

	// Exactly one EnqueueOp for the one book with never-tried files.
	if len(reg.enqueuedDefs) != 1 {
		t.Fatalf("expected 1 EnqueueOp call, got %d", len(reg.enqueuedDefs))
	}

	params, ok := reg.enqueuedParams[0].(map[string]any)
	if !ok {
		t.Fatalf("params not map[string]any")
	}
	bookIDs, ok := params["book_ids"].([]string)
	if !ok {
		t.Fatalf("book_ids not []string")
	}
	if len(bookIDs) != 1 {
		t.Errorf("expected 1 book_id (book-never-tried only), got %d: %v", len(bookIDs), bookIDs)
	}
	if len(bookIDs) > 0 && bookIDs[0] != "book-never-tried" {
		t.Errorf("expected book-never-tried, got %s", bookIDs[0])
	}
	// book-perm-fail must not appear in the enqueue list.
	for _, id := range bookIDs {
		if id == "book-perm-fail" {
			t.Errorf("book-perm-fail (all files permanently failed) should not be enqueued")
		}
	}
}

// TestLSHIndexBuild_HydratesMemdbStrippedFingerprint is the regression test
// for the memdb-slim no-op bug: GetAllBookFilesCore (BookFileCore, which
// never carries AcoustIDFingerprint at all) preserves
// AcoustIDFingerprintDurationSec (>0 ⇒ a whole-file fingerprint exists on
// the raw row). Before the fix, the gate was len(AcoustIDFingerprint)==0,
// which is always true for a memdb-slim row, so every such file was silently
// skipped and PutLSHEntries was never called — the op reported success but
// indexed nothing.
//
// This test simulates that shape: file-1 arrives from GetAllBookFilesCore
// with DurationSec>0 (and no fingerprint field to even check), and
// GetBookFiles(bookID) — standing in for the real PebbleStore.GetBookFiles,
// which always reads raw Pebble and is never memdb-stripped — returns the
// same file WITH the real fingerprint bytes. Asserts the hydrate path
// recovers the blob and the file gets indexed.
func TestLSHIndexBuild_HydratesMemdbStrippedFingerprint(t *testing.T) {
	fp := synthRawLSH(99, 57600)

	ms := &mockLSHStore{
		files: []database.BookFileCore{
			// Memdb-slim projection: DurationSec survives, blob is nil'd.
			{ID: "file-1", BookID: "book-1", AcoustIDFingerprintDurationSec: 1800},
		},
		indexedFiles: map[string]bool{},
		hydrateFiles: map[string][]database.BookFile{
			"book-1": {
				{ID: "file-1", BookID: "book-1", AcoustIDFingerprint: fp, AcoustIDFPVersion: fingerprint.PrintEncodingVersion, AcoustIDFingerprintDurationSec: 1800},
			},
		},
	}

	p := &chainPlugin{Plugin: &Plugin{store: &mockLSHStoreAdapter{inner: ms}}}

	if err := p.runLSHIndexBuild(context.Background(), json.RawMessage("{}"), &fakeReporter{}); err != nil {
		t.Fatalf("runLSHIndexBuild: %v", err)
	}

	found := false
	for _, id := range ms.putCalls {
		if id == "file-1" {
			found = true
		}
	}
	if !found {
		t.Errorf("file-1 (memdb-stripped fingerprint) should have been hydrated via GetBookFiles and indexed via PutLSHEntries; got calls=%v", ms.putCalls)
	}
	if !ms.flagSet {
		t.Errorf("completion flag not set after successful op run")
	}
}

// TestLSHIndexBuild_HydrateDataDriftCountsAsErrorNotNoFP verifies that when
// the proxy (AcoustIDFingerprintDurationSec>0) claims a fingerprint exists
// but the hydrate read (GetBookFiles) comes back empty — either because it
// errored or because the raw row genuinely has no blob (data drift) — the
// file is NOT misclassified as "no fingerprint" (which would enqueue a
// pointless acoustid.fingerprint-rescan for a book that actually IS
// fingerprinted). It should be skipped cleanly with no PutLSHEntries call
// and no rescan enqueue.
func TestLSHIndexBuild_HydrateDataDriftCountsAsErrorNotNoFP(t *testing.T) {
	ms := &mockLSHStore{
		files: []database.BookFileCore{
			{ID: "file-1", BookID: "book-1", AcoustIDFingerprintDurationSec: 1800},
		},
		indexedFiles: map[string]bool{},
		hydrateFiles: map[string][]database.BookFile{
			// GetBookFiles "succeeds" but returns no matching file / empty blob.
			"book-1": {},
		},
	}

	reg := &mockRegistry{}
	p := &chainPlugin{Plugin: &Plugin{store: &mockLSHStoreAdapter{inner: ms}}, registry: reg}

	if err := p.runLSHIndexBuild(context.Background(), json.RawMessage("{}"), &fakeReporter{}); err != nil {
		t.Fatalf("runLSHIndexBuild: %v", err)
	}

	if len(ms.putCalls) != 0 {
		t.Errorf("expected no PutLSHEntries calls for a data-drift hydrate miss, got %v", ms.putCalls)
	}
	if len(reg.enqueuedDefs) != 0 {
		t.Errorf("book-1 has a fingerprint per the DurationSec proxy — it must NOT be enqueued for fingerprint-rescan, got %d enqueue(s)", len(reg.enqueuedDefs))
	}
}

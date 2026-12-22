// file: internal/dedup/automatic_merge_audio_guard_test.go
// guid: 877e19f7-0f68-4126-9b44-ccefa9deefa0

package dedup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/audioguard"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
)

// guardBook stores a book with one file row per entry of secs, its path at the
// first row's.
func guardBook(t *testing.T, store database.Store, id, dir string, hashes []string, secs ...int) *database.Book {
	t.Helper()
	total := 0
	for _, s := range secs {
		total += s
	}
	b := &database.Book{ID: id, Title: "Same Title", FilePath: filepath.Join(dir, id+"-0.m4b"), Duration: &total}
	if _, err := store.CreateBook(b); err != nil {
		t.Fatal(err)
	}
	for i, s := range secs {
		if err := store.CreateBookFile(&database.BookFile{BookID: id, FilePath: filepath.Join(dir, fmt.Sprintf("%s-%d.m4b", id, i)),
			FileHash: hashes[i], Duration: database.Secs(s), FileSize: int64(s) * 16000, TrackNumber: i + 1}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.GetBookByID(id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// withoutFiles lets an engine merge test books that have no files on disk, for
// tests about something else than the disk check.
func withoutFiles(de *Engine) {
	de.notOnDisk = func(*database.Book, []database.BookFile) string { return "" }
}

// putOnDisk writes every file b's rows name, at its recorded size (sparse).
func putOnDisk(t *testing.T, store database.Store, ids ...string) {
	t.Helper()
	for _, id := range ids {
		rows, err := store.GetBookFiles(id)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if err := os.WriteFile(r.FilePath, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(r.FilePath, r.FileSize); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// moveAudioOffRecord points the book's own path at a file on disk that no file
// record names, the state thousands of live books were found in.
func moveAudioOffRecord(t *testing.T, store database.Store, id string) *database.Book {
	t.Helper()
	p := filepath.Join(t.TempDir(), "real.m4b")
	if err := os.WriteFile(p, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ModifyBook(id, func(b *database.Book) error { b.FilePath = p; return nil }); err != nil {
		t.Fatal(err)
	}
	b, err := store.GetBookByID(id)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func requireBothLive(t *testing.T, store database.Store, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if b, err := store.GetBookByID(id); err != nil || b == nil || b.IsSoftDeleted() {
			t.Fatalf("book %s was merged away unattended (err %v)", id, err)
		}
	}
}

func pendingCount(t *testing.T, es *database.EmbeddingStore) int {
	t.Helper()
	c, _, err := es.ListCandidates(database.CandidateFilter{EntityType: "book", Status: "pending", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	return len(c)
}

// One shared file is not one shared book: a book whose first chapter is also a
// stray one-chapter book goes to review, not into an unattended merge.
func TestHandleFileHashMatch_OneSharedFileOfManyIsQueued(t *testing.T) {
	engine, store, es := setupRealStoreEngine(t)
	engine.AutoMergeEnabled = true
	whole := guardBook(t, store, "WHOLE", "/lib/w", []string{"h1", "h2", "h3"}, 3600, 3600, 3600)
	piece := guardBook(t, store, "PIECE", "/lib/p", []string{"h1"}, 3600)

	merged, err := engine.handleFileHashMatch(context.Background(), whole, piece, "", fileHashMatch{hash: "h1"})
	if err != nil {
		t.Fatal(err)
	}
	if merged {
		t.Error("merged on one shared file of three")
	}
	requireBothLive(t, store, "WHOLE", "PIECE")
	if n := pendingCount(t, es); n != 1 {
		t.Errorf("%d pending candidates, want the pair queued for review", n)
	}
}

func TestHandleFileHashMatch_UnrecordedAudioIsQueued(t *testing.T) {
	engine, store, es := setupRealStoreEngine(t)
	engine.AutoMergeEnabled = true
	a := guardBook(t, store, "A", "/lib/a", []string{"h1"}, 3600)
	guardBook(t, store, "B", "/lib/b", []string{"h1"}, 3600)
	b := moveAudioOffRecord(t, store, "B")

	merged, err := engine.handleFileHashMatch(context.Background(), a, b, "", fileHashMatch{hash: "h1"})
	if err != nil {
		t.Fatal(err)
	}
	if merged {
		t.Error("merged a book whose audio no record names")
	}
	requireBothLive(t, store, "A", "B")
	if n := pendingCount(t, es); n != 1 {
		t.Errorf("%d pending candidates, want 1", n)
	}
}

// Tier-1 auto-resolve trusted two agreeing signals over the audio itself.
func TestAutoResolveEligible_RefusesOnAudio(t *testing.T) {
	cand := func() database.DedupCandidate {
		return database.DedupCandidate{ID: 1, EntityType: "book", EntityAID: "A", EntityBID: "B",
			Band: unified.BandCertain, Status: "pending",
			ScoreBreakdown: certainBreakdown("A", "B", unified.SigExactFile, unified.SigISBNASIN)}
	}
	t.Run("different runtimes", func(t *testing.T) {
		engine, store, _ := setupRealStoreEngine(t)
		a := guardBook(t, store, "A", "/lib/a", []string{"h1"}, 36000)
		b := guardBook(t, store, "B", "/lib/b", []string{"h2"}, 25000)
		if d := engine.autoResolveEligible(cand(), a, b); d.Eligible {
			t.Errorf("a 10 h and a 7 h book were eligible: %+v", d)
		}
	})
	t.Run("part of a whole", func(t *testing.T) {
		engine, store, _ := setupRealStoreEngine(t)
		a := guardBook(t, store, "A", "/lib/a", []string{"h1", "h2", "h3", "h4"}, 3600, 3600, 3600, 3600)
		b := guardBook(t, store, "B", "/lib/b", []string{"h5"}, 3600)
		if d := engine.autoResolveEligible(cand(), a, b); d.Eligible {
			t.Errorf("one chapter and its book were eligible: %+v", d)
		}
	})
	t.Run("audio on no record", func(t *testing.T) {
		engine, store, _ := setupRealStoreEngine(t)
		a := guardBook(t, store, "A", "/lib/a", []string{"h1"}, 3600)
		guardBook(t, store, "B", "/lib/b", []string{"h2"}, 3600)
		if d := engine.autoResolveEligible(cand(), a, moveAudioOffRecord(t, store, "B")); d.Eligible {
			t.Errorf("a book whose audio no record names was eligible: %+v", d)
		}
	})
	t.Run("control: same runtime", func(t *testing.T) {
		engine, store, _ := setupRealStoreEngine(t)
		a := guardBook(t, store, "A", "/lib/a", []string{"h1"}, 3600)
		b := guardBook(t, store, "B", "/lib/b", []string{"h2"}, 3610)
		if d := engine.autoResolveEligible(cand(), a, b); !d.Eligible {
			t.Errorf("control refused: %+v", d)
		}
	})
}

// A high-confidence LLM verdict is a judgement on titles; it does not merge two
// books whose audio says they differ. The verdict itself still lands.
func TestApplyVerdicts_LLMAutoMergeRefusesOnAudio(t *testing.T) {
	prev := config.AppConfig.Dedup.LLMAutoMergeHighConfidence
	config.SetForTest(func(c *config.Config) { c.Dedup.LLMAutoMergeHighConfidence = true })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.Dedup.LLMAutoMergeHighConfidence = prev }) })
	engine, store, es := setupRealStoreEngine(t)
	guardBook(t, store, "A", "/lib/a", []string{"h1"}, 36000)
	guardBook(t, store, "B", "/lib/b", []string{"h2"}, 25000)
	if err := es.UpsertCandidate(database.DedupCandidate{EntityType: "book", EntityAID: "A", EntityBID: "B", Layer: "embedding", Status: "pending"}); err != nil {
		t.Fatal(err)
	}
	c, _, err := es.ListCandidates(database.CandidateFilter{EntityType: "book", Status: "pending", Limit: 10})
	if err != nil || len(c) != 1 {
		t.Fatalf("candidates = %d, %v", len(c), err)
	}
	engine.ApplyVerdicts([]aitypes.DedupPairVerdict{{Index: 0, IsDuplicate: true, Confidence: "high", Reason: "same title"}},
		map[int]database.DedupCandidate{0: c[0]})
	requireBothLive(t, store, "A", "B")
}

// A split-book source whose audio sits at its own path on no record stays live.
func TestMergeSplitBookCluster_UnrecordedSourceStaysLive(t *testing.T) {
	_, store, _ := setupRealStoreEngine(t)
	guardBook(t, store, "KEEP", "/lib/k", []string{"h1"}, 600)
	guardBook(t, store, "OK", "/lib/ok", []string{"h2"}, 600)
	guardBook(t, store, "LOST", "/lib/l", []string{"h3"}, 600)
	moveAudioOffRecord(t, store, "LOST")
	res, err := mergeSplitBookCluster(store, "KEEP", []string{"OK", "LOST"}, "")
	if err != nil {
		t.Fatal(err)
	}
	requireBothLive(t, store, "KEEP", "LOST")
	if res.MergedSrcCount != 1 || len(res.Errors) == 0 {
		t.Errorf("merged %d, errors %v; want the other source merged and LOST reported", res.MergedSrcCount, res.Errors)
	}
}

// A runtime that is a whole multiple of the other stays in the review queue
// (runtimeGap's note), but most such pairs were not duplicates, so nobody merges
// one unattended.
func TestAudioAgainstMerge_RuntimeMultipleNeedsAPerson(t *testing.T) {
	engine, mock, _ := setupTestEngine(t)
	mock.GetBookFilesFunc = func(string) ([]database.BookFile, error) { return nil, nil }
	a := &database.Book{ID: "a", Duration: new(36000)}
	if why := engine.audioAgainstMerge(a, &database.Book{ID: "b", Duration: new(72000)}); why == "" {
		t.Error("a 10 h and a 20 h book may merge unattended")
	}
	if why := engine.audioAgainstMerge(a, &database.Book{ID: "b", Duration: new(36100)}); why != "" {
		t.Errorf("two 10 h copies were refused: %s", why)
	}
}

// Records that agree are not two copies: 2026-07-18 to 08-26 the hash merge
// retired whole books into rows whose own files were gone, or held other audio
// at the same path.
func TestHandleFileHashMatch_AudioNotOnDiskIsQueued(t *testing.T) {
	for _, c := range []struct {
		name   string
		break_ func(path string) error // applied to one of B's files
		merged bool
	}{
		{"control: both on disk", func(string) error { return nil }, true},
		{"a file is gone", os.Remove, false},
		{"a file has another size", func(p string) error { return os.Truncate(p, 5) }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			engine, store, es := setupRealStoreEngine(t)
			engine.AutoMergeEnabled = true
			engine.notOnDisk = audioguard.NotOnDisk
			dir := t.TempDir()
			a := guardBook(t, store, "A", dir, []string{"h1", "h2"}, 3600, 3600)
			b := guardBook(t, store, "B", dir, []string{"h1", "h2"}, 3600, 3600)
			putOnDisk(t, store, "A", "B")
			if err := c.break_(filepath.Join(dir, "B-1.m4b")); err != nil {
				t.Fatal(err)
			}
			merged, err := engine.handleFileHashMatch(context.Background(), a, b, "", fileHashMatch{hash: "h1"})
			if err != nil {
				t.Fatal(err)
			}
			if merged != c.merged {
				t.Fatalf("merged = %v, want %v", merged, c.merged)
			}
			if !c.merged {
				requireBothLive(t, store, "A", "B")
				if n := pendingCount(t, es); n != 1 {
					t.Errorf("%d pending candidates, want 1", n)
				}
			}
		})
	}
}

// Every unattended merge asks the disk, not only the hash one, and a new engine
// asks it without being told to.
func TestAudioAgainstMerge_ChecksTheDiskByDefault(t *testing.T) {
	_, store, es := setupRealStoreEngine(t)
	engine, err := NewEngine(es, store, nil, nil, nil, unified.DefaultScoreConfig())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	a := guardBook(t, store, "A", dir, []string{"h1"}, 3600)
	b := guardBook(t, store, "B", dir, []string{"h2"}, 3600)
	putOnDisk(t, store, "A", "B")
	if why := engine.audioAgainstMerge(a, b); why != "" {
		t.Fatalf("control refused: %s", why)
	}
	if err := os.Remove(filepath.Join(dir, "A-0.m4b")); err != nil {
		t.Fatal(err)
	}
	if why := engine.audioAgainstMerge(a, b); why == "" {
		t.Error("a book whose file is gone may merge unattended")
	}
}

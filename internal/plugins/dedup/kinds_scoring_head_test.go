// file: internal/plugins/dedup/kinds_scoring_head_test.go
// guid: 15bfcb52-b392-4256-afb9-269fe9422ade

package dedup

import (
	"context"
	"errors"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"
)

// headScoringReads is HEAD's reads for the scoring cores: the main store and the
// embedding store the HEAD bodies read through p.store and p.embeddingStore
// (either may be nil, as at HEAD).
type headScoringReads struct {
	store pluginStore
	emb   *database.EmbeddingStore
}

// LSHIndexBuilt is HEAD's AsCapability probe: p.store is the server's
// search-indexing decorator, which does not carry IsLSHIndexBuilt itself.
func (h headScoringReads) LSHIndexBuilt() (built, available bool) {
	f, ok := database.AsCapability[LSHFlagStore](h.store)
	if !ok {
		return false, false
	}
	return f.IsLSHIndexBuilt(), true
}

// ListCandidates is EmbeddingStore.ListCandidates; a nil embedding store is an
// error, which the callers read as "no count" (HEAD skipped the read).
func (h headScoringReads) ListCandidates(f database.CandidateFilter) ([]database.DedupCandidate, int, error) {
	if h.emb == nil {
		return nil, 0, errors.New("embedding store not available")
	}
	return h.emb.ListCandidates(f)
}

func (h headScoringReads) GetSetting(key string) (*database.Setting, error) {
	return h.store.GetSetting(key)
}

func (h headScoringReads) GetAllBooksCore(limit, offset int) ([]database.BookCore, error) {
	return h.store.GetAllBooksCore(limit, offset)
}

func (h headScoringReads) GetBookByID(id string) (*database.Book, error) {
	return h.store.GetBookByID(id)
}

func (h headScoringReads) GetBookFiles(bookID string) ([]database.BookFile, error) {
	return h.store.GetBookFiles(bookID)
}

func (h headScoringReads) GetBookFileByPath(path string) (*database.BookFile, error) {
	lk, ok := database.AsCapability[database.BookFilePathLookup](h.store)
	if !ok {
		return nil, database.ErrBookFilesAtPathUnavailable
	}
	return lk.GetBookFileByPath(path)
}

func (h headScoringReads) BookFilesAtPath(path string) ([]database.BookFile, error) {
	lk, ok := database.AsCapability[database.BookFilePathLookup](h.store)
	if !ok {
		return nil, database.ErrBookFilesAtPathUnavailable
	}
	return lk.BookFilesAtPath(path)
}

func (h headScoringReads) GetBooksByVersionGroup(groupID string) ([]database.Book, error) {
	return h.store.GetBooksByVersionGroup(groupID)
}

// headScoringWriter is HEAD's writes for the scoring cores: each method calls
// exactly what the HEAD body called.
type headScoringWriter struct{ store pluginStore }

func (h headScoringWriter) SetSetting(key, value, typ string) error {
	return h.store.SetSetting(key, value, typ)
}

func (h headScoringWriter) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	return h.store.ModifyBook(id, fn)
}

func (h headScoringWriter) EnsureSinglePrimary(ctx context.Context, groupID string) error {
	_, err := versionprimary.EnsureSinglePrimary(ctx, h.store, groupID,
		versionprimary.Env{RootDir: libroot.Dir()})
	return err
}

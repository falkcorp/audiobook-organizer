// file: internal/dedup/embed_async_gate_test.go

package dedup

import (
	"context"
	"errors"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	coreai "github.com/falkcorp/mediacore/integrations/ai"
)

// TestEmbedBooksAsync_NoBatchEndpointRefuses locks TOGGLE-2 on the router:
// when no endpoint serving the pinned model takes batches, the submit fails
// with ai.ErrNoCapableEndpoint (callers downgrade to the synchronous path), and
// a books batch that is accepted carries every book that needs a vector.
func TestEmbedBooksAsync_NoBatchEndpointRefuses(t *testing.T) {
	engine, mock, _ := setupTestEngine(t)
	client := newFakeEmbedder("bge-m3")
	engine.embedClient = client
	mock.GetAllBooksFunc = func(int, int) ([]database.Book, error) {
		return []database.Book{{ID: "B1", Title: "The Long Halloween"}, {ID: "B2", Title: "Dark Victory"}}, nil
	}

	client.submitErr = &coreai.NoCapableEndpointError{Capability: "books.embed_text_batch"}
	if _, _, err := engine.EmbedBooksAsync(context.Background()); !errors.Is(err, coreai.ErrNoCapableEndpoint) {
		t.Fatalf("EmbedBooksAsync err = %v, want ai.ErrNoCapableEndpoint", err)
	}

	client.submitErr = nil
	id, n, err := engine.EmbedBooksAsync(context.Background())
	if err != nil || id == "" || n != 2 || len(client.submitted) != 1 || len(client.submitted[0]) != 2 {
		t.Fatalf("EmbedBooksAsync = %q, %d, %v (submitted %v); want one job of both books", id, n, err, client.submitted)
	}
}

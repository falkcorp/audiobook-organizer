// file: internal/dedup/embed_concurrency_test.go
// guid: 4e7a1c93-6b25-4f8d-a0c9-3d5b82e6f17a

package dedup

import (
	"errors"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
	coreai "github.com/falkcorp/mediacore/integrations/ai"
)

// The embed fan-out is sized from the router's capacity for the pinned model
// (3+2 slots across two hosts), not the fixed fallback, so the second host
// gets work; with no capacity (or no client) it is the fallback.
func TestEngine_EmbedConcurrency(t *testing.T) {
	client := newFakeEmbedder("bge-m3")
	client.capacity = 5
	eng, err := NewEngine(nil, nil, client, nil, nil, unified.DefaultScoreConfig())
	if err != nil {
		t.Fatal(err)
	}
	if got := eng.EmbedConcurrency(4); got != 5 {
		t.Fatalf("EmbedConcurrency = %d, want the router's 5", got)
	}
	client.capacity = 0
	if got := eng.EmbedConcurrency(4); got != 4 {
		t.Fatalf("no capacity: EmbedConcurrency = %d, want the fallback 4", got)
	}
	noClient, err := NewEngine(nil, nil, nil, nil, nil, unified.DefaultScoreConfig())
	if err != nil {
		t.Fatal(err)
	}
	if got := noClient.EmbedConcurrency(4); got != 4 {
		t.Fatalf("no embed client: EmbedConcurrency = %d, want 4", got)
	}
}

// EmbedReadiness passes the client's answer through; a nil client is ready.
func TestEngine_EmbedReadiness(t *testing.T) {
	client := newFakeEmbedder("bge-m3")
	client.readiness = &coreai.NoCapableEndpointError{Capability: "books.embed_text"}
	eng, err := NewEngine(nil, nil, client, nil, nil, unified.DefaultScoreConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.EmbedReadiness(); !errors.Is(err, coreai.ErrNoCapableEndpoint) {
		t.Fatalf("no endpoint serves the model: err = %v, want ErrNoCapableEndpoint", err)
	}
	noClient, err := NewEngine(nil, nil, nil, nil, nil, unified.DefaultScoreConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := noClient.EmbedReadiness(); err != nil {
		t.Fatalf("no embed client: %v", err)
	}
}

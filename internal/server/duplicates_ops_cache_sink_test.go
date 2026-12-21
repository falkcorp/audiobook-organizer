// file: internal/server/duplicates_ops_cache_sink_test.go
// guid: c40ad336-7e70-4bdc-8fbf-29e023cf951f

package server

import (
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/cache"
)

// The native scan kinds hand the cores s.dedupCacheSink(). A server without a
// cache must give a nil interface (not a typed-nil pointer the cores would call),
// and a server with one must give that cache, so a native scan fills the list
// GET /authors/duplicates serves.
func TestDedupCacheSink(t *testing.T) {
	if got := (&Server{}).dedupCacheSink(); got != nil {
		t.Fatalf("no cache: got %#v, want nil interface", got)
	}

	c := cache.NewWithLimit[gin.H]("dedup-test", time.Hour, 10)
	s := &Server{dedupCache: c}
	sink := s.dedupCacheSink()
	if sink == nil {
		t.Fatal("with cache: got nil sink")
	}
	sink.Set("author-duplicates", gin.H{"count": 3})
	got, ok := c.Get("author-duplicates")
	if !ok || got["count"] != 3 {
		t.Fatalf("sink did not write the server cache: %v %v", got, ok)
	}
}

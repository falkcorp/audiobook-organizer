// file: internal/outcomes/sanitize_test.go
// version: 1.0.0
// guid: d19e4a62-7b35-4f08-a6c1-5e2b8f03c947
// last-edited: 2026-11-29

package outcomes

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fixtureRoot = "/srv/gotham/Wayne Manor Library"

func TestSanitizeDetail(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"path to base", "open /srv/gotham/Wayne Manor Library/Bruce Wayne/Batcave.m4b: no such file", "open Batcave.m4b: no such file"},
		{"root with a space", "stat " + fixtureRoot + ": permission denied", "stat <library>: permission denied"},
		{"windows path", `write C:\Users\alfred\Batcave.m4b failed`, "write Batcave.m4b failed"},
		{"url", "GET https://api.example.test/v1/books?key=SECRET failed: 403", "GET <url> failed: 403"},
		{"ip and port", "dial tcp 192.0.2.7:443: i/o timeout", "dial tcp <host>: i/o timeout"},
		{"host and port", "dial tcp gotham.example.test:8443: refused", "dial tcp <host>: refused"},
		{"control characters", "a\x00b\x1b[31mc\nd", "ab[31mc d"},
		{"and/or is not a path", "disk and/or quota", "disk and/or quota"},
		{"trailing punctuation", "cannot open /var/lib/x/Joker.m4b.", "cannot open Joker.m4b."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, SanitizeDetail(c.in, fixtureRoot))
		})
	}
	long := SanitizeDetail(strings.Repeat("x", 5*MaxDetailLen))
	assert.LessOrEqual(t, len(long), MaxDetailLen)
}

// A stored Detail never contains the library root, whatever the emit point
// passed: the scrub happens in Record, the only way in.
func TestRecordStoresNoRootPath(t *testing.T) {
	be := newMem()
	l := New(be, WithRedactRoots(func() []string { return []string{fixtureRoot} }))
	require.NoError(t, l.Record(context.Background(), Entry{
		BookID: "b1", Stage: StageTagWrite, Result: ResultFailed, Reason: ReasonWriteError,
		At:     time.Now(),
		Detail: "write " + fixtureRoot + "/Bruce Wayne/Batcave.m4b: disk full via https://192.0.2.7/x",
	}))
	got, err := l.Failures("b1", StageTagWrite, 10)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.NotContains(t, got[0].Detail, "/srv")
	assert.NotContains(t, got[0].Detail, "Wayne Manor")
	assert.NotContains(t, got[0].Detail, "192.0.2.7")
	assert.Contains(t, got[0].Detail, "Batcave.m4b: disk full")
}

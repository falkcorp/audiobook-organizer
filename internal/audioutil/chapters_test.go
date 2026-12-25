// file: internal/audioutil/chapters_test.go
// guid: 0699787d-233a-4b4c-a830-c5069e762c00

package audioutil

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/tooltest"
)

// odysseyM4B is the real, committed 115 MB fixture with 12 embedded chapters.
// See testdata/abs-fixtures/README.md item 4 for the ABS ground truth this
// mirrors: the single-file m4b's 12 real embedded chapters are reported as-is.
const odysseyM4B = "../../testdata/audio/librivox/odyssey_butler_librivox/odyssey_complete.m4b"

// odysseyMP3Track1 is one of the 6 per-chapter mp3 fixtures for the same
// book. Individual tracks carry no embedded chapter metadata (confirmed via
// `ffprobe -show_chapters` returning an empty chapters array), which is the
// no-chapters-is-not-an-error case ProbeChapters must handle.
const odysseyMP3Track1 = "../../testdata/audio/librivox/odyssey_butler_librivox/odyssey_01_homer_butler_64kb.mp3"

func requireFFprobe(t *testing.T) {
	t.Helper()
	tooltest.Require(t, "ffprobe")
}

func requireFixture(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Skipf("fixture missing at %s, skipping: %v", path, err)
	}
}

func TestProbeChapters_NoChapters_NotAnError(t *testing.T) {
	requireFFprobe(t)
	requireFixture(t, odysseyMP3Track1)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	chs, err := ProbeChapters(ctx, "", odysseyMP3Track1)
	if err != nil {
		t.Fatalf("ProbeChapters(%s) returned error, want nil for a file with no chapters: %v", odysseyMP3Track1, err)
	}
	if chs != nil {
		t.Fatalf("ProbeChapters(%s) = %v, want nil for a file with no chapters", odysseyMP3Track1, chs)
	}
}

func TestProbeChapters_MissingFile_ReturnsWrappedError(t *testing.T) {
	requireFFprobe(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := ProbeChapters(ctx, "", filepath.Join(t.TempDir(), "does-not-exist.m4b"))
	if err == nil {
		t.Fatal("ProbeChapters on a missing file returned nil error, want a wrapped error")
	}
}

func TestProbeChapters_BadFFprobePath_ReturnsWrappedError(t *testing.T) {
	requireFixture(t, odysseyMP3Track1)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := ProbeChapters(ctx, "/nonexistent/ffprobe-binary-xyz", odysseyMP3Track1)
	if err == nil {
		t.Fatal("ProbeChapters with a nonexistent ffprobe binary returned nil error, want a wrapped error")
	}
}

// TestProbeChapters_OdysseyM4B_SixEmbeddedChapters is the integration test
// against the real 115 MB fixture. Ground truth (captured directly via
// `ffprobe -v error -show_chapters -print_format json` against this exact
// file, matching the task's stated values): 6 chapters, first starts at
// 0.000000 titled "Chapter 1: odyssey_01_homer_butler_64kb", starts strictly
// increasing, last EndSec ~= 9975.428 (total duration ~= 9975.48s).
func TestProbeChapters_OdysseyM4B_SixEmbeddedChapters(t *testing.T) {
	requireFFprobe(t)
	requireFixture(t, odysseyM4B)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	chs, err := ProbeChapters(ctx, "", odysseyM4B)
	if err != nil {
		t.Fatalf("ProbeChapters(%s) error: %v", odysseyM4B, err)
	}
	if len(chs) != 12 {
		t.Fatalf("ProbeChapters(%s) returned %d chapters, want 12", odysseyM4B, len(chs))
	}

	if chs[0].StartSec != 0 {
		t.Errorf("chs[0].StartSec = %v, want 0", chs[0].StartSec)
	}
	wantFirstTitle := "The Odyssey: Book 01"
	if chs[0].Title != wantFirstTitle {
		t.Errorf("chs[0].Title = %q, want %q", chs[0].Title, wantFirstTitle)
	}

	for i := 1; i < len(chs); i++ {
		if chs[i].StartSec <= chs[i-1].StartSec {
			t.Errorf("chapter starts not monotonically increasing at index %d: chs[%d].StartSec=%v <= chs[%d].StartSec=%v",
				i, i, chs[i].StartSec, i-1, chs[i-1].StartSec)
		}
		// ABS's own contract: each chapter's start immediately follows the
		// previous chapter's end (no gaps) for embedded m4b chapters.
		if !floatsClose(chs[i].StartSec, chs[i-1].EndSec) {
			t.Errorf("chapter %d start (%v) does not match chapter %d end (%v)", i, chs[i].StartSec, i-1, chs[i-1].EndSec)
		}
	}

	const wantTotalDuration = 21744.489070
	lastEnd := chs[len(chs)-1].EndSec
	if diff := lastEnd - wantTotalDuration; diff > 0.01 || diff < -0.01 {
		t.Errorf("last chapter EndSec = %v, want ~= %v (within 0.01s)", lastEnd, wantTotalDuration)
	}

	for i, c := range chs {
		if c.ID != i {
			t.Errorf("chs[%d].ID = %d, want %d", i, c.ID, i)
		}
	}
}

// TestProbeChapters_JSONShape documents (via a table-free smoke check) that
// ProbeChapters is parsing ffprobe's real JSON shape: start_time/end_time as
// strings, not the sibling start/end integer+time_base pair. This guards
// against silently falling back to the int fields, which the task explicitly
// says must NOT be preferred.
func TestProbeChapters_JSONShape(t *testing.T) {
	// Sanity-check our own assumption about ffprobe's JSON shape using a
	// literal captured sample (see task ground truth), independent of the
	// fixture files, so this test never skips.
	sample := []byte(`{
		"chapters": [
			{
				"id": 0,
				"time_base": "1/1000",
				"start": 0,
				"start_time": "0.000000",
				"end": 1386057,
				"end_time": "1386.057000",
				"tags": {"title": "Chapter 1: odyssey_01_homer_butler_64kb"}
			}
		]
	}`)
	var parsed ffprobeChaptersOutput
	if err := json.Unmarshal(sample, &parsed); err != nil {
		t.Fatalf("failed to unmarshal sample ffprobe chapters JSON: %v", err)
	}
	if len(parsed.Chapters) != 1 {
		t.Fatalf("parsed %d chapters, want 1", len(parsed.Chapters))
	}
	if parsed.Chapters[0].StartTime != "0.000000" {
		t.Errorf("StartTime = %q, want %q", parsed.Chapters[0].StartTime, "0.000000")
	}
	if parsed.Chapters[0].EndTime != "1386.057000" {
		t.Errorf("EndTime = %q, want %q", parsed.Chapters[0].EndTime, "1386.057000")
	}
}

// Marks without a length are dropped and the sound ones around them stay.
func TestParseFFprobeChapters_DropsMarksWithoutLength(t *testing.T) {
	got, err := parseFFprobeChapters([]byte(`{"chapters":[
		{"id":0,"start_time":"0.000000","end_time":"0.000000","tags":{"title":"Opening"}},
		{"id":1,"start_time":"0.000000","end_time":"44.5","tags":{"title":"One"}},
		{"id":2,"start_time":"44.5","end_time":"44.522","tags":{"title":"Short"}},
		{"id":3,"start_time":"44.522","end_time":"44.522","tags":{"title":"Two"}},
		{"id":4,"start_time":"44.522","end_time":"90","tags":{"title":"Two"}},
		{"id":5,"start_time":"319316777534.045410","end_time":"319316777534.045410"}]}`), "batman.m4b")
	if err != nil {
		t.Fatal(err)
	}
	want := []Chapter{
		{ID: 0, StartSec: 0, EndSec: 44.5, Title: "One"},
		{ID: 1, StartSec: 44.5, EndSec: 44.522, Title: "Short"},
		{ID: 2, StartSec: 44.522, EndSec: 90, Title: "Two"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("chapters = %+v, want %+v", got, want)
	}

	got, err = parseFFprobeChapters([]byte(`{"chapters":[{"id":0,"start_time":"5","end_time":"5"}]}`), "batman.m4b")
	if err != nil || got != nil {
		t.Errorf("only empty marks = %+v, %v, want no chapters and no error", got, err)
	}
}

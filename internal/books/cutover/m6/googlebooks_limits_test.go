// file: internal/books/cutover/m6/googlebooks_limits_test.go
// guid: 8d543c2d-2f8c-4cf2-b5c7-f86b2582510b

package m6_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/m6"
)

// dailyOf is the stored daily quota of inst, nil when it sets none.
func dailyOf(inst map[string]any) map[string]any {
	lim, _ := inst["limits"].(map[string]any)
	d, _ := lim["daily"].(map[string]any)
	return d
}

// TestGoogleBooksLimits_CarriedIntoTheInstance (F7-09 R32): after the flip core's
// gate counts the Google Books quota by the google-books instance's
// Limits.Daily, and nothing reads google_books_daily_limit and its siblings, so
// M6 carries HEAD's values, resolved as HEAD's GoogleBooksBudgetLimits did, with
// HEAD's quota day (midnight Pacific). Unset, the adapter's own defaults (HEAD's
// 1,000 and 800) apply and M6 writes no override.
func TestGoogleBooksLimits_CarriedIntoTheInstance(t *testing.T) {
	for _, c := range []struct {
		name          string
		in            m6.GoogleBooksLimits
		total, bg     float64
		none          bool
		reportedTotal string
	}{
		{name: "unset", none: true},
		{name: "total and background", in: m6.GoogleBooksLimits{Daily: 5000, Background: 4000}, total: 5000, bg: 4000},
		{name: "total only keeps HEAD's background default", in: m6.GoogleBooksLimits{Daily: 2000}, total: 2000, bg: 800},
		{name: "background above total is capped", in: m6.GoogleBooksLimits{Daily: 500, Background: 900}, total: 500, bg: 500},
		{name: "legacy fallback lowers an unset background", in: m6.GoogleBooksLimits{Fallback: 300}, total: 1000, bg: 300},
		{name: "legacy fallback ignored beside a set background", in: m6.GoogleBooksLimits{Background: 600, Fallback: 300}, total: 1000, bg: 600},
		// A negative value refused every lookup at HEAD: total 0 (the stored
		// form omits a zero, so the decoded row has no total).
		{name: "negative total refuses", in: m6.GoogleBooksLimits{Daily: -1}, total: 0, bg: 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, s := runFixture(t, func(r *rig) { r.googleBooks = c.in })
			inst, ok := instances(t, s)["metadata/google-books"]
			if !ok {
				t.Fatal("the fixture's metadata/google-books is missing")
			}
			d := dailyOf(inst)
			if c.none {
				if d != nil {
					t.Errorf("daily = %v with nothing set, want none (the adapter's defaults apply)", d)
				}
				if reportHas(r, "note", "metadata/google-books", "daily limits carried") {
					t.Error("a carry was reported with nothing set")
				}
				return
			}
			if d == nil {
				t.Fatalf("no daily quota on %v", inst)
			}
			total, _ := d["total"].(float64)
			bg, _ := d["background"].(float64)
			if total != c.total || bg != c.bg {
				t.Errorf("daily = total %v background %v, want %v and %v", total, bg, c.total, c.bg)
			}
			if z, _ := d["zone"].(string); z != "America/Los_Angeles" {
				t.Errorf("zone = %q, want HEAD's quota day, America/Los_Angeles", z)
			}
			if !reportHas(r, "note", "metadata/google-books", "daily limits carried") {
				t.Error("the carry was not reported")
			}
			// Only google-books has the counter.
			for ref, other := range instances(t, s) {
				if ref != "metadata/google-books" && dailyOf(other) != nil {
					t.Errorf("%s got a daily quota", ref)
				}
			}
		})
	}
}

// TestGoogleBooksLimits_UnreadableFailsTheStep: a guess would either drop the
// owner's quota or invent one, so a failed read stops the step.
func TestGoogleBooksLimits_UnreadableFailsTheStep(t *testing.T) {
	r := newRig(t, withRows(headRows(t)), func(r *rig) { r.googleBooksErr = errors.New("the config store is down") })
	if _, err := r.run(t); err == nil || !strings.Contains(err.Error(), "Google Books daily limits") {
		t.Fatalf("run = %v, want the read failure", err)
	}
}

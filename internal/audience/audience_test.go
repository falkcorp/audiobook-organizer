// file: internal/audience/audience_test.go
// guid: 5c435f99-65b6-4fb7-8c4f-d4467fd22840

package audience_test

import (
	"context"
	"slices"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestFor(t *testing.T) {
	for _, tc := range []struct {
		seesHidden, showExplicit bool
		want                     audience.Audience
	}{
		{false, false, audience.Clean},
		{false, true, audience.Explicit},
		{true, false, audience.Everything},
		{true, true, audience.Everything},
	} {
		if got := audience.For(tc.seesHidden, tc.showExplicit); got != tc.want {
			t.Errorf("For(%v, %v) = %v, want %v", tc.seesHidden, tc.showExplicit, got, tc.want)
		}
	}
}

// The zero value must be the narrowest audience: a path that forgets to
// resolve the caller shows less, never more.
func TestZeroValueIsClean(t *testing.T) {
	var a audience.Audience
	if a != audience.Clean {
		t.Fatalf("zero Audience = %v, want clean", a)
	}
}

// Allows and Apply are the same rule: one for a row in hand, one handed to
// the store. Checked against every combination of the two flags.
func TestAllowsAgreesWithApply(t *testing.T) {
	yes, no := true, false
	auds := append(slices.Clone(audience.All), audience.Clean.WithViewer("u1"), audience.Explicit.WithViewer("u1"))
	for _, a := range auds {
		for _, explicit := range []*bool{nil, &no, &yes} {
			for _, hidden := range []bool{false, true} {
				for _, shared := range [][]string{nil, {"u1"}, {"u2"}} {
					b := &database.Book{ID: "b", Explicit: explicit, HiddenFromOthers: hidden, SharedWith: shared}
					f := a.Apply(database.BookSummaryFilter{})
					if got, want := a.Allows(b), f.Matches(b); got != want {
						t.Errorf("%v: Allows=%v but Apply/Matches=%v for explicit=%v hidden=%v shared=%v",
							a, got, want, explicit, hidden, shared)
					}
				}
			}
		}
	}
}

func TestRule(t *testing.T) {
	yes := true
	plain := &database.Book{ID: "p"}
	explicit := &database.Book{ID: "e", Explicit: &yes}
	hidden := &database.Book{ID: "h", HiddenFromOthers: true}
	hiddenExplicit := &database.Book{ID: "he", HiddenFromOthers: true, Explicit: &yes}
	for _, tc := range []struct {
		a    audience.Audience
		b    *database.Book
		want bool
	}{
		{audience.Clean, plain, true},
		{audience.Clean, explicit, false},
		{audience.Clean, hidden, false},
		{audience.Explicit, explicit, true},
		{audience.Explicit, hidden, false},
		{audience.Explicit, hiddenExplicit, false},
		{audience.Everything, hiddenExplicit, true},
		{audience.Everything, nil, false},
	} {
		if got := tc.a.Allows(tc.b); got != tc.want {
			t.Errorf("%v.Allows(%+v) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

type prefs map[string]string

func (p prefs) GetUserPreferenceForUser(userID, key string) (*database.UserPreferenceKV, error) {
	v, ok := p[userID+"/"+key]
	if !ok {
		return nil, nil
	}
	return &database.UserPreferenceKV{Value: v}, nil
}

func (p prefs) SetUserPreferenceForUser(userID, key, value string) error {
	p[userID+"/"+key] = value
	return nil
}

func TestShowsExplicitOrUnsetRoundTrip(t *testing.T) {
	p := prefs{}
	if on, err := audience.ShowsExplicitOrUnset(p, "u"); err != nil || !on {
		t.Fatalf("unset preference = %v, %v; want true, nil", on, err)
	}
	if err := audience.SetShowsExplicit(p, "u", false); err != nil {
		t.Fatal(err)
	}
	if on, _ := audience.ShowsExplicitOrUnset(p, "u"); on {
		t.Fatal("preference set false reads true")
	}
	if err := audience.SetShowsExplicit(p, "u", true); err != nil {
		t.Fatal(err)
	}
	if on, _ := audience.ShowsExplicitOrUnset(p, "u"); !on {
		t.Fatal("preference set true reads false")
	}
	p["u/"+audience.PrefShowExplicit] = "garbage"
	if on, _ := audience.ShowsExplicitOrUnset(p, "u"); on {
		t.Fatal("an unparsable preference reads as opted in")
	}
	if on, _ := audience.ShowsExplicitOrUnset(nil, "u"); on {
		t.Fatal("no preference store reads as opted in")
	}
}

func TestFromContext(t *testing.T) {
	if got := audience.FromContext(context.Background()); got != audience.Clean {
		t.Fatalf("no resolver: got %s, want clean", got)
	}
	calls := 0
	ctx := audience.WithResolver(context.Background(), func() audience.Audience { calls++; return audience.Everything })
	for range 3 {
		if got := audience.FromContext(ctx); got != audience.Everything {
			t.Fatalf("got %s, want everything", got)
		}
	}
	if calls != 1 {
		t.Fatalf("resolver ran %d times, want 1", calls)
	}
}

// The owner's example (2026-12-21): user A sees books 1 and 3, user B sees 2
// and 3, user C sees all three, and nobody else sees any of them. A share
// widens only that one user's view.
func TestSharesWidenOnlyTheirViewer(t *testing.T) {
	yes := true
	b1 := &database.Book{ID: "1", HiddenFromOthers: true, SharedWith: []string{"a", "c"}}
	b2 := &database.Book{ID: "2", Explicit: &yes, SharedWith: []string{"b", "c"}}
	b3 := &database.Book{ID: "3", HiddenFromOthers: true, Explicit: &yes, SharedWith: []string{"a", "b", "c"}}
	books := []*database.Book{b1, b2, b3}
	want := map[string][]string{"a": {"1", "3"}, "b": {"2", "3"}, "c": {"1", "2", "3"}, "nobody": nil}
	for user, ids := range want {
		for _, class := range []audience.Audience{audience.Clean, audience.Explicit} {
			a := class.WithViewer(user)
			var got []string
			for _, b := range books {
				if a.Allows(b) {
					got = append(got, b.ID)
				}
			}
			// An explicit-class viewer also sees the explicit, unhidden book 2.
			exp := slices.Clone(ids)
			if class == audience.Explicit && !slices.Contains(exp, "2") {
				exp = append(exp, "2")
				slices.Sort(exp)
			}
			if !slices.Equal(got, exp) {
				t.Errorf("%s: sees %v, want %v", a, got, exp)
			}
		}
	}
}

// The owner's audience never takes a viewer: it already sees everything and
// must keep sharing the one owner cache.
func TestWithViewerLeavesOwnerAlone(t *testing.T) {
	if got := audience.Everything.WithViewer("u"); got != audience.Everything {
		t.Fatalf("Everything.WithViewer = %v", got)
	}
	if got := audience.Clean.WithViewer(""); got != audience.Clean {
		t.Fatalf("Clean.WithViewer(\"\") = %v", got)
	}
	if audience.Clean.WithViewer("u").String() == audience.Clean.String() {
		t.Fatal("a viewer audience must not share the class cache key")
	}
}

type shareStore []database.Book

func (s shareStore) GetAllBookSummariesFiltered(_, _ int, f database.BookSummaryFilter) ([]database.BookSummary, error) {
	var out []database.BookSummary
	for i := range s {
		if f.Predicate == nil || f.Predicate(&s[i]) {
			out = append(out, database.BookSummary{ID: s[i].ID})
		}
	}
	return out, nil
}

func (shareStore) HonorsEveryBookSummaryFilter() {}

func TestWithShares(t *testing.T) {
	audience.ForgetShares()
	t.Cleanup(audience.ForgetShares)
	st := shareStore{{ID: "1", HiddenFromOthers: true, SharedWith: []string{"a"}}, {ID: "2"}}
	if got := audience.Clean.WithShares(st, "a"); got != audience.Clean.WithViewer("a") {
		t.Errorf("user with a share: %v", got)
	}
	if got := audience.Clean.WithShares(st, "b"); got != audience.Clean {
		t.Errorf("user without shares must keep the class audience: %v", got)
	}
	if got := audience.Clean.WithShares(struct{}{}, "a"); got != audience.Clean {
		t.Errorf("unreadable share index must fail closed: %v", got)
	}
}

// Owner's rule (2026-12-21): explicit books need the owner's allow; the
// user's own switch, unset by default, can then only turn them off.
func TestSeesExplicitNeedsTheOwnersAllow(t *testing.T) {
	p := prefs{}
	p["u/"+audience.PrefShowExplicit] = "true"
	if on, _ := audience.SeesExplicit(p, "u"); on {
		t.Fatal("a user's own opt-in without the owner's allow shows explicit books")
	}
	if err := audience.SetExplicitAllowed(p, "v", true); err != nil {
		t.Fatal(err)
	}
	if on, _ := audience.SeesExplicit(p, "v"); !on {
		t.Fatal("an allowed user with no switch set should see explicit books")
	}
	_ = audience.SetShowsExplicit(p, "v", false)
	if on, _ := audience.SeesExplicit(p, "v"); on {
		t.Fatal("an allowed user who turned explicit off still sees it")
	}
}

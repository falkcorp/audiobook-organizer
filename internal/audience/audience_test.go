// file: internal/audience/audience_test.go
// guid: 5c435f99-65b6-4fb7-8c4f-d4467fd22840

package audience_test

import (
	"context"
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
	for _, a := range audience.All {
		for _, explicit := range []*bool{nil, &no, &yes} {
			for _, hidden := range []bool{false, true} {
				b := &database.Book{ID: "b", Explicit: explicit, HiddenFromOthers: hidden}
				f := a.Apply(database.BookSummaryFilter{})
				if got, want := a.Allows(b), f.Matches(b); got != want {
					t.Errorf("%v: Allows=%v but Apply/Matches=%v for explicit=%v hidden=%v",
						a, got, want, explicit, hidden)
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

func TestShowsExplicitRoundTrip(t *testing.T) {
	p := prefs{}
	if on, err := audience.ShowsExplicit(p, "u"); err != nil || on {
		t.Fatalf("unset preference = %v, %v; want false, nil", on, err)
	}
	if err := audience.SetShowsExplicit(p, "u", true); err != nil {
		t.Fatal(err)
	}
	if on, _ := audience.ShowsExplicit(p, "u"); !on {
		t.Fatal("preference set true reads false")
	}
	p["u/"+audience.PrefShowExplicit] = "garbage"
	if on, _ := audience.ShowsExplicit(p, "u"); on {
		t.Fatal("an unparsable preference reads as opted in")
	}
	if on, _ := audience.ShowsExplicit(nil, "u"); on {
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

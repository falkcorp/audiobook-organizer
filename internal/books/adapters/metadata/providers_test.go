// file: internal/books/adapters/metadata/providers_test.go
// guid: ff005aab-9fcb-4513-9436-0bf527245f15

package metadata

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/integrations"

	headmeta "github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

func prioritized(r integrations.StoredInstance, p int) integrations.StoredInstance {
	r.Config.Priority = p
	return r
}

// The chain metafetch walks is the enabled instances by priority, each
// reporting its instance ID as ProviderID and HEAD's display name as Name: the
// candidate-fetch fallback plan keys by the first and the fetch cache by the
// second (metafetch.ActiveSourceNamesByID), so a mismatch would ask Google
// Books for every book outside the plan, or orphan every cached answer.
func TestProviders_ChainIsEnabledInstancesByPriorityWithHEADNames(t *testing.T) {
	rt := newRoute(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) })
	disabled := prioritized(row("wikipedia", nil), 0)
	disabled.Config.Enabled = false
	reg := load(t, rt.outbound(), memSecrets{},
		prioritized(row("google-books", nil), 3), prioritized(row("audible", nil), 1),
		prioritized(row("openlibrary", nil), 2), prioritized(row("audnexus", nil), 4), disabled)
	t.Cleanup(headmeta.InstallProviders(NewProviders(reg, nil)))

	var ids, names []string
	for _, src := range headmeta.Installed().Chain() {
		ids = append(ids, headmeta.ProviderIDOf(src))
		names = append(names, src.Name())
	}
	if want := []string{"audible", "openlibrary", "google-books", "audnexus"}; !slices.Equal(ids, want) {
		t.Fatalf("chain ids = %v, want %v (priority order, disabled wikipedia left out)", ids, want)
	}
	if want := []string{"Audible", "Open Library", "Google Books", "Audnexus (Audible)"}; !slices.Equal(names, want) {
		t.Fatalf("chain names = %v, want HEAD's %v", names, want)
	}
	byID := metafetch.NewService(nil).ActiveSourceNamesByID()
	for _, id := range metafetch.CandidateFallbackProviderIDs {
		if _, ok := byID[id]; !ok {
			t.Fatalf("the fallback plan's %q is not in the chain (got %v)", id, byID)
		}
	}

	// Only Audnexus's client searches by context; the fetch service's type
	// assertion must find it on the leased source and only there.
	for _, src := range headmeta.Installed().Chain() {
		_, ok := src.(headmeta.ContextualSearch)
		if want := headmeta.ProviderIDOf(src) == "audnexus"; ok != want {
			t.Errorf("%s: ContextualSearch = %v, want %v", headmeta.ProviderIDOf(src), ok, want)
		}
	}

	// A leased search goes out through the instance's client.
	if _, err := headmeta.Installed().Source("openlibrary").SearchByTitle(context.Background(), "Dune"); err != nil {
		t.Fatalf("openlibrary search: %v", err)
	}
	if len(rt.requests()) == 0 {
		t.Fatal("the leased search sent no request")
	}

	// A disabled or missing instance refuses with ErrNoProvider, sending nothing.
	for _, id := range []string{"wikipedia", "nope"} {
		_, err := headmeta.Installed().Source(id).SearchByTitle(context.Background(), "Dune")
		if !errors.Is(err, headmeta.ErrNoProvider) {
			t.Errorf("%s: err = %v, want ErrNoProvider", id, err)
		}
	}
	if err := headmeta.WithAudnexus(context.Background(), func(*headmeta.AudnexusClient) error { return nil }); err != nil {
		t.Errorf("WithAudnexus: %v", err)
	}
	if err := headmeta.WithAudible(context.Background(), func(*headmeta.AudibleClient) error { return nil }); err != nil {
		t.Errorf("WithAudible: %v", err)
	}

	// Limits are the adapters' merged with each instance's, in chain order.
	var lims []string
	for _, l := range headmeta.Installed().Limits() {
		lims = append(lims, l.ID)
		if l.RPS <= 0 || l.Timeout <= 0 {
			t.Errorf("%s limits = %+v", l.ID, l)
		}
	}
	if !slices.Equal(lims, ids) {
		t.Fatalf("limits ids = %v, want the chain's %v", lims, ids)
	}
}

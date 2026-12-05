// file: internal/plugins/maintenance/deps_t6g1_fetch_test.go
// version: 0.1.0
// guid: 9c4f2e71-6a3d-4b85-8e10-d5a7b3c9f264
// last-edited: 2026-11-28

package maintenance

import (
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	metafetch "github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// ptrRunners is a TranscriptionRunners whose nil pointer is a typed nil: a nil
// *ptrRunners in the interface is != nil and panics at its first call.
type ptrRunners struct{ TranscriptionRunners }

// A server with no metadata fetch service sets none of the three fetch inputs. The
// builder succeeds and the two kinds that fetch refuse their live run by name, as
// HEAD does when its metadata fetch service is nil.
func TestBooksT6G1Deps_NoFetchServiceRefusesTheFetchKindsByName(t *testing.T) {
	s := newRepairPebble(t)
	in := g1TestInputs(s, nil)
	in.FetchStore, in.NewFetchService, in.NewTranscriptionRunners = nil, nil, nil
	d, err := newT6G1Deps(s, g1NoRuns{}, in, g1TestKey)
	require.NoError(t, err)
	require.Nil(t, d.NewMetadataFetcher)
	require.Nil(t, d.NewTranscriptionRunners)
	defs := (&Plugin{}).t6g1Kinds(d, nil)

	for kind, want := range map[tasks.Kind]string{
		resolveProductionAuthorsKind: "metadata fetch service not initialized",
		autoMatchTranscribedKind:     "metadata fetch service not initialized; cannot run auto-match-transcribed",
	} {
		t.Run(string(kind), func(t *testing.T) {
			def := t6g1ByKind(t, defs, kind)
			_, _, err := runT6G1Full(t, def, tasks.ModeLive, writertest.New(def, tasks.ModeLive), "", nil)
			require.ErrorContains(t, err, want)
		})
	}
}

// SF-5: a factory that hands back no runners (nothing, a typed nil, or no service
// to build them over) is no runners at all. The builder returns an untyped nil,
// and the kind refuses by name where it used to dereference the first book.
func TestBooksT6G1Deps_ANilTranscriptionRunnersResultIsRefusedByName(t *testing.T) {
	s := newRepairPebble(t)
	trans, author := "Year One", "Bruce Wayne"
	_, err := s.CreateBook(&database.Book{ID: "b1", Title: "", FilePath: "/lib/b1.m4b", TranscribedTitle: &trans, TranscribedAuthor: &author})
	require.NoError(t, err)

	for name, mutate := range map[string]func(*G1Inputs){
		"nil": func(i *G1Inputs) {
			i.NewTranscriptionRunners = func(*metafetch.Service) TranscriptionRunners { return nil }
		},
		"typed nil": func(i *G1Inputs) {
			i.NewTranscriptionRunners = func(*metafetch.Service) TranscriptionRunners { return (*ptrRunners)(nil) }
		},
		"no service": func(i *G1Inputs) {
			i.NewFetchService = func(metafetch.Store) *metafetch.Service { return nil }
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := g1TestInputs(s, nil)
			mutate(&in)
			d, err := newT6G1Deps(s, g1NoRuns{}, in, g1TestKey)
			require.NoError(t, err)
			require.NotNil(t, d.NewTranscriptionRunners)
			// an untyped nil: the interface itself is empty, so no caller's
			// presence check can be fooled by it
			require.True(t, d.NewTranscriptionRunners(&booksGateRecorder{}) == nil)

			def := t6g1ByKind(t, (&Plugin{}).t6g1Kinds(d, nil), autoMatchTranscribedKind)
			_, _, err = runT6G1Full(t, def, tasks.ModeLive, writertest.New(def, tasks.ModeLive), "", nil)
			require.ErrorContains(t, err, "cannot run auto-match-transcribed")
		})
	}
}

// The kind's own shell is the second layer: deps built by hand, whose factory
// returns a typed nil, are refused by name as well.
func TestAutoMatchTranscribedNative_ATypedNilRunnersFromTheFactoryIsRefusedByName(t *testing.T) {
	s := newRepairPebble(t)
	d, err := newT6G1Deps(s, g1NoRuns{}, g1TestInputs(s, nil), g1TestKey)
	require.NoError(t, err)
	for name, r := range map[string]TranscriptionRunners{"nil": nil, "typed nil": (*ptrRunners)(nil)} {
		t.Run(name, func(t *testing.T) {
			d := d
			d.NewTranscriptionRunners = func(tasks.Writer) TranscriptionRunners { return r }
			def := t6g1ByKind(t, (&Plugin{}).t6g1Kinds(d, nil), autoMatchTranscribedKind)
			_, _, err := runT6G1Full(t, def, tasks.ModeLive, writertest.New(def, tasks.ModeLive), "", nil)
			require.ErrorContains(t, err, "cannot run auto-match-transcribed")
		})
	}
}

// A fetch service the factory did not build leaves resolve-production-authors
// refusing its apply by name, not dereferencing a nil service.
func TestBooksT6G1Deps_ANilFetchServiceFromTheFactoryIsRefusedByName(t *testing.T) {
	s := newRepairPebble(t)
	in := g1TestInputs(s, nil)
	in.NewFetchService = func(metafetch.Store) *metafetch.Service { return nil }
	d, err := newT6G1Deps(s, g1NoRuns{}, in, g1TestKey)
	require.NoError(t, err)
	f := d.NewMetadataFetcher(&booksGateRecorder{})
	require.False(t, f.HasService())
	_, err = f.FetchByTitle(t.Context(), "b1")
	require.ErrorContains(t, err, "metadata fetch service not initialized")

	def := t6g1ByKind(t, (&Plugin{}).t6g1Kinds(d, nil), resolveProductionAuthorsKind)
	_, _, err = runT6G1Full(t, def, tasks.ModeLive, writertest.New(def, tasks.ModeLive), "", nil)
	require.ErrorContains(t, err, "metadata fetch service not initialized")
}

// SF-4: a typed nil in an optional G1 input is as unset as a nil one. The
// activity store and the fetch store each leave their hook unwired, so the kinds
// that need them refuse by name instead of calling into a nil pointer.
func TestBooksT6G1Deps_ATypedNilOptionalInputIsUnset(t *testing.T) {
	s := newRepairPebble(t)
	for name, c := range map[string]struct {
		mutate func(*G1Inputs)
		check  func(*testing.T, t6g1Deps)
	}{
		"Activity": {
			func(i *G1Inputs) { i.Activity = (*database.PebbleActivityStore)(nil) },
			func(t *testing.T, d t6g1Deps) {
				require.Nil(t, d.ActivityFilter)
				// the writer refuses by name too: it must not call into the nil pointer
				w := d.NewWriters(&booksGateRecorder{}).ActivityFilter
				require.ErrorIs(t, w.ClearFilterIndexBackfillDone(), errG1NoActivity)
			},
		},
		"FetchStore": {
			func(i *G1Inputs) { i.FetchStore = (*database.PebbleStore)(nil) },
			func(t *testing.T, d t6g1Deps) {
				require.Nil(t, d.NewMetadataFetcher)
				require.Nil(t, d.NewTranscriptionRunners)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := g1TestInputs(s, nil)
			c.mutate(&in)
			d, err := newT6G1Deps(s, g1NoRuns{}, in, g1TestKey)
			require.NoError(t, err)
			c.check(t, d)
		})
	}
}

// storeTypeName names the store the server built, whichever adapter wraps it.
func TestStoreTypeName_UnwrapsTheAdaptersAroundTheStore(t *testing.T) {
	s := newRepairPebble(t)
	want := "*store.PebbleStore"
	require.Equal(t, want, storeTypeName(s))
	require.Equal(t, want, storeTypeName(t6g1HeadStore{s}))
	require.Equal(t, want, storeTypeName(booksT6G1Store{src: s}))
}

// file: internal/repairs/books_tasklists_test.go
// guid: 3e9a6d41-8c27-4f5b-b0d3-7a1c52e8f964

package repairs

import (
	"context"
	"reflect"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
)

// booksStores is a WriterStores over the package's in-memory store: the
// capabilities the memory store does not carry come from their own nil-able
// embeds, which the tests never call.
type booksStores struct {
	*memStore
	BookFileWriter
	ChangeJournal
	CreditStore
	FieldStateStore
}

func booksInputs(t *testing.T) BooksTaskInputs {
	t.Helper()
	s := newMemStore()
	return BooksTaskInputs{
		Fixers:       []Fixer{&trimFixer{s: s}},
		Guard:        s,
		Series:       seriesNamer,
		Stores:       booksStores{memStore: s},
		PlanRows:     &fakePlanRows{rows: map[string]tasks.Row{}},
		Client:       func() tasks.Client { return nil },
		BindStores:   func(ctx context.Context) context.Context { return WithStores(ctx, "shell") },
		Scopes:       testScopes,
		StandDownKey: "books.gotham-watch",
		OwnerGrants:  NewOwnerGrants(func() string { return "" }),
		Concurrency:  2,
	}
}

func TestBooksTaskLists_OneKindPerFixer(t *testing.T) {
	in := booksInputs(t)
	defs, err := BooksTaskLists(in)
	require.NoError(t, err)
	require.Len(t, defs, len(in.Fixers))
	for i, d := range defs {
		require.Equal(t, tasks.Kind(KindPrefix+in.Fixers[i].ID()), d.Kind())
		require.Empty(t, tasks.Problems(d))
	}
}

func TestBooksTaskLists_MissingInputsRefuse(t *testing.T) {
	for name, mutate := range map[string]func(*BooksTaskInputs){
		"Fixers":       func(in *BooksTaskInputs) { in.Fixers = nil },
		"Guard":        func(in *BooksTaskInputs) { in.Guard = nil },
		"Stores":       func(in *BooksTaskInputs) { in.Stores = nil },
		"PlanRows":     func(in *BooksTaskInputs) { in.PlanRows = nil },
		"Client":       func(in *BooksTaskInputs) { in.Client = nil },
		"BindStores":   func(in *BooksTaskInputs) { in.BindStores = nil },
		"Scopes":       func(in *BooksTaskInputs) { in.Scopes = nil },
		"StandDownKey": func(in *BooksTaskInputs) { in.StandDownKey = "" },
		"OwnerGrants":  func(in *BooksTaskInputs) { in.OwnerGrants = nil },
	} {
		t.Run(name, func(t *testing.T) {
			in := booksInputs(t)
			mutate(&in)
			defs, err := BooksTaskLists(in)
			require.ErrorContains(t, err, name)
			require.Nil(t, defs)
		})
	}
}

// A fixer whose permission atom books' table does not know has no Start
// requirement; registering it would leave a kind nobody can start.
func TestBooksTaskLists_UnresolvedAtomRefuses(t *testing.T) {
	in := booksInputs(t)
	in.Scopes = func(auth.Permission) ([]rbac.Permission, bool) { return nil, false }
	defs, err := BooksTaskLists(in)
	require.Error(t, err)
	require.ErrorContains(t, err, in.Fixers[0].ID())
	require.Nil(t, defs)
}

// Each run's Writer journals under the run's id, so the run's revert undoes the
// apply; the optional capabilities are wired only when the caller has them.
func TestBooksWriter_JournalsUnderTheRunID(t *testing.T) {
	in := booksInputs(t)
	mk := newBooksWriter(in)
	w, err := mk(context.Background(), tasks.RunID("run-robin"), in.Fixers[0])
	require.NoError(t, err)
	require.Equal(t, "run-robin", w.OpID())
	other, err := mk(context.Background(), tasks.RunID("run-nightwing"), in.Fixers[0])
	require.NoError(t, err)
	require.Equal(t, "run-nightwing", other.OpID(), "one writer per run")
	require.NotSame(t, w, other)
}

// declaringFixer is a trimFixer that lists res in Writes.
type declaringFixer struct {
	*trimFixer
	res []bookres.Resource
}

func (f declaringFixer) Writes() []bookres.Resource { return f.res }

// The run's Writer gets the credit, field-state, tag and user-state surfaces
// only when the fixer's Writes covers the methods that use them, and is
// declared with them: what the fixer did not list is neither wired nor allowed.
func TestBooksWriter_WiresOnlyTheDeclaredSurfaces(t *testing.T) {
	in := booksInputs(t)
	st := newUSStore(t)
	in.TagWriter, in.UserState = st, st
	mk := newBooksWriter(in)
	trim := in.Fixers[0].(*trimFixer)

	bare, err := mk(context.Background(), "run-1", trim)
	require.NoError(t, err)
	require.Nil(t, bare.credits)
	require.Nil(t, bare.fieldStates)
	require.Nil(t, bare.tags)
	require.Nil(t, bare.userState)
	require.NotNil(t, bare.declared.Load(), "the Writer is declared with the fixer's Writes")
	require.ErrorIs(t, bare.Journal("b1", "metadata_update", "title", "a", "b"), ErrUndeclaredWrite)

	all, err := mk(context.Background(), "run-2", declaringFixer{trim, []bookres.Resource{
		bookres.Operations, bookres.Authors, bookres.FieldStates, bookres.UserState}})
	require.NoError(t, err)
	require.NotNil(t, all.credits)
	require.NotNil(t, all.fieldStates)
	require.NotNil(t, all.tags)
	require.NotNil(t, all.userState)

	credits, err := mk(context.Background(), "run-3", declaringFixer{trim, []bookres.Resource{bookres.Operations, bookres.Authors}})
	require.NoError(t, err)
	require.NotNil(t, credits.credits)
	require.NotNil(t, credits.tags, "AddBookTag writes only the book's tags and the journal")
	require.Nil(t, credits.fieldStates)
	require.Nil(t, credits.userState)
}

func TestBooksTaskInputs_EveryRequiredFieldIsCoveredByTheRefusal(t *testing.T) {
	// A field added to BooksTaskInputs must be classified: required (and refused
	// when missing, above) or optional (listed here).
	optional := map[string]bool{"Tags": true, "Series": true, "TagWriter": true, "UserState": true, "Concurrency": true, "RestorePoints": true, "RestoreThresholds": true}
	required := map[string]bool{
		"Fixers": true, "Guard": true, "Stores": true, "PlanRows": true, "Client": true,
		"BindStores": true, "Scopes": true, "StandDownKey": true, "OwnerGrants": true,
	}
	ty := reflect.TypeFor[BooksTaskInputs]()
	for i := 0; i < ty.NumField(); i++ {
		n := ty.Field(i).Name
		require.True(t, optional[n] || required[n], "BooksTaskInputs.%s is neither required nor optional here", n)
	}
}

// file: internal/plugins/dedup/kinds_check_book_test.go
// version: 0.1.0
// guid: 33a38575-2477-4f5e-8843-20f9d7e3f5b9
// last-edited: 2026-11-28

package dedup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fingerprint"
)

func checkBookBuild(p *Plugin, d ScoringKindDeps) tasks.Definition { return p.checkBookNative(d, nil) }

func bookRef(id string) entity.Ref { return entity.Ref{Module: "books", Kind: "books", ID: id} }

// sigBook is a book with a book signature of the given era.
func sigBook(id string, version int) *database.Book {
	sig := "c2lnbmF0dXJl"
	return &database.Book{ID: id, Title: "Batman: " + id, BookSigV1: &sig, BookSigVersion: &version}
}

// TestDedupCheckBook_ParseSubjectsReadsBothShapes (design cell 16): the subjects of
// a start are read from the native flush's {"Module","Kind","ID"} entries and from
// HEAD's {"type":"book","id"} batch an imported run still carries; a subject of
// another type, or without an ID, names no book and is dropped. Mutant: a strict
// entity.Ref decode (HEAD's shape then has no module or kind, so no subject).
func TestDedupCheckBook_ParseSubjectsReadsBothShapes(t *testing.T) {
	def := checkBookBuild(&Plugin{}, ScoringKindDeps{})
	parse := tasks.CommonOf(def).Debounce.ParseSubjects
	require.NotNil(t, parse)
	for name, tc := range map[string]struct {
		params string
		want   []entity.Ref
	}{
		"HEAD's batched rows": {
			`{"subjects":[{"type":"book","id":"hush"},{"type":"book","id":"year-one"}]}`,
			[]entity.Ref{bookRef("hush"), bookRef("year-one")},
		},
		"the native flush's entries": {
			`{"subjects":[{"Module":"books","Kind":"books","ID":"hush"}]}`,
			[]entity.Ref{bookRef("hush")},
		},
		"both in one document": {
			`{"subjects":[{"type":"book","id":"hush"},{"Module":"books","Kind":"books","ID":"knightfall"}]}`,
			[]entity.Ref{bookRef("hush"), bookRef("knightfall")},
		},
		"a file subject and a subject with no id are dropped": {
			`{"subjects":[{"type":"file","id":"f1"},{"type":"book"},{"type":"book","id":"hush"}]}`,
			[]entity.Ref{bookRef("hush")},
		},
		"a native subject of another kind is dropped": {
			`{"subjects":[{"Module":"books","Kind":"book_files","ID":"f1"}]}`,
			nil,
		},
		"no subjects": {`{}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parse(json.RawMessage(tc.params))
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
	_, err := parse(json.RawMessage(`{"subjects":"nope"}`))
	require.Error(t, err)
}

// TestDedupCheckBook_RequirementIsBookSigV1 (design cell 6, the check half): a book
// with a current-era signature is Ready; one with none, or a legacy-era one (not a
// usable signature, as in HEAD's evalFieldSet), is Waiting; a book that does not
// exist, or a subject that is not a book, is Gone (ruling D2); a store error is an
// error and no verdict. Mutants: a missing book Waiting; a legacy signature Ready;
// a store error read as Gone.
func TestDedupCheckBook_RequirementIsBookSigV1(t *testing.T) {
	spy, d := newScoringSpy()
	spy.byID = map[string]*database.Book{
		"hush":       sigBook("hush", fingerprint.BookSignatureVersion),
		"year-one":   {ID: "year-one", Title: "Batman: Year One"},
		"knightfall": sigBook("knightfall", fingerprint.BookSignatureVersion-1),
	}
	req := tasks.CommonOf(checkBookBuild(&Plugin{}, d)).Debounce.Requires
	require.NotNil(t, req)
	require.Equal(t, "book_sig_v1", req.Name)
	check := func(ref entity.Ref) tasks.SubjectState {
		t.Helper()
		st, err := req.Check(context.Background(), ref)
		require.NoError(t, err)
		return st
	}
	require.Equal(t, tasks.SubjectReady, check(bookRef("hush")))
	require.Equal(t, tasks.SubjectWaiting, check(bookRef("year-one")), "no signature yet")
	require.Equal(t, tasks.SubjectWaiting, check(bookRef("knightfall")), "a legacy-era signature is not a signature")
	require.Equal(t, tasks.SubjectGone, check(bookRef("deleted-book")), "a book that does not exist")
	require.Equal(t, tasks.SubjectGone, check(entity.Ref{Module: "books", Kind: "book_files", ID: "hush"}), "not a book")
	require.Equal(t, tasks.SubjectGone, check(entity.Ref{Module: "books", Kind: "books"}), "no id")

	spy.byIDErr = errors.New("store closed")
	_, err := req.Check(context.Background(), bookRef("hush"))
	require.ErrorContains(t, err, "store closed")

	_, err = tasks.CommonOf(checkBookBuild(&Plugin{}, ScoringKindDeps{})).Debounce.Requires.Check(context.Background(), bookRef("hush"))
	require.ErrorContains(t, err, "Scoring.Store is not set", "an unwired store is an error, never a verdict")
}

// TestDedupCheckBook_DefinitionShape: what the kind carries beyond the conformance
// row: a Debounce with HEAD's default window and cap (zero), the book_sig_v1
// requirement and the subject reader; no Common.Subjects (the write set stays
// kind-wide, a check can merge a book it was not asked about); no schedule even
// when the owner's table offers one (a Debounce kind may not be scheduled); the
// activity-only notification; the books.memdb readiness. Mutants: Common.Subjects
// set; the schedule passed through; Notify dropped.
func TestDedupCheckBook_DefinitionShape(t *testing.T) {
	offered := func(tasks.Kind) *tasks.Schedule { return &tasks.Schedule{} }
	_, d := newScoringSpy()
	c := tasks.CommonOf((&Plugin{}).checkBookNative(d, offered))
	require.Equal(t, checkBookKind, tasks.Kind("books.dedup.check-book"))
	require.NotNil(t, c.Debounce)
	require.Zero(t, c.Debounce.Window)
	require.Zero(t, c.Debounce.MaxWait)
	require.Zero(t, c.Debounce.MaxSubjects)
	require.NotNil(t, c.Debounce.Requires)
	require.NotNil(t, c.Debounce.ParseSubjects)
	require.Nil(t, c.Subjects, "the write set must not be narrowed to the books asked about")
	require.Nil(t, c.Schedule)
	require.Equal(t, tasks.NotifyActivity, c.Notify)
	require.Equal(t, []tasks.ReadySignal{"books.memdb"}, c.Ready)
	require.Equal(t, tasks.ResumeFromZero, c.Resume)
}

// TestDedupCheckBook_NativeRunChecksEachBook: a flushed run (native params) and an
// imported HEAD run (HEAD's params) both call the engine for each book, in order; an
// engine error is counted and the batch goes on; a duplicate is counted; a subject of
// another type is skipped. Preview, a mode key and an unwired engine are refused.
// Mutants: the loop stops at the first error; the result counts every book as checked.
func TestDedupCheckBook_NativeRunChecksEachBook(t *testing.T) {
	spy, d := newScoringSpy()
	spy.checkDup = map[string]bool{"year-one": true}
	spy.checkErr = map[string]error{"knightfall": errors.New("embedding backend down")}
	for name, params := range map[string]string{
		"native": `{"subjects":[{"Module":"books","Kind":"books","ID":"hush"},{"Module":"books","Kind":"books","ID":"knightfall"},{"Module":"books","Kind":"books","ID":"year-one"}]}`,
		"HEAD":   `{"subjects":[{"type":"book","id":"hush"},{"type":"file","id":"f9"},{"type":"book","id":"knightfall"},{"type":"book","id":"year-one"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			spy.checkOrder = nil
			_, out, err := runKindResult(t, checkBookBuild(&Plugin{}, d), tasks.ModeLive, &sentinelWriter{}, params)
			require.NoError(t, err)
			require.Equal(t, []string{"hush", "knightfall", "year-one"}, spy.checkOrder)
			var res checkBookResult
			require.NoError(t, json.Unmarshal(out, &res))
			require.Equal(t, checkBookResult{Checked: 2, Candidates: 1, Failed: 1}, res)
		})
	}

	spy, d = newScoringSpy()
	_, _, err := runKindResult(t, checkBookBuild(&Plugin{}, d), tasks.ModePreview, &sentinelWriter{}, checkBookNativeParams)
	require.ErrorContains(t, err, "preview not supported; start with mode live")
	require.Empty(t, spy.recorded())
	requireScoringModeKeysRefused(t, checkBookBuild)
	_, _, err = runKindResult(t, checkBookBuild(&Plugin{}, ScoringKindDeps{Store: d.Store}), tasks.ModeLive, &sentinelWriter{}, checkBookNativeParams)
	require.ErrorContains(t, err, "Scoring.NewEngine is not set")
}

// TestDedupCheckBook_ARunNamingAMissingBookWarnsAndCompletes (design cell 6, the
// run half): the hold drops a book the store lacks as Gone, but a run that still
// names one (an archive's flush run, or a forced-ready run) does not fail: the
// engine's "not found" is logged at WARN with the book's ID, counted as failed for
// that book, and the batch goes on to the next. Mutants: the loop returns the
// error (the run fails); the WARN is not logged.
func TestDedupCheckBook_ARunNamingAMissingBookWarnsAndCompletes(t *testing.T) {
	spy, _ := newScoringSpy()
	spy.checkErr = map[string]error{"gotham-ledger": errors.New("book gotham-ledger not found")}
	var logs bytes.Buffer
	env := checkBookEnv{kindEnv: kindEnv{Logger: slog.New(slog.NewTextHandler(&logs, nil))}, Engine: spy}
	res, err := checkBookCore(context.Background(), env, []string{"gotham-ledger", "hush"})
	require.NoError(t, err, "a missing book must not fail the run")
	require.Equal(t, checkBookResult{Checked: 1, Failed: 1}, res)
	require.Equal(t, []string{"gotham-ledger", "hush"}, spy.checkOrder, "the batch goes on past the missing book")
	require.Contains(t, logs.String(), "level=WARN")
	require.Contains(t, logs.String(), "gotham-ledger")
}

// file: internal/plugins/dedup/check_book.go
// version: 1.1.4
// guid: 3f2e1d0c-b9a8-7654-3210-fedcba987654
// last-edited: 2026-12-06

// check_book.go implements the dedup.check-book UOS operation (M4).
//
// Design:
//   - Batchable: EnqueueOp("dedup.check-book", {"book_id": id}) parks the subject
//     into a per-op bucket. When the debounce window fires, one OperationV2Row is
//     created whose params carry all collected subjects as {"subjects":[...]}.
//   - Requires: {Kind: ReqFieldSet, Field: "book_sig_v1"} — the book-level audio
//     signature is set by the fingerprint aggregation pipeline; its presence guarantees
//     per-file AcoustID fingerprinting has completed. No discrete per-file
//     "acoustid.fingerprint-extract" UOS op exists in this codebase (the AcoustID
//     plugin exposes only library-wide scan/backfill ops that do not record per-book
//     completion records), so book_sig_v1 field-set is the correct dependency signal.
//     Metadata is extracted synchronously in the importer pipeline before db.CreateBook,
//     so no "metadata-apply" op requirement is needed.
//   - Run: iterates the batched subjects and calls engine.CheckBook for each, honouring
//     ctx cancellation between books.

package dedup

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/falkcorp/mediacore/entity"
)

// bookChecker is the narrow interface used by runCheckBook. It is satisfied by
// *dedupengine.Engine in production and by a test double in tests.
type bookChecker interface {
	CheckBook(ctx context.Context, bookID string) (bool, error)
}

// checkBookSubject is one entry of a batched check-book params. Two shapes
// reach it: the registry's HEAD batch ({"type":"book","id":X}, which an imported
// HEAD run still carries because m4 copies run params verbatim) and the native
// flush's ({"Module":"books","Kind":"books","ID":X}, tasks.DebounceParams). The
// JSON names match either case, so one decode reads both.
type checkBookSubject struct {
	Type   string `json:"type"`
	Module string `json:"module"`
	Kind   string `json:"kind"`
	ID     string `json:"id"`
}

// bookID is the book a subject names, and false for one that names none (a
// subject of another type, which HEAD skipped with a warning, or one without an
// ID).
func (s checkBookSubject) bookID() (string, bool) {
	if s.ID == "" {
		return "", false
	}
	if s.Type != "" {
		return s.ID, s.Type == "book"
	}
	return s.ID, s.Module == "books" && s.Kind == "books"
}

// checkBookParams is the batched params shape, in either of the two forms
// checkBookSubject reads.
type checkBookParams struct {
	Subjects []checkBookSubject `json:"subjects"`
}

// checkBookDefaultTimeout is the run's timeout: HEAD's registry gives a def with
// none this one (registry/worker.go), and the native kind carries the same.
const checkBookDefaultTimeout = 120 * time.Minute

// bookIDsOf is the book IDs of subjects, in order; a subject that names no book
// is skipped with a warning, as HEAD's loop did.
func bookIDsOf(log *slog.Logger, subjects []checkBookSubject) []string {
	ids := make([]string, 0, len(subjects))
	for _, sub := range subjects {
		id, ok := sub.bookID()
		if !ok {
			log.Warn("dedup.check-book: unexpected subject type, skipping",
				"type", sub.Type, "module", sub.Module, "kind", sub.Kind, "id", sub.ID)
			continue
		}
		ids = append(ids, id)
	}
	return ids
}

// checkBookEnv is what the shared core takes besides the book IDs.
type checkBookEnv struct {
	kindEnv
	Engine bookChecker
}

// checkBookResult is the native run's result: how many books were checked, how
// many produced a duplicate candidate, and how many the engine failed on (each
// logged, none stops the batch).
type checkBookResult struct {
	Checked    int `json:"checked"`
	Candidates int `json:"candidates"`
	Failed     int `json:"failed"`
}

// checkBookCore calls engine.CheckBook for each book, logging a warning on error
// and going on (the eager import path does the same). Context cancellation is
// honoured between books so the run can be cancelled cleanly mid-batch.
func checkBookCore(ctx context.Context, env checkBookEnv, ids []string) (checkBookResult, error) {
	var res checkBookResult
	total := len(ids)
	if total == 0 {
		env.Logger.Info("dedup.check-book: no subjects in batch, nothing to do")
		return res, nil
	}
	env.Logger.Info("dedup.check-book: starting batch", "count", total)

	for i, id := range ids {
		// Honour cancellation between books so the op exits cleanly.
		select {
		case <-ctx.Done():
			env.Logger.Info("dedup.check-book: context cancelled, stopping mid-batch",
				"processed", i, "total", total)
			return res, ctx.Err()
		default:
		}

		isDup, err := env.Engine.CheckBook(ctx, id)
		if err != nil {
			env.Logger.Warn("dedup.check-book CheckBook error", "id", id, "err", err)
			res.Failed++
			continue
		}
		res.Checked++
		if isDup {
			res.Candidates++
			env.Logger.Info("dedup.check-book: duplicate candidate created", "book_id", id)
		}
	}

	env.Logger.Info("dedup.check-book: batch complete", "processed", total)
	return res, nil
}

// checkBookRefs is the subjects of a batched params as entities, books/books#id
// (m4's subjectRef rule for "book"), for Debounce.ParseSubjects: a subject that
// names no book is dropped, as the HEAD loop skipped it.
func checkBookRefs(raw json.RawMessage) ([]entity.Ref, error) {
	var params checkBookParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, fmt.Errorf("dedup.check-book: decode params: %w", err)
	}
	var out []entity.Ref
	for _, sub := range params.Subjects {
		if id, ok := sub.bookID(); ok {
			out = append(out, entity.Ref{Module: "books", Kind: "books", ID: id})
		}
	}
	return out, nil
}

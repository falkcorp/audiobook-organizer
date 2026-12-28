// file: internal/books/scan_kinds_executor_test.go
// guid: c76976e8-991b-44bb-9f43-284204439040

package books

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest/parity"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
)

// asRegistered gives a probe the dispatch-relevant declarations of a
// registered kind: its Effects and ConcurrencyKey, and Subjects when given
// (the real ones read the store).
func asRegistered(c tasks.Common, subjects tasks.SubjectsFunc) parity.DefOpt {
	return func(p *tasks.Common) {
		p.Effects = c.Effects
		p.ConcurrencyKey = c.ConcurrencyKey
		if subjects != nil {
			p.Subjects = subjects
		}
	}
}

// A real executor, with the registered declarations of the scan kinds: a
// folder import waits for a running scan-process batch (they share a
// ConcurrencyKey: the same folder scanner, whose workers would otherwise wait
// out each other's book holds and record busy file failures) and starts once
// the batch ends, while a per-book writer of the books' keyed rows
// (metadata.candidate-fetch) runs beside the batch.
//
// Mutants (both checked): the import's own ConcurrencyKey restored (the
// import starts beside the batch); scan-process declaring metadata_cache and
// indexes for its whole run (candidate-fetch waits for the batch).
func TestScanKinds_ARealExecutorQueuesTheImportBehindABatch(t *testing.T) {
	kinds := registeredBooksKinds(t)
	common := func(k tasks.Kind) tasks.Common {
		t.Helper()
		d, ok := kinds[k]
		require.True(t, ok, "%s is not registered", k)
		return tasks.CommonOf(d)
	}
	batchSubjects := func(json.RawMessage) ([]entity.Ref, error) {
		return []entity.Ref{
			tasks.ResID("books", string(bookres.ScanPending), "folder"),
			tasks.ResID("books", string(bookres.Books), "owner"),
			tasks.Res("books", string(bookres.MetadataCache)),
			tasks.Res("books", string(bookres.Indexes)),
		}, nil
	}

	k := parity.NewKit(t)
	batch := k.Probe("books.library.scan-process").WaitsRelease()
	imp := k.Probe("books.library.import").WaitsRelease()
	fetch := k.Probe("books.metadata.candidate-fetch").WaitsRelease()
	k.Boot(parity.Defs(
		batch.Def(asRegistered(common("books.library.scan-process"), batchSubjects)),
		imp.Def(asRegistered(common("books.library.import"), nil)),
		fetch.Def(asRegistered(common("books.metadata.candidate-fetch"), nil)),
	))

	batchID := k.Start(batch.Kind, nil)
	k.WaitStarted(batch)

	fetchID := k.Start(fetch.Kind, nil)
	k.WaitStarted(fetch) // beside the batch: per item on the keyed rows

	importID := k.Start(imp.Kind, nil)
	k.NoStart(imp, 600*time.Millisecond)

	batch.Free()
	k.WaitState(batchID, tasks.StateSucceeded)
	k.WaitStarted(imp)

	imp.Free()
	fetch.Free()
	k.WaitState(importID, tasks.StateSucceeded)
	k.WaitState(fetchID, tasks.StateSucceeded)
}

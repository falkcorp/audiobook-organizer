// file: internal/server/diagnostics_ai_resume_test.go
// version: 1.0.0
// guid: f0fbcd8f-7fb8-4500-af3f-a1b71e4dccc5
// last-edited: 2026-12-08

package server

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/ai"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
)

// fakeDiagBatch is an OpenAI batch API that counts what was paid for: every
// CreateBatchWithMetadata is a batch OpenAI bills. onPoll runs on every status
// check, so a test can kill the run while its batch is in flight.
type fakeDiagBatch struct {
	mu       sync.Mutex
	uploads  int
	creates  int
	polled   []string
	complete bool
	onPoll   func()
	// cancels counts CancelBatch calls made on a live context: one made on
	// the run's dead context never reaches OpenAI.
	cancels int
}

func (f *fakeDiagBatch) UploadBatchFile(context.Context, io.Reader) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploads++
	return "file-1", nil
}

func (f *fakeDiagBatch) CreateBatchWithMetadata(context.Context, string, string, map[string]string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	if f.creates == 1 {
		return "batch-1", nil
	}
	return "batch-2", nil
}

func (f *fakeDiagBatch) CheckBatchStatus(_ context.Context, batchID string) (string, string, error) {
	f.mu.Lock()
	f.polled = append(f.polled, batchID)
	hook, done := f.onPoll, f.complete
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if done {
		return "completed", "out-" + batchID, nil
	}
	return "in_progress", "", nil
}

func (f *fakeDiagBatch) DownloadBatchRaw(context.Context, string) ([]ai.BatchRawResult, error) {
	return []ai.BatchRawResult{{}}, nil
}

func (f *fakeDiagBatch) CancelBatch(ctx context.Context, _ string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancels++
	return nil
}

// useFakeDiagBatch swaps the run's batch API and poll cadence for the test.
func useFakeDiagBatch(t *testing.T, f *fakeDiagBatch) {
	t.Helper()
	oldNew, oldEvery := newDiagnosticsAIBatch, diagAIPollEvery
	newDiagnosticsAIBatch = func() (diagnosticsAIBatchAPI, error) { return f, nil }
	diagAIPollEvery = time.Millisecond
	t.Cleanup(func() { newDiagnosticsAIBatch, diagAIPollEvery = oldNew, oldEvery })
}

type diagAIBooks struct{}

func (diagAIBooks) CollectDiagnosticsBooks() ([]database.BookCore, error) {
	return []database.BookCore{{ID: "b1", Title: "One"}}, nil
}

// diagAIReporter is HEAD's reporter as far as the run reaches it: it keeps the
// last checkpoint (what op_state_v2 would hold) and the result.
type diagAIReporter struct {
	relinkOpReporter
	ck     json.RawMessage
	result any
}

func (r *diagAIReporter) Checkpoint(state any) error {
	raw, err := json.Marshal(state)
	r.ck = raw
	return err
}
func (r *diagAIReporter) SetResult(v any) error { r.result = v; return nil }

// HEAD: a run killed while its batch is in flight is resumed in place
// (ResumeRestart); the registry merges the checkpoint into the params, and the
// resumed run polls the batch it already paid for instead of submitting another.
func TestDiagnosticsAI_HEADResumePollsTheBatchItAlreadySubmitted(t *testing.T) {
	require.Equal(t, opsregistry.ResumeRestart, (&Server{}).diagnosticsAIDef().ResumePolicy)

	f := &fakeDiagBatch{}
	useFakeDiagBatch(t, f)
	params := json.RawMessage(`{"category":"general","description":"why"}`)

	ctx, kill := context.WithCancelCause(context.Background())
	f.onPoll = func() { kill(opsregistry.ErrShutdown) } // the restart lands while the batch is running
	rep1 := &diagAIReporter{}
	p1 := handlers.DiagnosticsAIOpParams{}
	require.NoError(t, json.Unmarshal(params, &p1))
	_, err := diagnosticsAICore(ctx, p1, diagnosticsAIEnv{t7Env: t7HeadCheckpointing(t7HeadEnv(rep1, true), rep1), Store: diagAIBooks{}})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, f.creates)
	require.Zero(t, f.cancels, "a restart leaves the batch running for the resumed run")
	require.NotEmpty(t, rep1.ck, "the batch id was checkpointed once the batch existed")

	// The registry's requeueInPlace: checkpoint keys overlay the row's params.
	merged := map[string]any{}
	require.NoError(t, json.Unmarshal(params, &merged))
	over := map[string]any{}
	require.NoError(t, json.Unmarshal(rep1.ck, &over))
	for k, v := range over {
		merged[k] = v
	}
	raw, err := json.Marshal(merged)
	require.NoError(t, err)

	f.mu.Lock()
	f.onPoll, f.complete = nil, true
	f.mu.Unlock()
	rep2 := &diagAIReporter{}
	var p2 handlers.DiagnosticsAIOpParams
	require.NoError(t, json.Unmarshal(raw, &p2))
	res, err := diagnosticsAICore(context.Background(), p2, diagnosticsAIEnv{t7Env: t7HeadCheckpointing(t7HeadEnv(rep2, true), rep2), Store: diagAIBooks{}})
	require.NoError(t, err)

	require.Equal(t, 1, f.uploads, "the resumed run uploaded nothing")
	require.Equal(t, 1, f.creates, "the resumed run paid for no second batch")
	require.Equal(t, "batch-1", res["batch_id"], "the resumed run collected the first batch's results")
	require.Positive(t, res["request_count"])
	require.Equal(t, res, rep2.result, "and stored them on the row")
	for _, id := range f.polled {
		require.Equal(t, "batch-1", id)
	}
}

// Native: the same interruption under the kernel. The kind is ResumeContinue,
// and the resumed attempt restores the checkpointed batch id and polls it.
func TestDiagnosticsAI_NativeResumePollsTheBatchItAlreadySubmitted(t *testing.T) {
	f := &fakeDiagBatch{}
	useFakeDiagBatch(t, f)
	d := (&Server{}).diagnosticsAINative(t7Deps{Store: diagAINativeStore{}}, nil)
	r, ok := d.(interface {
		ExecutorRunners() (func(json.RawMessage) (any, error), *tasks.TaskSpec[any, json.RawMessage], *tasks.BatchSpec[any, any, json.RawMessage], *tasks.FixerSpec[any, any])
	})
	require.True(t, ok)
	decode, task, _, _ := r.ExecutorRunners()
	require.NotNil(t, task)
	require.Equal(t, tasks.ResumeContinue, tasks.CommonOf(d).Resume)
	p, err := decode(json.RawMessage(`{"category":"general","description":"why"}`))
	require.NoError(t, err)

	ctx, kill := context.WithCancelCause(context.Background())
	f.onPoll = func() { kill(tasks.ErrShutdown) }
	run1 := taskstest.NewFakeRun(ctx, d.Kind())
	_, err = task.Run(tasks.NewRC(run1), p)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, f.creates)
	require.Zero(t, f.cancels, "a restart leaves the batch running for the resumed run")

	f.mu.Lock()
	f.onPoll, f.complete = nil, true
	f.mu.Unlock()
	run2 := taskstest.NewFakeRun(context.Background(), d.Kind())
	raw, ok := run1.CheckpointJSON("")
	require.True(t, ok, "the first attempt checkpointed its batch")
	require.NoError(t, run2.SetCheckpoint("", raw))
	out, err := task.Run(tasks.NewRC(run2), p)
	require.NoError(t, err)

	require.Equal(t, 1, f.uploads, "the resumed attempt uploaded nothing")
	require.Equal(t, 1, f.creates, "the resumed attempt paid for no second batch")
	var res map[string]any
	require.NoError(t, json.Unmarshal(out, &res))
	require.Equal(t, "batch-1", res["batch_id"])
}

// An operator cancel is final: the run cancels its batch at OpenAI, on a context
// that is not the run's own dead one, so the call can actually reach OpenAI.
func TestDiagnosticsAI_OperatorCancelCancelsTheBatch(t *testing.T) {
	for name, cause := range map[string]error{"head": context.Canceled, "native": tasks.ErrCanceled} {
		t.Run(name, func(t *testing.T) {
			f := &fakeDiagBatch{}
			useFakeDiagBatch(t, f)
			ctx, kill := context.WithCancelCause(context.Background())
			f.onPoll = func() { kill(cause) }
			rep := &diagAIReporter{}
			_, err := diagnosticsAICore(ctx, handlers.DiagnosticsAIOpParams{},
				diagnosticsAIEnv{t7Env: t7HeadCheckpointing(t7HeadEnv(rep, true), rep), Store: diagAIBooks{}})
			require.EqualError(t, err, "cancelled")
			require.Equal(t, 1, f.cancels, "the cancelled run's batch was cancelled at OpenAI")
		})
	}
}

// diagAINativeStore is the native kind's store: only the book read is reached.
type diagAINativeStore struct{ t7FakeStore }

func (diagAINativeStore) CollectDiagnosticsBooks() ([]database.BookCore, error) {
	return diagAIBooks{}.CollectDiagnosticsBooks()
}

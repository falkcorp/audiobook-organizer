// file: internal/books/aicall/batch_test.go
// guid: 7705af03-332f-4976-87f5-7fe62ec9c295

package aicall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/aicaps"
	"github.com/falkcorp/audiobook-organizer/internal/books/aiprompts"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/mediacore/coretest"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// fakeApplier is a DedupVerdictApplier over a fixed candidate set.
type fakeApplier struct {
	candidates map[int64]database.DedupCandidate
	verdicts   []aitypes.DedupPairVerdict
	byIndex    map[int]database.DedupCandidate
	calls      int
}

func (a *fakeApplier) LookupCandidate(id int64) (database.DedupCandidate, bool) {
	c, ok := a.candidates[id]
	return c, ok
}

func (a *fakeApplier) ApplyVerdicts(v []aitypes.DedupPairVerdict, byIndex map[int]database.DedupCandidate) aitypes.ApplyVerdictsResult {
	a.calls++
	a.verdicts, a.byIndex = v, byIndex
	return aitypes.ApplyVerdictsResult{Applied: len(v)}
}

// batchText is a harness with one batch-capable FakeAI text endpoint.
func batchText(t *testing.T, o harnessOptions) (*harness, *coretest.FakeAI) {
	return oneText(t, o, ai.FeatureBatch)
}

// finished completes the remote batch of job id and returns the stored job
// (with its payload, as the apply run reads it) and its results.
func finished(t *testing.T, h *harness, f *coretest.FakeAI, id string) (ai.BatchJob, iter.Seq2[ai.BatchResult, error]) {
	t.Helper()
	job, err := h.jobs.Get(context.Background(), ai.BatchJobID(id))
	if err != nil {
		t.Fatal(err)
	}
	if job.State != ai.JobSubmitted || job.Handle == "" {
		t.Fatalf("job %s is %s with handle %q", id, job.State, job.Handle)
	}
	f.CompleteBatch(job.Handle)
	results, err := f.BatchResults(context.Background(), job.Handle)
	if err != nil {
		t.Fatal(err)
	}
	return job, results
}

// verdictReply answers each dedup review row with a duplicate verdict for
// every pair the row carried.
func verdictReply(it ai.BatchItem) ai.BatchResult {
	var pairs []aitypes.DedupPairInput
	raw := strings.TrimPrefix(it.Request.Messages[0].Parts[0].Text, "Review these candidate duplicate pairs:\n\n")
	_ = json.Unmarshal([]byte(raw), &pairs)
	var b strings.Builder
	b.WriteString(`{"verdicts":[`)
	for i, p := range pairs {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"index":%d,"is_duplicate":true,"confidence":"high","reason":"same"}`, p.Index)
	}
	b.WriteString("]}")
	return ai.BatchResult{CustomID: it.CustomID, Text: &ai.TextResponse{Text: b.String()}}
}

// A dedup review goes out as one batch of HEAD-prompted rows of 25 pairs, the
// job row carries HEAD's payload, and the handler applies every row's
// verdicts against the candidates still present.
func TestDedupReview_SubmitThenApply(t *testing.T) {
	h, f := batchText(t, harnessOptions{})
	f.AnswerBatchItems(verdictReply)
	inputs := make([]aitypes.DedupPairInput, 30)
	byIndex := map[int]int64{}
	for i := range inputs {
		inputs[i] = aitypes.DedupPairInput{Index: i, EntityType: "book", A: aitypes.DedupEntity{Title: "Batman"}, B: aitypes.DedupEntity{Title: "The Batman"}}
		byIndex[i] = int64(100 + i)
	}
	id, err := h.l.SubmitDedupReview(context.Background(), inputs, byIndex)
	if err != nil {
		t.Fatal(err)
	}
	job, results := finished(t, h, f, id)
	if job.Capability != "books.dedup_review" || job.ApplyKind != aicaps.JobTypes()["dedup_review"].ApplyKind {
		t.Errorf("job %s / %s", job.Capability, job.ApplyKind)
	}
	var stored dedupReviewPayload
	if err := json.Unmarshal(job.Payload, &stored); err != nil || len(stored.Inputs) != 30 || stored.ByIndex[29] != 129 {
		t.Fatalf("payload %+v, %v", stored, err)
	}
	remote := f.RemoteBatches()
	if len(remote) != 1 {
		t.Fatalf("%d remote batches", len(remote))
	}

	app := &fakeApplier{candidates: map[int64]database.DedupCandidate{}}
	for i := range 30 {
		if i != 7 { // candidate 107 was purged while the batch ran
			app.candidates[int64(100+i)] = database.DedupCandidate{ID: int64(100 + i)}
		}
	}
	rc := tasks.NewRC(taskstest.NewFakeRun(context.Background(), tasks.Kind(job.ApplyKind)))
	out, err := DedupReviewHandler(app)(rc, job, results)
	if err != nil {
		t.Fatal(err)
	}
	if out.Applied != 2 || out.Failed != 0 {
		t.Errorf("outcome %+v, want 2 rows applied", out)
	}
	if len(app.verdicts) != 30 || len(app.byIndex) != 29 {
		t.Errorf("applied %d verdicts over %d candidates", len(app.verdicts), len(app.byIndex))
	}
	if _, ok := app.byIndex[7]; ok {
		t.Error("a purged candidate was handed to the applier")
	}
}

// The batch rows carry HEAD's request: system prompt, json mode, token limit.
func TestDedupReviewItems_AreHEADRequests(t *testing.T) {
	inputs := make([]aitypes.DedupPairInput, 26)
	items, err := dedupReviewItems(inputs)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].CustomID == items[1].CustomID {
		t.Fatalf("items %d", len(items))
	}
	r := items[1].Request
	if r.System != aiprompts.DedupReviewSystem || r.Output.Kind != ai.OutputJSONObject || r.MaxOutputTokens != aiprompts.DedupReviewMaxTokens {
		t.Errorf("request is not HEAD's")
	}
	raw, _ := json.Marshal(inputs[25:])
	if r.Messages[0].Parts[0].Text != aiprompts.DedupReviewUser(raw) {
		t.Errorf("row 2 user turn %q", r.Messages[0].Parts[0].Text)
	}
}

// Rows that failed at the provider or do not decode are counted, the rest
// applied; a result stream that breaks applies nothing.
func TestDedupReviewHandler_RowFailuresAndBrokenStream(t *testing.T) {
	payload, _ := json.Marshal(dedupReviewPayload{ByIndex: map[int]int64{0: 1}})
	job := ai.BatchJob{ID: "j1", Payload: payload}
	seq := func(rs []ai.BatchResult, tail error) iter.Seq2[ai.BatchResult, error] {
		return func(yield func(ai.BatchResult, error) bool) {
			for _, r := range rs {
				if !yield(r, nil) {
					return
				}
			}
			if tail != nil {
				yield(ai.BatchResult{}, tail)
			}
		}
	}
	good := ai.BatchResult{CustomID: "a", Text: &ai.TextResponse{Text: `{"verdicts":[{"index":0,"is_duplicate":false}]}`}}
	rows := []ai.BatchResult{good, {CustomID: "b", Err: "rate limited"}, {CustomID: "c", Text: &ai.TextResponse{Text: "{"}}}
	app := &fakeApplier{candidates: map[int64]database.DedupCandidate{1: {ID: 1}}}
	out, err := applyDedupReview(nilLog(), app, job, seq(rows, nil))
	if err != nil || out.Applied != 1 || out.Failed != 2 || len(app.verdicts) != 1 {
		t.Fatalf("outcome %+v, %v, verdicts %d", out, err, len(app.verdicts))
	}
	app = &fakeApplier{}
	if _, err := applyDedupReview(nilLog(), app, job, seq([]ai.BatchResult{good}, errors.New("cut off"))); err == nil || app.calls != 0 {
		t.Fatalf("a broken stream applied: %v, %d calls", err, app.calls)
	}
	if _, err := applyDedupReview(nilLog(), nil, job, seq(nil, nil)); err == nil {
		t.Fatal("no applier must fail the run, not drop the verdicts")
	}
}

// The author dedup batch is one HEAD-prompted row; its handler hands every
// suggestion to the sink under the submitting run's ID, and a batch with no
// usable row is an error that never reaches the sink.
func TestAuthorDedup_SubmitThenApply(t *testing.T) {
	h, f := batchText(t, harnessOptions{})
	f.AnswerBatchItems(func(it ai.BatchItem) ai.BatchResult {
		return ai.BatchResult{CustomID: it.CustomID, Text: &ai.TextResponse{
			Text: `{"suggestions":[{"author_ids":[1,2],"action":"merge","canonical_name":"Harvey Dent"}]}`}}
	})
	inputs := []aitypes.AuthorDiscoveryInput{{ID: 1, Name: "Harvey Dent"}, {ID: 2, Name: "Two-Face"}}
	id, err := h.l.SubmitAuthorDedup(context.Background(), "run-42", inputs)
	if err != nil {
		t.Fatal(err)
	}
	job, results := finished(t, h, f, id)
	if job.ApplyKind != aicaps.JobTypes()["author_dedup_full"].ApplyKind {
		t.Errorf("apply kind %s", job.ApplyKind)
	}
	var source string
	var got []aitypes.AuthorDiscoverySuggestion
	sink := func(_ context.Context, s string, sug []aitypes.AuthorDiscoverySuggestion) error {
		source, got = s, sug
		return nil
	}
	rc := tasks.NewRC(taskstest.NewFakeRun(context.Background(), tasks.Kind(job.ApplyKind)))
	out, err := AuthorDedupHandler(sink)(rc, job, results)
	if err != nil || out.Applied != 1 || source != "run-42" || len(got) != 1 || got[0].CanonicalName != "Harvey Dent" {
		t.Fatalf("outcome %+v, %v; sink got %q %+v", out, err, source, got)
	}

	called := false
	bad := func(yield func(ai.BatchResult, error) bool) {
		yield(ai.BatchResult{CustomID: authorDedupCustomID, Text: &ai.TextResponse{Text: "truncated {"}}, nil)
	}
	_, err = applyAuthorDedup(context.Background(), nilLog(), func(context.Context, string, []aitypes.AuthorDiscoverySuggestion) error {
		called = true
		return nil
	}, job, bad)
	if err == nil || called {
		t.Fatalf("an unusable batch reached the sink: %v, %v", err, called)
	}
}

// The batch apply tasks are what let the router accept a submit: without them
// SubmitBatch refuses before storing anything (results nobody can apply would
// be paid for and dropped). Their kinds are BatchApplyKinds, which include
// aicaps.JobTypes' apply kinds (the two HEAD aijobs types M6 carries).
func TestBatchTasks_EnableSubmitAndCarryTheApplyKinds(t *testing.T) {
	h, f := batchText(t, harnessOptions{noBatchTasks: true})
	_, err := h.l.SubmitAuthorDedup(context.Background(), "run-1", []aitypes.AuthorDiscoveryInput{{ID: 1, Name: "Jim Gordon"}})
	if !errors.Is(err, ai.ErrNoBatchApply) || f.BatchCallCount() != 0 {
		t.Fatalf("submit without apply task: %v, %d batch calls", err, f.BatchCallCount())
	}

	h, _ = batchText(t, harnessOptions{})
	var kinds []string
	for _, d := range BatchTasks(h.caps, BatchDeps{}) {
		kinds = append(kinds, string(d.Kind()))
		if !h.r.HasApplyKind(string(d.Kind())) {
			t.Errorf("the router does not know apply kind %s", d.Kind())
		}
	}
	var want []string
	for _, k := range BatchApplyKinds() {
		want = append(want, string(k))
	}
	if !slices.Equal(kinds, want) {
		t.Fatalf("apply kinds %v, want BatchApplyKinds %v", kinds, want)
	}
	for _, jt := range aicaps.JobTypes() {
		if !slices.Contains(want, jt.ApplyKind) {
			t.Errorf("HEAD job type apply kind %s is not registered", jt.ApplyKind)
		}
	}
}

// Bind finds the handles Register made; on a router without books'
// capabilities it names every missing one.
func TestBind(t *testing.T) {
	h, _ := oneText(t, harnessOptions{})
	got, err := Bind(h.r)
	if err != nil {
		t.Fatal(err)
	}
	if got.FilenameParse.ID() != "books.filename_parse" || got.EmbedText.ID() != "books.embed_text" {
		t.Fatalf("bound %s, %s", got.FilenameParse.ID(), got.EmbedText.ID())
	}
	reg, err := integrations.New(integrations.Options{
		Store: &memInstances{}, NewBatch: func() *storage.Batch { return nil }, Secrets: noSecrets{}, Audit: noAudit{},
	})
	if err != nil {
		t.Fatal(err)
	}
	empty, err := ai.NewRouter(ai.RouterOptions{Registry: reg})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Bind(empty); !errors.Is(err, ai.ErrUnknownCapability) || !strings.Contains(err.Error(), "books.dedup_review") {
		t.Fatalf("bind on an empty router: %v", err)
	}
}

func nilLog() *slog.Logger { return slog.New(slog.DiscardHandler) }

// unionEffects joins two sides' reads and writes, keeps an undeclared side
// out, and refuses a side that declares deletes rather than dropping them.
func TestUnionEffects(t *testing.T) {
	scans := tasks.Res("books", "ai_scans")
	books := tasks.Res("books", "books")
	got := unionEffects(tasks.Writes(scans), tasks.ReadOnly().AlsoReads(books))
	if ws := got.WriteSet(); len(ws) != 1 || ws[0] != scans {
		t.Fatalf("WriteSet = %v, want [%v]", ws, scans)
	}
	if rs := got.ReadSet(); len(rs) != 1 || rs[0] != books {
		t.Fatalf("ReadSet = %v, want [%v]", rs, books)
	}
	if got := unionEffects(tasks.Writes(scans), tasks.Effects{}); len(got.WriteSet()) != 1 {
		t.Fatalf("an undeclared side changed the union: %v", got.WriteSet())
	}
	defer func() {
		if recover() == nil {
			t.Fatal("a side with deletes was joined, want a panic")
		}
	}()
	unionEffects(tasks.Writes(scans), tasks.Writes(books).AlsoDeletes(books))
}

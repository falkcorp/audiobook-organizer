// file: internal/dedup/llm_review_inflight_test.go
// version: 1.0.0
// guid: d85839b2-bdbb-46dc-96f3-7dbb0d0c7c51
// last-edited: 2026-12-08

package dedup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// fakeReviewBatchClient is the OpenAI batch API as aijobs.Submit reaches it.
// Every CreateBatchWithMetadata call is a batch OpenAI bills; createErr makes
// one fail the way a run killed mid-create does (the batch may exist).
type fakeReviewBatchClient struct {
	creates   int
	createErr error
}

func (f *fakeReviewBatchClient) UploadBatchFile(context.Context, []byte) (string, error) {
	return "file", nil
}

func (f *fakeReviewBatchClient) CreateBatchWithMetadata(context.Context, string, string, map[string]string) (string, error) {
	f.creates++
	if f.createErr != nil {
		return "", f.createErr
	}
	return fmt.Sprintf("batch-%d", f.creates), nil
}

// llmReviewWithJobs is llmReviewEngine with a real ai_jobs store and a fake
// batch client, so a run submits end to end without a network.
func llmReviewWithJobs(t *testing.T, n int) (*Engine, *database.PebbleStore, *fakeReviewBatchClient) {
	t.Helper()
	engine := llmReviewEngine(t, n)
	ps, err := database.NewPebbleStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewPebbleStore: %v", err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	engine.SetAIJobsStore(ps)
	client := &fakeReviewBatchClient{}
	engine.aiJobsClient = client
	return engine, ps, client
}

// reviewJobs returns the dedup_review jobs and the candidate count each holds.
func reviewJobs(t *testing.T, ps *database.PebbleStore) map[string]int {
	t.Helper()
	jobs, err := ps.ListAIJobs("dedup_review", "", 0, 0)
	if err != nil {
		t.Fatalf("ListAIJobs: %v", err)
	}
	out := map[string]int{}
	for _, j := range jobs {
		raw, err := ps.GetAIJobPayload(j.ID)
		if err != nil {
			t.Fatalf("GetAIJobPayload: %v", err)
		}
		var p struct {
			ByIndex map[int]int64 `json:"by_index"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		out[j.ID] = len(p.ByIndex)
	}
	return out
}

// A run is killed after its batch was submitted (the op never recorded that it
// finished) and runs again after the restart. The verdicts on those pairs are
// already paid for and on their way, so the re-run must submit nothing.
// Before the fix the re-run listed the same pending pairs and paid for a second
// batch on every one of them.
func TestRunLLMReview_ReRunAfterSubmitPaysForNoSecondBatch(t *testing.T) {
	engine, ps, client := llmReviewWithJobs(t, 5)
	if err := engine.RunLLMReviewWithHooks(context.Background(), LLMReviewHooks{}); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if client.creates != 1 {
		t.Fatalf("first run created %d batches, want 1", client.creates)
	}

	if err := engine.RunLLMReviewWithHooks(context.Background(), LLMReviewHooks{}); err != nil {
		t.Fatalf("re-run: %v", err)
	}
	if client.creates != 1 {
		t.Errorf("re-run created %d batch(es) in all, want the first run's 1: it paid again for pairs already under review", client.creates)
	}
	if jobs := reviewJobs(t, ps); len(jobs) != 1 {
		t.Errorf("dedup_review jobs = %v, want the first run's one", jobs)
	}
}

// A run killed during the batch create leaves its job "pending" (the batch may
// already exist at OpenAI; ReconcileOrphans settles it). Its pairs stay held,
// and pairs no job holds are still reviewed.
func TestRunLLMReview_ReRunAfterAKilledCreateSkipsItsPairsOnly(t *testing.T) {
	engine, ps, client := llmReviewWithJobs(t, 5)
	client.createErr = errors.New("connection reset (the batch may exist)")
	if err := engine.RunLLMReviewWithHooks(context.Background(), LLMReviewHooks{}); err == nil {
		t.Fatal("first run: want the create error")
	}
	client.createErr = nil
	seedCandidate(t, engine.embedStore, "book", "NEW-A", "NEW-B", 0.85)

	if err := engine.RunLLMReviewWithHooks(context.Background(), LLMReviewHooks{}); err != nil {
		t.Fatalf("re-run: %v", err)
	}
	counts := []int{}
	for _, n := range reviewJobs(t, ps) {
		counts = append(counts, n)
	}
	if len(counts) != 2 || counts[0]+counts[1] != 6 || (counts[0] != 1 && counts[1] != 1) {
		t.Errorf("job pair counts = %v, want the killed run's 5 and a re-run batch of only the 1 new pair", counts)
	}
}

// A settled job no longer holds its pairs: once a batch is terminal (here,
// failed at OpenAI without applying anything) the pairs it carried, still
// pending, are reviewed again.
func TestRunLLMReview_ASettledJobReleasesItsPairs(t *testing.T) {
	engine, ps, client := llmReviewWithJobs(t, 3)
	if err := engine.RunLLMReviewWithHooks(context.Background(), LLMReviewHooks{}); err != nil {
		t.Fatalf("first run: %v", err)
	}
	for id := range reviewJobs(t, ps) {
		if err := ps.MarkAIJobFailed(id, "openai batch expired"); err != nil {
			t.Fatalf("MarkAIJobFailed: %v", err)
		}
	}
	if err := engine.RunLLMReviewWithHooks(context.Background(), LLMReviewHooks{}); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if client.creates != 2 {
		t.Errorf("creates = %d, want 2: a failed job's pairs are reviewed again", client.creates)
	}
}

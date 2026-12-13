// file: internal/dedup/llm_review_inflight_test.go
// guid: d85839b2-bdbb-46dc-96f3-7dbb0d0c7c51

package dedup

import (
	"context"
	"testing"
)

// llmReviewWithJobs is llmReviewEngine with a reviewer that accepts submits
// and keeps each job's pairs in flight until settled, as the router's open
// jobs do, so a run submits end to end without a network.
func llmReviewWithJobs(t *testing.T, n int) (*Engine, *fakeReviewer) {
	t.Helper()
	engine := llmReviewEngine(t, n)
	r := &fakeReviewer{}
	engine.llmParser = r
	return engine, r
}

// A run is killed after its batch was submitted (the op never recorded that it
// finished) and runs again after the restart. The verdicts on those pairs are
// already paid for and on their way, so the re-run must submit nothing.
// Before the fix the re-run listed the same pending pairs and paid for a second
// batch on every one of them.
func TestRunLLMReview_ReRunAfterSubmitPaysForNoSecondBatch(t *testing.T) {
	engine, r := llmReviewWithJobs(t, 5)
	if err := engine.RunLLMReviewWithHooks(context.Background(), LLMReviewHooks{}); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if got := r.jobSizes(); len(got) != 1 {
		t.Fatalf("first run submitted %v, want one job", got)
	}

	if err := engine.RunLLMReviewWithHooks(context.Background(), LLMReviewHooks{}); err != nil {
		t.Fatalf("re-run: %v", err)
	}
	if got := r.jobSizes(); len(got) != 1 {
		t.Errorf("jobs after the re-run = %v, want the first run's one: it paid again for pairs already under review", got)
	}
}

// A submit whose provider answer was lost leaves its job open (the batch may
// exist at the provider; the router's poll settles it). Its pairs stay held,
// and pairs no job holds are still reviewed.
func TestRunLLMReview_ReRunAfterAKilledCreateSkipsItsPairsOnly(t *testing.T) {
	engine, r := llmReviewWithJobs(t, 5)
	r.unconfirmed = true
	if err := engine.RunLLMReviewWithHooks(context.Background(), LLMReviewHooks{}); err == nil {
		t.Fatal("first run: want the unconfirmed-submit error")
	}
	seedCandidate(t, engine.embedStore, "book", "NEW-A", "NEW-B", 0.85)

	if err := engine.RunLLMReviewWithHooks(context.Background(), LLMReviewHooks{}); err != nil {
		t.Fatalf("re-run: %v", err)
	}
	counts := r.jobSizes()
	if len(counts) != 2 || counts[0] != 5 || counts[1] != 1 {
		t.Errorf("job pair counts = %v, want the killed run's 5 and a re-run batch of only the 1 new pair", counts)
	}
}

// A settled job no longer holds its pairs: once a batch is terminal (here,
// failed at OpenAI without applying anything) the pairs it carried, still
// pending, are reviewed again.
func TestRunLLMReview_ASettledJobReleasesItsPairs(t *testing.T) {
	engine, r := llmReviewWithJobs(t, 3)
	if err := engine.RunLLMReviewWithHooks(context.Background(), LLMReviewHooks{}); err != nil {
		t.Fatalf("first run: %v", err)
	}
	r.settle() // the batch failed at the provider without applying anything
	if err := engine.RunLLMReviewWithHooks(context.Background(), LLMReviewHooks{}); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if got := r.jobSizes(); len(got) != 2 {
		t.Errorf("jobs = %v, want 2: a failed job's pairs are reviewed again", got)
	}
}

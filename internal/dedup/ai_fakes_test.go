// file: internal/dedup/ai_fakes_test.go
// guid: cecb2f89-3c09-4806-8278-714f6d90e22d

package dedup

import (
	"context"
	"fmt"
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	coreai "github.com/falkcorp/mediacore/integrations/ai"
)

// fakeEmbedder is the engine's EmbedClient without a router: a pinned model,
// a scriptable embed function, a capacity and a readiness answer, and a
// recorder for async submits.
type fakeEmbedder struct {
	model     string
	mu        sync.Mutex
	raw       func(ctx context.Context, texts []string) ([][]float32, error)
	capacity  int
	readiness error
	submitErr error
	submitted [][]aitypes.EmbedBatchItem
}

func newFakeEmbedder(model string) *fakeEmbedder { return &fakeEmbedder{model: model} }

// SetRawEmbedForTest sets what EmbedBatch answers.
func (f *fakeEmbedder) SetRawEmbedForTest(fn func(ctx context.Context, texts []string) ([][]float32, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.raw = fn
}

func (f *fakeEmbedder) Model() string { return f.model }

func (f *fakeEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	f.mu.Lock()
	raw := f.raw
	f.mu.Unlock()
	if raw == nil {
		return nil, fmt.Errorf("fakeEmbedder: no embed function set")
	}
	return raw(ctx, texts)
}

func (f *fakeEmbedder) EmbedOne(ctx context.Context, text string) ([]float32, error) {
	vecs, err := f.EmbedBatch(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vecs) == 0 {
		return nil, fmt.Errorf("no embedding returned")
	}
	return vecs[0], nil
}

func (f *fakeEmbedder) Capacity() int    { return f.capacity }
func (f *fakeEmbedder) Readiness() error { return f.readiness }

func (f *fakeEmbedder) SubmitBatch(_ context.Context, items []aitypes.EmbedBatchItem) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.submitErr != nil {
		return "", f.submitErr
	}
	f.submitted = append(f.submitted, items)
	return fmt.Sprintf("job-%d", len(f.submitted)), nil
}

// fakeReviewer is the engine's LLMReviewer without a router: each submit is
// recorded, and its candidates stay in flight until settle is called, as an
// unsettled router job's payload keeps them.
type fakeReviewer struct {
	mu        sync.Mutex
	disabled  bool
	submitErr error
	// unconfirmed makes the next submit fail the way a submit whose provider
	// answer was lost does (ai.ErrSubmitUnconfirmed): the job is stored and
	// holds its pairs, and the caller gets an error.
	unconfirmed bool
	jobs        []map[int]int64
	settled     int
}

func (f *fakeReviewer) IsEnabled() bool { return !f.disabled }

func (f *fakeReviewer) SubmitDedupReview(_ context.Context, inputs []aitypes.DedupPairInput, byIndex map[int]int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.submitErr != nil {
		return "", f.submitErr
	}
	f.jobs = append(f.jobs, byIndex)
	id := fmt.Sprintf("review-%d", len(f.jobs))
	if f.unconfirmed {
		f.unconfirmed = false
		return id, fmt.Errorf("%w: job %s: connection reset", coreai.ErrSubmitUnconfirmed, id)
	}
	return id, nil
}

func (f *fakeReviewer) DedupReviewInFlight(context.Context) (map[int64]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	held := map[int64]bool{}
	for _, j := range f.jobs[f.settled:] {
		for _, id := range j {
			held[id] = true
		}
	}
	return held, nil
}

// settle marks every job submitted so far as settled (applied or failed).
func (f *fakeReviewer) settle() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settled = len(f.jobs)
}

var (
	_ EmbedClient = (*fakeEmbedder)(nil)
	_ LLMReviewer = (*fakeReviewer)(nil)
)

// jobSizes is the pair count of each submitted job, in submit order.
func (f *fakeReviewer) jobSizes() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]int, 0, len(f.jobs))
	for _, j := range f.jobs {
		out = append(out, len(j))
	}
	return out
}

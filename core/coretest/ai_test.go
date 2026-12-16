// file: core/coretest/ai_test.go
// guid: 4a9e2c71-0d3b-4f86-b5e8-1c7f93a6d204

package coretest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai"
)

// The FakeAI is public SDK: apps script it in their own tests, so its contract
// is tested here rather than only through the router tests that use it.

var (
	_ ai.Backend       = (*FakeAI)(nil)
	_ ai.TextGenerator = (*FakeAI)(nil)
	_ ai.Embedder      = (*FakeAI)(nil)
	_ ai.Transcriber   = (*FakeAI)(nil)
	_ ai.BatchBackend  = (*FakeAI)(nil)
)

func TestFakeAI_CapsAndHealth(t *testing.T) {
	f := NewFakeAI().SetCaps(ai.BackendCaps{Models: []string{"m1"}, Labels: []string{"local"}})
	ctx := context.Background()
	if h := f.Health(ctx); h.Status != integrations.HealthOK {
		t.Fatalf("Health = %v, want OK", h.Status)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	caps, err := f.Caps(ctx)
	if err != nil || len(caps.Models) != 1 || caps.Models[0] != "m1" {
		t.Fatalf("Caps = %+v, %v", caps, err)
	}
	caps.Models[0] = "mutated"
	if again, _ := f.Caps(ctx); again.Models[0] != "m1" {
		t.Fatal("Caps must return a copy")
	}
	boom := errors.New("boom")
	f.FailCaps(boom)
	if _, err := f.Caps(ctx); !errors.Is(err, boom) {
		t.Fatalf("FailCaps: err = %v", err)
	}
	f.FailCaps(nil)
	if _, err := f.Caps(ctx); err != nil {
		t.Fatalf("FailCaps(nil) must restore: %v", err)
	}
	if n := f.CapsCalls(); n != 4 {
		t.Fatalf("CapsCalls = %d, want 4", n)
	}
}

func TestFakeAI_ScriptsAnswerInOrderAndRepeatTheLastStep(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")
	f := NewFakeAI().ScriptText(
		FakeAIStep{Text: "one", Model: "reported"},
		FakeAIStep{Err: boom},
		FakeAIStep{Text: "last"},
	)
	got, err := f.Generate(ctx, "asked", ai.TextRequest{System: "s"})
	if err != nil || got.Text != "one" || got.Model != "reported" || got.FinishReason != "stop" {
		t.Fatalf("step 1 = %+v, %v", got, err)
	}
	if _, err := f.Generate(ctx, "asked", ai.TextRequest{}); !errors.Is(err, boom) {
		t.Fatalf("step 2 err = %v, want boom", err)
	}
	for range 2 {
		got, err = f.Generate(ctx, "asked", ai.TextRequest{})
		if err != nil || got.Text != "last" || got.Model != "asked" {
			t.Fatalf("last step = %+v, %v", got, err)
		}
	}

	// An unscripted kind answers empty and successfully.
	emb, err := f.Embed(ctx, "e", ai.EmbedRequest{Inputs: []string{"a"}})
	if err != nil || len(emb.Vectors) != 0 || emb.Model != "e" {
		t.Fatalf("empty embed script = %+v, %v", emb, err)
	}
	f.ScriptEmbed(FakeAIStep{Vectors: [][]float32{{1, 2}}})
	if emb, err = f.Embed(ctx, "e", ai.EmbedRequest{}); err != nil || len(emb.Vectors) != 1 {
		t.Fatalf("scripted embed = %+v, %v", emb, err)
	}
	f.ScriptTranscribe(FakeAIStep{Transcript: "hello", Duration: time.Second})
	tr, err := f.Transcribe(ctx, "w", ai.TranscribeRequest{Language: "en"})
	if err != nil || tr.Text != "hello" || tr.Duration != time.Second {
		t.Fatalf("transcribe = %+v, %v", tr, err)
	}
	f.ScriptTranscribe(FakeAIStep{Err: boom})
	if _, err := f.Transcribe(ctx, "w", ai.TranscribeRequest{}); !errors.Is(err, boom) {
		t.Fatalf("transcribe err = %v", err)
	}
	f.ScriptEmbed(FakeAIStep{Err: boom})
	if _, err := f.Embed(ctx, "e", ai.EmbedRequest{}); !errors.Is(err, boom) {
		t.Fatalf("embed err = %v", err)
	}

	if n := f.CallCount(ai.KindText); n != 4 {
		t.Fatalf("CallCount(text) = %d, want 4", n)
	}
	calls := f.Calls()
	if len(calls) != 9 || calls[0].Text.System != "s" || calls[0].Model != "asked" ||
		calls[6].Transcribe.Language != "en" {
		t.Fatalf("Calls = %+v", calls)
	}
}

func TestFakeAI_LatencyAndBlockHonourTheContext(t *testing.T) {
	block := make(chan struct{})
	f := NewFakeAI().ScriptText(FakeAIStep{Block: block, Text: "released"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.Generate(ctx, "m", ai.TextRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("blocked call with a cancelled context: err = %v", err)
	}
	close(block)
	if got, err := f.Generate(context.Background(), "m", ai.TextRequest{}); err != nil || got.Text != "released" {
		t.Fatalf("released call = %+v, %v", got, err)
	}

	f.ScriptEmbed(FakeAIStep{Latency: time.Hour})
	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := f.Embed(ctx, "m", ai.EmbedRequest{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("latency past the deadline: err = %v", err)
	}
	f.ScriptTranscribe(FakeAIStep{Latency: time.Millisecond, Transcript: "late"})
	if got, err := f.Transcribe(context.Background(), "m", ai.TranscribeRequest{}); err != nil || got.Text != "late" {
		t.Fatalf("short latency = %+v, %v", got, err)
	}
}

func TestFakeAI_BatchLifecycle(t *testing.T) {
	ctx := context.Background()
	f := NewFakeAI()
	items := []ai.BatchItem{{CustomID: "a"}, ai.EmbedItem("b", ai.EmbedRequest{Inputs: []string{"x", "y"}})}
	h, err := f.SubmitBatch(ctx, "m", items, map[string]string{"job": "1"})
	if err != nil || h == "" {
		t.Fatalf("SubmitBatch = %q, %v", h, err)
	}
	st, err := f.BatchStatus(ctx, h)
	if err != nil || st.Phase != ai.BatchInProgress || st.Total != 2 {
		t.Fatalf("BatchStatus = %+v, %v", st, err)
	}
	if _, err := f.BatchResults(ctx, h); err == nil {
		t.Fatal("results of a batch in progress must fail")
	}
	f.CompleteBatch(h)
	seq, err := f.BatchResults(ctx, h)
	if err != nil {
		t.Fatalf("BatchResults: %v", err)
	}
	var got []ai.BatchResult
	for r, err := range seq {
		if err != nil {
			t.Fatalf("result err: %v", err)
		}
		got = append(got, r)
	}
	if len(got) != 2 || got[0].Text == nil || got[0].Text.Text != "a" ||
		got[1].Embed == nil || len(got[1].Embed.Vectors) != 2 {
		t.Fatalf("default answers = %+v", got)
	}
	for range seq {
		break // an early stop must not panic
	}

	f.AnswerBatchItems(func(it ai.BatchItem) ai.BatchResult {
		return ai.BatchResult{CustomID: it.CustomID, Text: &ai.TextResponse{Text: "custom"}}
	})
	seq, _ = f.BatchResults(ctx, h)
	for r := range seq {
		if r.Text == nil || r.Text.Text != "custom" {
			t.Fatalf("AnswerBatchItems result = %+v", r)
		}
	}

	found, err := f.FindBatches(ctx, map[string]string{"job": "1"})
	if err != nil || len(found) != 1 || found[0] != h {
		t.Fatalf("FindBatches = %v, %v", found, err)
	}
	if none, _ := f.FindBatches(ctx, map[string]string{"job": "2"}); len(none) != 0 {
		t.Fatalf("FindBatches with other tags = %v", none)
	}
	if tags := f.RemoteBatchTags(h); tags["job"] != "1" {
		t.Fatalf("RemoteBatchTags = %v", tags)
	}
	if f.RemoteBatchTags("nope") != nil {
		t.Fatal("RemoteBatchTags of an unknown batch must be nil")
	}
	if err := f.CancelBatch(ctx, h); err != nil {
		t.Fatalf("CancelBatch: %v", err)
	}
	if p, ok := f.RemoteBatchPhase(h); !ok || p != ai.BatchCanceled {
		t.Fatalf("phase after cancel = %v, %v", p, ok)
	}
	if _, ok := f.RemoteBatchPhase("nope"); ok {
		t.Fatal("RemoteBatchPhase of an unknown batch must report false")
	}
	if c := f.CancelCalls(); len(c) != 1 || c[0] != h {
		t.Fatalf("CancelCalls = %v", c)
	}
	f.FailBatch(h)
	if p, _ := f.RemoteBatchPhase(h); p != ai.BatchFailed {
		t.Fatalf("phase after FailBatch = %v", p)
	}
	f.CompleteBatch("nope") // unknown handle: no effect, no panic

	var ie *integrations.Error
	if _, err := f.BatchStatus(ctx, "nope"); !errors.As(err, &ie) || ie.Class != integrations.ClassNotFound {
		t.Fatalf("BatchStatus unknown = %v", err)
	}
	if _, err := f.BatchResults(ctx, "nope"); !errors.As(err, &ie) || ie.Class != integrations.ClassNotFound {
		t.Fatalf("BatchResults unknown = %v", err)
	}
	if err := f.CancelBatch(ctx, "nope"); !errors.As(err, &ie) || ie.Class != integrations.ClassNotFound {
		t.Fatalf("CancelBatch unknown = %v", err)
	}
	if n := f.BatchCallCount(); n != 11 {
		t.Fatalf("BatchCallCount = %d, want 11", n)
	}
	if rb := f.RemoteBatches(); len(rb) != 1 || rb[0] != h {
		t.Fatalf("RemoteBatches = %v", rb)
	}
}

func TestFakeAI_SubmitFailuresAndLostResponses(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("refused")
	f := NewFakeAI().FailSubmit(boom, nil, boom)
	if _, err := f.SubmitBatch(ctx, "m", nil, nil); !errors.Is(err, boom) {
		t.Fatalf("first submit err = %v", err)
	}
	if _, err := f.SubmitBatch(ctx, "m", nil, nil); err != nil {
		t.Fatalf("nil entry must succeed: %v", err)
	}
	for range 2 { // the last entry repeats
		if _, err := f.SubmitBatch(ctx, "m", nil, nil); !errors.Is(err, boom) {
			t.Fatalf("repeated last err = %v", err)
		}
	}
	if n := len(f.RemoteBatches()); n != 1 {
		t.Fatalf("a refused submit must reach no remote batch: %d", n)
	}

	f.FailSubmit().LoseSubmitResponse(true)
	h, err := f.SubmitBatch(ctx, "m", nil, map[string]string{"k": "v"})
	if !errors.Is(err, ErrFakeSubmitLost) || h != "" {
		t.Fatalf("lost submit = %q, %v", h, err)
	}
	if found, _ := f.FindBatches(ctx, map[string]string{"k": "v"}); len(found) != 1 {
		t.Fatalf("the orphan must be findable by tag: %v", found)
	}
}

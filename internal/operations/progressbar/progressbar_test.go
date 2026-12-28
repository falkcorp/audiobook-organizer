// file: internal/operations/progressbar/progressbar_test.go
// guid: 9d4e1f2a-3b5c-4d6e-8f7a-1b2c3d4e5f60

package progressbar

import (
	"strings"
	"testing"
)

type recordedFrame struct {
	current int
	total   int
	message string
}

type fakeSink struct {
	frames []recordedFrame
}

func (f *fakeSink) UpdateProgress(current, total int, message string) error {
	f.frames = append(f.frames, recordedFrame{current, total, message})
	return nil
}

func TestBar_ZeroItemsStillAdvances(t *testing.T) {
	r := &fakeSink{}
	p := New(r, 0)
	p.Start("starting")
	p.Finalize("finalizing")
	p.Done("done")

	if got, want := len(r.frames), 3; got != want {
		t.Fatalf("frames: got %d want %d", got, want)
	}
	if r.frames[0].total != 2 {
		t.Fatalf("total: got %d want 2 (n+2 with n=0)", r.frames[0].total)
	}
	if r.frames[0].current != 0 || r.frames[1].current != 1 || r.frames[2].current != 2 {
		t.Fatalf("current progression wrong: %+v", r.frames)
	}
	for _, f := range r.frames {
		if f.total == 0 {
			t.Fatalf("total must never be 0 (would render 0/0)")
		}
	}
}

func TestBar_CountsStartItemsFinalizeDone(t *testing.T) {
	r := &fakeSink{}
	p := New(r, 3)
	p.Start("start")
	p.StepN(1, "a")
	p.StepN(2, "b")
	p.StepN(3, "c")
	p.Finalize("finalize")
	p.Done("done")

	wantCurrents := []int{0, 1, 2, 3, 4, 5}
	for i, f := range r.frames {
		if f.current != wantCurrents[i] {
			t.Errorf("frame %d current: got %d want %d", i, f.current, wantCurrents[i])
		}
		if f.total != 5 {
			t.Errorf("frame %d total: got %d want 5", i, f.total)
		}
	}
}

func TestBar_StepNClamps(t *testing.T) {
	r := &fakeSink{}
	p := New(r, 10)
	p.StepN(15, "way past end") // should clamp to 10
	if r.frames[0].current != 10 {
		t.Errorf("StepN clamp: got %d want 10", r.frames[0].current)
	}
	p.StepN(-3, "negative") // should clamp to 0
	if r.frames[1].current != 0 {
		t.Errorf("StepN negative clamp: got %d want 0", r.frames[1].current)
	}
}

func TestBar_LargeNUsesTwoDecimals(t *testing.T) {
	r := &fakeSink{}
	p := New(r, 308857)
	p.StepN(1088, "Clearing fingerprints 1088/308857 (cleared=1088)")
	msg := r.frames[0].message
	if !strings.Contains(msg, "%") {
		t.Fatalf("expected percent in message, got %q", msg)
	}
	if !strings.Contains(msg, ".") {
		t.Errorf("expected two-decimal pct for large N, got %q", msg)
	}
}

func TestBar_SmallNUsesZeroDecimals(t *testing.T) {
	r := &fakeSink{}
	p := New(r, 5)
	p.StepN(2, "step 2/5")
	msg := r.frames[0].message
	if strings.Contains(msg, ".") {
		t.Errorf("expected zero-decimal pct for small N, got %q", msg)
	}
}

func TestBar_NilSafe(t *testing.T) {
	var p *Bar
	// Should not panic on any method.
	p.Start("x")
	p.StepN(1, "x")
	p.Finalize("x")
	p.Done("x")

	r2 := &fakeSink{}
	p2 := &Bar{r: nil, n: 1, total: 3}
	_ = r2
	p2.Start("x") // r nil — should no-op without panic
}

func TestBar_NegativeNClampedToZero(t *testing.T) {
	r := &fakeSink{}
	p := New(r, -10)
	if p.total != 2 {
		t.Errorf("negative n should clamp to 0 (total=2), got total=%d", p.total)
	}
	p.Start("s")
	p.Done("d")
	if r.frames[len(r.frames)-1].total != 2 {
		t.Fatalf("expected wire total 2, got %d", r.frames[len(r.frames)-1].total)
	}
}

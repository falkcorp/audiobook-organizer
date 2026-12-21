// file: internal/chaptercopy/chaptercopy.go
// guid: b23c0f19-0d5d-4b42-a6dd-215c36a73327

// Package chaptercopy decides whether two audio files are the same recording
// closely enough that one's chapter markers fit the other, and copies them.
//
// Owner rule (2026-12-20): when two copies of a book have the exact same
// length and the same first 90 seconds, the chapters of the copy that has
// them may be used for the copy that does not, even when that copy is not
// the one with the best metadata. Duplicate merges keep the copy with the
// best metadata, which is often an .mp3 or .mp4 with no markers, while the
// merged-away .m4b had them.
//
// Both checks are measured, never assumed from tags:
//   - Length: ffprobe container durations within LengthToleranceSec.
//   - Opening: the first MatchWindowSec decoded to 8 kHz mono. Identical PCM
//     is a match outright; otherwise the two loudness envelopes (20 ms frames)
//     must correlate at MinCorrelation or better at an offset of at most
//     MaxOffsetSec, so the same audio in another codec still matches but a
//     different recording, a different narrator or a shifted intro does not.
package chaptercopy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audioutil"
)

const (
	// LengthToleranceSec is how far apart the two container durations may be.
	LengthToleranceSec = 1.0
	// MatchWindowSec is the opening compared.
	MatchWindowSec = 90
	// MinCorrelation is the least envelope correlation that counts as the same audio.
	MinCorrelation = 0.97
	// MaxOffsetSec is the largest start offset between the two openings.
	MaxOffsetSec = 0.2
	// MinChapters is the fewest markers worth copying (one marker is no chapter list).
	MinChapters = 2

	sampleRate = 8000
	frameLen   = 160 // 20 ms at 8 kHz
	probeLimit = 2 * time.Minute
)

// Tools names the binaries; empty means the one on PATH.
type Tools struct{ FFprobe, FFmpeg string }

// Verdict is the outcome of Compare, every measurement kept so a refusal
// says why in numbers.
type Verdict struct {
	Match         bool                `json:"match"`
	Reason        string              `json:"reason,omitempty"`
	TargetSec     float64             `json:"target_sec"`
	SourceSec     float64             `json:"source_sec"`
	IdenticalPCM  bool                `json:"identical_pcm"`
	Correlation   float64             `json:"correlation"`
	OffsetSec     float64             `json:"offset_sec"`
	SourceMarkers int                 `json:"source_markers"`
	TargetMarkers int                 `json:"target_markers"`
	Chapters      []audioutil.Chapter `json:"-"`
}

// Refusal reasons.
const (
	ReasonLength       = "length_differs"
	ReasonOpening      = "opening_differs"
	ReasonNoMarkers    = "source_has_no_chapters"
	ReasonOutOfRange   = "chapters_past_target_end"
	ReasonTargetHasOwn = "target_has_its_own_chapters"
)

// Compare measures target against source and, on a match, returns the
// source's markers in Verdict.Chapters. An error is a probe or decode
// failure; a mismatch is a Verdict with Match false and a Reason.
func Compare(ctx context.Context, t Tools, target, source string) (Verdict, error) {
	var v Verdict
	var err error
	if v.TargetSec, err = duration(ctx, t, target); err != nil {
		return v, err
	}
	if v.SourceSec, err = duration(ctx, t, source); err != nil {
		return v, err
	}
	src, err := markers(ctx, t, source)
	if err != nil {
		return v, err
	}
	own, err := markers(ctx, t, target)
	if err != nil {
		return v, err
	}
	v.SourceMarkers, v.TargetMarkers = len(src), len(own)
	switch {
	case len(own) >= MinChapters:
		v.Reason = ReasonTargetHasOwn
		return v, nil
	case len(src) < MinChapters:
		v.Reason = ReasonNoMarkers
		return v, nil
	case math.Abs(v.TargetSec-v.SourceSec) > LengthToleranceSec:
		v.Reason = ReasonLength
		return v, nil
	case src[len(src)-1].EndSec > v.TargetSec+LengthToleranceSec:
		v.Reason = ReasonOutOfRange
		return v, nil
	}
	a, err := opening(ctx, t, target)
	if err != nil {
		return v, err
	}
	b, err := opening(ctx, t, source)
	if err != nil {
		return v, err
	}
	v.IdenticalPCM, v.Correlation, v.OffsetSec = SameOpening(a, b)
	if !v.IdenticalPCM && (v.Correlation < MinCorrelation || math.Abs(v.OffsetSec) > MaxOffsetSec) {
		v.Reason = ReasonOpening
		return v, nil
	}
	v.Match, v.Chapters = true, src
	return v, nil
}

// SameOpening compares two 8 kHz mono s16le buffers: identical bytes, or the
// best envelope correlation and the offset (seconds, b relative to a) it was
// found at, searching up to one second either way.
func SameOpening(a, b []byte) (identical bool, corr, offsetSec float64) {
	if len(a) > 0 && sha256.Sum256(a) == sha256.Sum256(b) {
		return true, 1, 0
	}
	ea, eb := envelope(a), envelope(b)
	maxLag := sampleRate / frameLen // one second of frames
	best, bestLag := math.Inf(-1), 0
	for lag := -maxLag; lag <= maxLag; lag++ {
		if c, ok := pearson(ea, eb, lag); ok && c > best {
			best, bestLag = c, lag
		}
	}
	if math.IsInf(best, -1) {
		return false, 0, 0
	}
	return false, best, float64(bestLag*frameLen) / sampleRate
}

// envelope is the log RMS of each 20 ms frame.
func envelope(pcm []byte) []float64 {
	n := len(pcm) / 2 / frameLen
	out := make([]float64, n)
	for f := range n {
		var sum float64
		for i := range frameLen {
			s := float64(int16(binary.LittleEndian.Uint16(pcm[(f*frameLen+i)*2:])))
			sum += s * s
		}
		out[f] = math.Log1p(math.Sqrt(sum / frameLen))
	}
	return out
}

// pearson correlates a[i] with b[i+lag] over their overlap. ok is false when
// the overlap is under half of a, or either side is flat (silence matches
// nothing).
func pearson(a, b []float64, lag int) (float64, bool) {
	lo, hi := max(0, -lag), min(len(a), len(b)-lag)
	if hi-lo < len(a)/2 || hi-lo < 2 {
		return 0, false
	}
	var sa, sb float64
	for i := lo; i < hi; i++ {
		sa += a[i]
		sb += b[i+lag]
	}
	n := float64(hi - lo)
	ma, mb := sa/n, sb/n
	var num, va, vb float64
	for i := lo; i < hi; i++ {
		x, y := a[i]-ma, b[i+lag]-mb
		num += x * y
		va += x * x
		vb += y * y
	}
	if va == 0 || vb == 0 {
		return 0, false
	}
	return num / math.Sqrt(va*vb), true
}

func duration(ctx context.Context, t Tools, path string) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, probeLimit)
	defer cancel()
	return audioutil.ProbeDurationSeconds(ctx, t.FFprobe, path)
}

func markers(ctx context.Context, t Tools, path string) ([]audioutil.Chapter, error) {
	ctx, cancel := context.WithTimeout(ctx, probeLimit)
	defer cancel()
	return audioutil.ProbeChapters(ctx, t.FFprobe, path)
}

// opening decodes the first MatchWindowSec of path to 8 kHz mono s16le.
func opening(ctx context.Context, t Tools, path string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, probeLimit)
	defer cancel()
	bin := t.FFmpeg
	if bin == "" {
		bin = "ffmpeg"
	}
	cmd := exec.CommandContext(ctx, bin, "-v", "error", "-nostdin", "-i", path,
		"-t", strconv.Itoa(MatchWindowSec), "-vn", "-ac", "1", "-ar", strconv.Itoa(sampleRate),
		"-f", "s16le", "-")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("decode the opening of %s: %w: %s", path, err, errb.String())
	}
	if out.Len() < sampleRate*2*10 {
		return nil, errors.New("decode the opening of " + path + ": under 10 seconds of audio")
	}
	return out.Bytes(), nil
}

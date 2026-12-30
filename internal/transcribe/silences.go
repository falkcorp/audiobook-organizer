// file: internal/transcribe/silences.go
// guid: 08498485-0d28-49a5-a91a-9c6c93b95aa3

package transcribe

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
)

// SilenceProbe turns a timed path job (PathWindow.Silence) into a silence probe:
// the worker cuts the window and answers where it is silent
// (BatchResult.Silences) instead of transcribing it. No model runs, so a probe
// costs the worker one decode of the window.
//
// A silence is at least MinSec seconds in which no sample is louder than NoiseDB
// dBFS. A silence the window cuts through is reported up to the cut, so a caller
// that probes a whole file overlaps its windows by at least MinSec and joins what
// touches.
type SilenceProbe struct {
	NoiseDB float64 // -90 to -10
	MinSec  float64 // 0.1 to 60
}

// The bounds are the worker's (check_silences in scripts/whisper_path_pipeline.py).
func (p SilenceProbe) valid() bool {
	return p.NoiseDB >= -90 && p.NoiseDB <= -10 && p.MinSec >= 0.1 && p.MinSec <= 60
}

// Silence is one silent stretch of a probed window. Start and End are seconds
// from the START OF THE WINDOW, like Segment's.
type Silence struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

const (
	// errSilenceProbeInvalid is the worker's own answer to a malformed probe, given
	// by the client before anything is sent.
	errSilenceProbeInvalid = PathErrBadRequest + pathErrSeparator + "silences_invalid"
	// errSilencesNotReported is the per-job error for a probe whose answer has no
	// usable silences: the worker does not do probes (an older build started after
	// the /health that admitted it). It is a fault of the worker, never "this
	// window has no silence".
	errSilencesNotReported = PathErrWorkerMisconfigured + pathErrSeparator + "silences_not_reported"
)

// decodeSilences reads the "silences" of one probe answer: a list of stretches
// in time order that do not overlap, [] for a window with none. Anything else is
// an error, and one bad entry spoils the list: a boundary missing from it would be
// read as "nothing there".
func decodeSilences(raw json.RawMessage) ([]Silence, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return nil, fmt.Errorf("silences is not an array")
	}
	var items []struct {
		Start *float64 `json:"start"`
		End   *float64 `json:"end"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	out := make([]Silence, 0, len(items))
	prev := 0.0
	for i, it := range items {
		if it.Start == nil || it.End == nil {
			return nil, fmt.Errorf("silence %d: start and end are required", i)
		}
		if *it.Start < prev || *it.End <= *it.Start || math.IsInf(*it.End, 0) {
			return nil, fmt.Errorf("silence %d: [%v, %v] is out of order", i, *it.Start, *it.End)
		}
		prev = *it.End
		out = append(out, Silence{Start: *it.Start, End: *it.End})
	}
	return out, nil
}

// pathSilenceRefusal is pathWindowRefusal plus the capability a probe needs. A
// worker without it would transcribe the window and say nothing about silence.
func pathSilenceRefusal(g gatedEndpoint) string {
	if r := pathWindowRefusal(g); r != "" {
		return r
	}
	if !g.Health.PathSilences {
		return "does not advertise path_silences (worker older than the silence-probe release)"
	}
	return ""
}

// PathSilencesAvailable is PathWindowsAvailable for silence probes.
func PathSilencesAvailable(ctx context.Context) (ok bool, reason string) {
	return pathCapabilityAvailable(ctx,
		func(h remoteHealth) bool { return h.PathPipeline && h.PathWindows && h.PathSilences }, pathSilenceRefusal)
}

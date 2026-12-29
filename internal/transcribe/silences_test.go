// file: internal/transcribe/silences_test.go
// guid: b4f44600-6d9c-47dc-86d7-95b66a03e8b7

package transcribe

import (
	"context"
	"math"
	"reflect"
	"testing"
)

var probe = SilenceProbe{NoiseDB: -35, MinSec: 1.5}

func silenceHealth() map[string]any {
	return pathHealth(map[string]any{"path_windows": true, "path_silences": true})
}

func probeJobs(t *testing.T, p SilenceProbe, offsets map[string]float64) map[string]PathJob {
	jobs := timedJobs(t, offsets)
	for _, j := range jobs {
		j.Window.Silence = &p
	}
	return jobs
}

func TestSilenceProbe_SendsTheProbeAndSurvivesTheJournal(t *testing.T) {
	w := newPathWorker(t, silenceHealth())
	w.respond = func(id string, job map[string]any) map[string]any {
		found := []map[string]any{}
		if id == "some" {
			found = append(found, map[string]any{"start": 0, "end": 2}, map[string]any{"start": 7.5, "end": 20})
		}
		return map[string]any{"text": "", "error": nil, "offset": job["offset"], "clip_seconds": 20, "silences": found}
	}
	useEndpoints(t, 0, w.srv.URL)
	jobs := probeJobs(t, probe, map[string]float64{"some": 0, "none": 590})
	j := newMapJournal()
	for run := range 2 {
		res, err := TranscribeByPathBatch(context.Background(), jobs, BatchOptions{Journal: j})
		if err != nil {
			t.Fatal(err)
		}
		if got := res["some"].Silences; !reflect.DeepEqual(got, []Silence{{0, 2}, {7.5, 20}}) || res["some"].ClipSeconds != 20 {
			t.Errorf("run %d: some = %+v", run, res["some"])
		}
		if got := res["none"].Silences; got == nil || len(got) != 0 {
			t.Errorf("run %d: a window with no silence must be an empty list, got %#v", run, got)
		}
	}
	if w.postCount() != 1 || j.len() != 2 {
		t.Errorf("POSTs=%d journal=%d, want the second run served from the journal", w.postCount(), j.len())
	}
	got := w.jobsSeen()["none"]
	if !reflect.DeepEqual(got["silences"], map[string]any{"noise_db": -35.0, "min_s": 1.5}) || got["offset"] != 590.0 || got["segments"] != nil {
		t.Errorf("request job = %v", got)
	}
}

func TestSilenceProbe_IsNeverSentToAWorkerWithoutIt(t *testing.T) {
	w := newPathWorker(t, pathHealth(map[string]any{"path_windows": true}))
	useEndpoints(t, 0, w.srv.URL)
	_, err := TranscribeByPathBatch(context.Background(), probeJobs(t, probe, map[string]float64{"k": 0}), BatchOptions{})
	requireTransport(t, err, "path_silences")
	if ok, reason := PathSilencesAvailable(context.Background()); ok || reason == "" || w.postCount() != 0 {
		t.Errorf("available=%t reason=%q posts=%d", ok, reason, w.postCount())
	}
	cur := newPathWorker(t, silenceHealth())
	useEndpoints(t, 0, w.srv.URL, cur.srv.URL)
	if ok, reason := PathSilencesAvailable(context.Background()); !ok {
		t.Errorf("not available: %s", reason)
	}
}

func TestSilenceProbe_AnAnswerWithoutUsableSilencesIsAWorkerFaultNotNoSilence(t *testing.T) {
	w := newPathWorker(t, silenceHealth())
	w.respond = func(id string, job map[string]any) map[string]any {
		a := map[string]any{"text": "Chapter One", "error": nil, "offset": job["offset"]}
		switch id {
		case "null":
			a["silences"] = nil
		case "backwards":
			a["silences"] = []map[string]any{{"start": 5, "end": 4}}
		case "overlap":
			a["silences"] = []map[string]any{{"start": 1, "end": 4}, {"start": 3, "end": 6}}
		}
		return a
	}
	useEndpoints(t, 0, w.srv.URL)
	j := newMapJournal()
	res, err := TranscribeByPathBatch(context.Background(),
		probeJobs(t, probe, map[string]float64{"absent": 0, "null": 0, "backwards": 0, "overlap": 0}), BatchOptions{Journal: j})
	if err != nil {
		t.Fatal(err)
	}
	for id, r := range res {
		if !IsNoAnswer(r.Error) || r.Text != "" || r.Silences != nil {
			t.Errorf("%s: %+v, want a deferral", id, r)
		}
	}
	if len(res) != 4 || j.len() != 0 {
		t.Errorf("results=%d journal=%d, want 4 and 0", len(res), j.len())
	}
}

func TestSilenceProbe_OutOfRangeIsAnsweredWithoutSending(t *testing.T) {
	w := newPathWorker(t, silenceHealth())
	useEndpoints(t, 0, w.srv.URL)
	for _, p := range []SilenceProbe{{}, {NoiseDB: 0, MinSec: 1}, {NoiseDB: -35, MinSec: 0}, {NoiseDB: math.NaN(), MinSec: 1}, {NoiseDB: -35, MinSec: math.Inf(1)}} {
		res, err := TranscribeByPathBatch(context.Background(), probeJobs(t, p, map[string]float64{"k": 0}), BatchOptions{})
		if err != nil || res["k"].Error != "bad_request: silences_invalid" {
			t.Errorf("%+v: res=%+v err=%v", p, res["k"], err)
		}
	}
	if w.postCount() != 0 {
		t.Errorf("%d POSTs, want 0", w.postCount())
	}
}

func TestSilenceProbe_HasItsOwnJournalKey(t *testing.T) {
	jobs := timedJobs(t, map[string]float64{"k": 30})
	seen := map[string]string{pathSignature(jobs["k"]): "transcript"}
	for name, p := range map[string]SilenceProbe{"probe": probe, "louder": {-30, 1.5}, "shorter": {-35, 1}} {
		j := jobs["k"]
		j.Window = &PathWindow{Offset: 30, Silence: &p}
		sig := pathSignature(j)
		if other, dup := seen[sig]; dup {
			t.Errorf("%s shares a journal key with %s", name, other)
		}
		seen[sig] = name
	}
}

# file: scripts/tests/test_whisper_silences.py
# guid: eb354ccc-7fc6-44da-b217-5cdfe98d88c4
#
# Tests for the silence probe: a path job with "silences", which the worker cuts like
# any timed job, listens to with ffmpeg's silencedetect and never transcribes. The Go
# client is internal/transcribe/path.go; the consumer looks for chapter breaks.

import math
import pathlib
import shutil
import struct
import sys
import unittest
import wave

try:
    import pytest
    from fastapi import FastAPI
    from fastapi.testclient import TestClient
except ImportError as exc:  # pragma: no cover - dependency-gated
    raise unittest.SkipTest(f"whisper silence tests need fastapi+httpx+pytest ({exc})")

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent.parent))
import whisper_path_pipeline as wpp  # noqa: E402

RATE = 16000
PROBE = {"noise_db": -35, "min_s": 1.0}
needs_ffmpeg = pytest.mark.skipif(shutil.which("ffmpeg") is None, reason="ffmpeg is not installed")


def _write(path, parts):
    """A WAV of (seconds, amplitude) parts: a 440 Hz tone, or digital silence for 0."""
    frames = bytearray()
    for seconds, amp in parts:
        for i in range(int(seconds * RATE)):
            frames += struct.pack("<h", int(amp * math.sin(2 * math.pi * 440 * i / RATE)))
    with wave.open(str(path), "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(RATE)
        w.writeframes(bytes(frames))


@pytest.fixture
def post(tmp_path, monkeypatch):
    """POST jobs for Knightfall.wav, 14 s: silent on [0,2), [6,9) and [12,14), with a
    half-second pause at 10 s that is too short to count."""
    monkeypatch.setenv(wpp.REQUIRE_MOUNT_ENV, "0")
    monkeypatch.setenv(wpp.PATH_MAP_ENV, f"/lib={tmp_path}")
    _write(
        tmp_path / "Knightfall.wav",
        [(2, 0), (4, 12000), (3, 0), (1, 12000), (0.5, 0), (1.5, 12000), (2, 0)],
    )
    pipeline = wpp.PathPipeline()
    heard = []

    def transcribe(wav, want_segments=False):
        heard.append(wav)
        return "Chapter One"

    def send(transcribe=transcribe, **jobs):
        app = FastAPI()
        wpp.install_path_routes(
            app, lambda js, deadline: pipeline.run_path_jobs(js, deadline, transcribe)
        )
        body = {k: {"path": "/lib/Knightfall.wav", "seconds": 20, **v} for k, v in jobs.items()}
        r = TestClient(app).post("/transcribe-path-batch", json={"jobs": body})
        assert r.status_code == 200
        return r.json()["results"]

    send.heard = heard
    return send


def _near(silences, want):
    assert len(silences) == len(want), silences
    for got, (start, end) in zip(silences, want):
        assert abs(got["start"] - start) < 0.05 and abs(got["end"] - end) < 0.05, silences


@needs_ffmpeg
def test_a_probe_answers_the_silences_and_transcribes_nothing(post):
    res = post(k={"offset": 0, "silences": PROBE})["k"]
    assert (res["text"], res["error"], res["offset"]) == ("", None, 0.0)
    assert abs(res["clip_seconds"] - 14) < 0.05
    _near(res["silences"], [(0, 2), (6, 9), (12, 14)])
    assert post.heard == []


@needs_ffmpeg
def test_times_are_the_clips_and_a_silence_the_clip_cuts_is_reported_up_to_the_cut(post):
    res = post(k={"offset": 4, "seconds": 4, "silences": PROBE})["k"]
    _near(res["silences"], [(2, 4)])


@needs_ffmpeg
def test_a_clip_with_no_silence_answers_an_empty_list(post):
    assert post(k={"offset": 2.5, "seconds": 3, "silences": PROBE})["k"]["silences"] == []


@needs_ffmpeg
def test_a_shorter_minimum_finds_the_short_pause(post):
    res = post(k={"offset": 9.2, "seconds": 2, "silences": {"noise_db": -35, "min_s": 0.3}})["k"]
    _near(res["silences"], [(0.8, 1.3)])


@needs_ffmpeg
def test_a_probe_past_the_end_is_the_callers_bad_request(post):
    res = post(k={"offset": 500, "silences": PROBE})["k"]
    assert res == {"text": "", "error": "bad_request: offset_past_end"}


@needs_ffmpeg
def test_a_decoder_that_cannot_start_does_not_stop_a_probe(post):
    def broken(wav, want_segments=False):
        raise wpp.ChildFaultError("no model", starting=True, category=wpp.CAT_MODEL_LOAD_FAILED)

    res = post(broken, a={}, b={"offset": 0, "silences": PROBE}, c={})
    assert res["a"]["error"].startswith("worker_misconfigured")
    assert len(res["b"]["silences"]) == 3
    assert res["c"]["error"].startswith("worker_misconfigured")


@pytest.mark.parametrize(
    "extra",
    [
        {"offset": 0, "silences": None},
        {"offset": 0, "silences": {}},
        {"offset": 0, "silences": {"noise_db": -35}},
        {"offset": 0, "silences": {**PROBE, "af": "volume=2"}},
        {"offset": 0, "silences": {"noise_db": "-35", "min_s": 1}},
        {"offset": 0, "silences": {"noise_db": -35, "min_s": True}},
        {"offset": 0, "silences": {"noise_db": 0, "min_s": 1}},
        {"offset": 0, "silences": {"noise_db": -35, "min_s": 0}},
        {"offset": 0, "segments": True, "silences": PROBE},
        {"silences": PROBE},
    ],
)
def test_a_malformed_probe_is_a_bad_request(post, extra):
    assert post(k=extra)["k"] == {"text": "", "error": "bad_request: silences_invalid"}
    assert post.heard == []


def test_a_silence_with_no_end_line_ends_with_the_clip_and_times_stay_inside_it():
    log = (
        "[silencedetect @ 0x1] silence_start: -0.0123\n"
        "[silencedetect @ 0x1] silence_end: 1.5 | silence_duration: 1.5123\n"
        "[silencedetect @ 0x1] silence_start: 8.25\n"
    )
    assert wpp.parse_silences(log, 10.0) == [
        {"start": 0.0, "end": 1.5},
        {"start": 8.25, "end": 10.0},
    ]
    assert wpp.parse_silences("no silence here", 10.0) == []


def test_health_says_this_worker_takes_probes():
    assert wpp.PathPipeline().path_health(probe=False)["path_silences"] is True

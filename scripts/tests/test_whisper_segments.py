# file: scripts/tests/test_whisper_segments.py
# version: 1.0.0
# guid: 3f6a1d92-8c07-4b5e-a41d-9e2b7c053f68
# last-edited: 2026-12-03
#
# Tests for the timed path job: a job that carries "offset" (cut the clip that many
# seconds into the file) and "segments": true (answer the timestamped segments of the
# clip), as scripts/whisper_path_pipeline.py serves it for both Whisper workers. The
# Go client is internal/transcribe/path.go; the consumer is the chapter-boundary check.
#
# What is pinned here, because each is the way this goes quietly wrong:
#   * an untimed job's request and answer are unchanged (extract_clip is still called
#     with two arguments, the answer has exactly {"text","error"});
#   * the offset reaches ffmpeg as an INPUT seek, and a clip cut past the end of the file
#     is bad_request: offset_past_end, not the durable ffmpeg_error verdict;
#   * the worker echoes the offset it applied (the client discards a timed answer
#     without it: an older worker would have cut from the start of the file);
#   * segments are plain finite floats and three fields, whatever the backend produced
#     (a NaN would make the whole response fail to serialise);
#   * a backend that gives no segments leaves the key out, never [] ("no speech").
#
# Real-ffmpeg tests skip when ffmpeg is not installed, unless
# WHISPER_TESTS_REQUIRE_FFMPEG=1 (CI), where test_whisper_server_cpu fails instead.

import json
import math
import os
import pathlib
import shutil
import struct
import sys
import tempfile
import types
import unittest
import wave

try:
    import pytest
    from fastapi import FastAPI
    from fastapi.testclient import TestClient
except ImportError as exc:  # pragma: no cover - dependency-gated
    raise unittest.SkipTest(f"whisper segment tests need fastapi+httpx+pytest ({exc})")

HERE = pathlib.Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))  # the spawned decode child imports whisper_fake_backend by name
sys.path.insert(0, str(HERE.parent))
import whisper_decode_child as wdc  # noqa: E402
import whisper_path_pipeline as wpp  # noqa: E402
import whisper_server as ws  # noqa: E402

HAS_FFMPEG = shutil.which("ffmpeg") is not None

OWLS = {"start": 0.0, "end": 2.5, "text": "Chapter One: The Court of Owls"}
YEAR_ONE = {"start": 2.5, "end": 6.0, "text": "Year One"}


# ── shape_segments ───────────────────────────────────────────────────────────


def test_dict_and_object_segments_are_reduced_to_three_fields_in_milliseconds():
    mlx = {
        "id": 0,
        "seek": 0,
        "start": 0.0004,
        "end": 2.50049,
        "text": " Chapter One: The Court of Owls ",
        "tokens": [1, 2, 3],
        "avg_logprob": -0.2,
        "words": [{"word": "Chapter"}],
    }
    faster = types.SimpleNamespace(
        id=1, start=2.5, end=6.0, text=" Year One", words=None, avg_logprob=-0.1
    )
    assert wpp.shape_segments([mlx, faster]) == [
        {"start": 0.0, "end": 2.5, "text": "Chapter One: The Court of Owls"},
        YEAR_ONE,
    ]


@pytest.mark.parametrize(
    "bad",
    [
        {"start": float("nan"), "end": 1.0, "text": "Robin"},
        {"start": 0.0, "end": float("nan"), "text": "Robin"},
        {"start": 0.0, "end": float("inf"), "text": "Robin"},
        {"start": -0.5, "end": 1.0, "text": "Robin"},
        {"start": 3.0, "end": 2.0, "text": "Robin"},
        {"start": None, "end": 2.0, "text": "Robin"},
        {"start": True, "end": 2.0, "text": "Robin"},
        {"start": "0", "end": 2.0, "text": "Robin"},
        {"start": 0.0, "end": 2.0, "text": None},
        {"start": 0.0, "end": 2.0},
        "not a segment",
        None,
    ],
)
def test_an_unusable_segment_is_dropped_and_the_good_ones_survive(bad, caplog):
    out = wpp.shape_segments([OWLS, bad, YEAR_ONE])
    assert out == [OWLS, YEAR_ONE]
    # What leaves is always valid JSON in the strict sense Starlette serialises with.
    json.dumps(out, allow_nan=False)
    assert "dropped 1 unusable" in caplog.text


def test_no_segments_is_an_empty_list_and_equal_times_are_kept():
    assert wpp.shape_segments(None) == []
    assert wpp.shape_segments([]) == []
    zero = {"start": 4.0, "end": 4.0, "text": "Hush"}
    assert wpp.shape_segments([zero]) == [zero]


def test_a_transcript_is_its_text_and_segments_of_reads_only_what_it_carries():
    t = wpp.Transcript("Year One", [YEAR_ONE])
    assert t == "Year One" and isinstance(t, str) and len(t) == 8
    assert json.dumps({"text": t}) == '{"text": "Year One"}'
    assert wpp.segments_of(t) == [YEAR_ONE]
    assert wpp.segments_of("Year One") is None, "a plain str reports nothing"
    assert wpp.segments_of(wpp.Transcript("silence", [])) == []
    assert wpp.segments_of(t.strip()) is None, "a str operation makes new text, without segments"


# ── request validation ───────────────────────────────────────────────────────


@pytest.mark.parametrize("value", [0, 0.0, 5, 125.5, wpp.MAX_OFFSET_SECONDS])
def test_a_valid_offset_is_a_float(value):
    got = wpp.check_offset(value)
    assert got == value and isinstance(got, float)


@pytest.mark.parametrize(
    "value",
    [-1, -0.001, True, False, "5", None, [], {}, float("nan"), float("inf"), -float("inf"), 1e9],
)
def test_an_invalid_offset_is_bad_request_offset_invalid(value):
    with pytest.raises(wpp.PathJobError) as e:
        wpp.check_offset(value)
    assert e.value.wire == "bad_request: offset_invalid"


@pytest.mark.parametrize("value", [1, 0, "true", None, "yes", []])
def test_segments_must_be_a_boolean(value):
    with pytest.raises(wpp.PathJobError) as e:
        wpp.check_segments_flag(value)
    assert e.value.wire == "bad_request: segments_invalid"


@pytest.mark.parametrize(
    "job,want",
    [
        ({"path": "p", "seconds": 5}, (None, False)),
        ({"path": "p", "seconds": 5, "offset": 0}, (0.0, False)),
        ({"path": "p", "seconds": 5, "segments": True}, (None, True)),
        ({"path": "p", "seconds": 5, "segments": False}, (None, False)),
        ({"path": "p", "seconds": 20, "offset": 12.25, "segments": True}, (12.25, True)),
    ],
)
def test_check_window_reads_both_optional_keys(job, want):
    assert wpp.PathPipeline().check_window(job) == want


# ── the pipeline over HTTP ───────────────────────────────────────────────────


@pytest.fixture
def lib(tmp_path, monkeypatch):
    monkeypatch.setenv(wpp.REQUIRE_MOUNT_ENV, "0")
    root = tmp_path / "share"
    (root / "books" / "Wayne").mkdir(parents=True)
    (root / "books" / "Wayne" / "Year One.m4b").write_bytes(b"x")
    monkeypatch.setenv(wpp.PATH_MAP_ENV, f"/lib/Gotham={root}")
    return wpp.PathPipeline()


def _client(pipeline, transcribe):
    """The path routes over `pipeline`, extraction stubbed to record how it was called.

    The stub clip holds no audio: the transcribe callback decides the answer."""
    calls: list[tuple] = []

    def extract(src, seconds, *rest):
        calls.append((os.path.basename(src), seconds, *rest))
        d = tempfile.mkdtemp(prefix="seg-clip-")
        wav = pathlib.Path(d) / "clip.wav"
        wav.write_bytes(b"clip")
        return d, str(wav)

    pipeline.extract_clip = extract
    app = FastAPI()
    wpp.install_path_routes(
        app, lambda jobs, deadline: pipeline.run_path_jobs(jobs, deadline, transcribe)
    )
    return TestClient(app), calls


def _job(**extra):
    return {"path": "/lib/Gotham/books/Wayne/Year One.m4b", "seconds": 20, **extra}


def test_an_untimed_job_is_cut_and_answered_exactly_as_before(lib):
    client, calls = _client(lib, lambda wav: wpp.Transcript("Year One", [YEAR_ONE]))
    res = client.post("/transcribe-path-batch", json={"jobs": {"k": _job()}}).json()["results"]
    # The backend HAD segments; a job that did not ask gets none, and no offset echo.
    assert res["k"] == {"text": "Year One", "error": None}
    assert calls == [("Year One.m4b", 20)], "two-argument call: the extractor is untouched"


def test_a_timed_job_is_cut_at_its_offset_and_answered_with_segments_and_the_echo(lib):
    client, calls = _client(lib, lambda wav: wpp.Transcript("x", [OWLS, YEAR_ONE]))
    res = client.post(
        "/transcribe-path-batch", json={"jobs": {"k": _job(offset=125.5, segments=True)}}
    ).json()["results"]
    assert res["k"] == {
        "text": "x",
        "error": None,
        "offset": 125.5,
        "segments": [OWLS, YEAR_ONE],
    }
    assert calls == [("Year One.m4b", 20, 125.5)]


def test_offset_zero_is_still_a_timed_job(lib):
    client, calls = _client(lib, lambda wav: wpp.Transcript("x", [OWLS]))
    res = client.post(
        "/transcribe-path-batch", json={"jobs": {"k": _job(offset=0, segments=True)}}
    ).json()["results"]["k"]
    assert res["offset"] == 0.0 and res["segments"] == [OWLS]
    assert calls == [("Year One.m4b", 20, 0.0)]


def test_segments_without_an_offset_and_an_offset_without_segments(lib):
    client, calls = _client(lib, lambda wav: wpp.Transcript("x", [OWLS]))
    res = client.post(
        "/transcribe-path-batch",
        json={"jobs": {"s": _job(segments=True), "o": _job(offset=7)}},
    ).json()["results"]
    assert res["s"] == {"text": "x", "error": None, "segments": [OWLS]}
    assert res["o"] == {"text": "x", "error": None, "offset": 7.0}


def test_no_speech_is_an_empty_list_and_a_backend_with_no_segments_is_no_key(lib):
    answers = iter([wpp.Transcript("", []), "plain text from a backend with no timestamps"])
    client, _ = _client(lib, lambda wav: next(answers))
    res = client.post(
        "/transcribe-path-batch",
        json={"jobs": {"a": _job(offset=1, segments=True), "b": _job(offset=2, segments=True)}},
    ).json()["results"]
    assert res["a"]["segments"] == []
    assert "segments" not in res["b"], "absent means not reported, never no speech"
    assert res["b"]["offset"] == 2.0


@pytest.mark.parametrize(
    "extra,wire",
    [
        ({"offset": -3}, "bad_request: offset_invalid"),
        ({"offset": "12"}, "bad_request: offset_invalid"),
        ({"offset": True}, "bad_request: offset_invalid"),
        ({"offset": None}, "bad_request: offset_invalid"),
        ({"segments": 1}, "bad_request: segments_invalid"),
        ({"segments": "true"}, "bad_request: segments_invalid"),
    ],
)
def test_a_malformed_window_is_that_jobs_bad_request_and_never_reaches_extraction(lib, extra, wire):
    client, calls = _client(lib, lambda wav: "ok")
    res = client.post(
        "/transcribe-path-batch", json={"jobs": {"bad": _job(**extra), "good": _job()}}
    ).json()["results"]
    assert res["bad"] == {"text": "", "error": wire}
    assert res["good"] == {"text": "ok", "error": None}
    assert calls == [("Year One.m4b", 20)], "only the good job was cut"


def test_python_accepts_nan_in_json_so_the_worker_must_refuse_it(lib):
    client, calls = _client(lib, lambda wav: "ok")
    raw = '{"jobs": {"k": {"path": "/lib/Gotham/books/Wayne/Year One.m4b", "seconds": 20, "offset": NaN}}}'
    res = client.post(
        "/transcribe-path-batch", content=raw, headers={"content-type": "application/json"}
    ).json()["results"]
    assert res["k"]["error"] == "bad_request: offset_invalid" and calls == []


def test_a_backend_that_produced_a_nan_cannot_fail_the_response(lib):
    # The backend's own list is reshaped before it is kept: NaN dropped, the rest sent.
    segs = wpp.shape_segments([{"start": float("nan"), "end": 1.0, "text": "x"}, OWLS])
    client, _ = _client(lib, lambda wav: wpp.Transcript("x", segs))
    r = client.post("/transcribe-path-batch", json={"jobs": {"k": _job(offset=1, segments=True)}})
    assert r.status_code == 200 and r.json()["results"]["k"]["segments"] == [OWLS]


def test_health_advertises_that_this_worker_honours_windows(lib):
    assert lib.path_health()["path_windows"] is True


def test_an_error_answer_carries_neither_offset_nor_segments(lib):
    def boom(wav):
        raise RuntimeError("model exploded: /srv/vault/secret")

    client, _ = _client(lib, boom)
    res = client.post(
        "/transcribe-path-batch", json={"jobs": {"k": _job(offset=4, segments=True)}}
    ).json()["results"]["k"]
    assert set(res) == {"text", "error"} and res["error"].startswith("whisper_error:")
    assert "secret" not in json.dumps(res)


# ── real ffmpeg ──────────────────────────────────────────────────────────────

RATE = 16000


def _loud_then_quiet(path, loud_s, quiet_s):
    """A WAV that is a 440 Hz tone for loud_s seconds, then silence for quiet_s."""
    frames = bytearray()
    for i in range(int(loud_s * RATE)):
        frames += struct.pack("<h", int(12000 * math.sin(2 * math.pi * 440 * i / RATE)))
    frames += b"\0\0" * int(quiet_s * RATE)
    with wave.open(str(path), "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(RATE)
        w.writeframes(bytes(frames))


def _peak_and_frames(wav_path):
    with wave.open(wav_path, "rb") as w:
        n = w.getnframes()
        data = w.readframes(n)
    samples = struct.unpack(f"<{n}h", data)
    return max((abs(s) for s in samples), default=0), n


@pytest.fixture
def two_part_file(tmp_path, monkeypatch):
    monkeypatch.setenv(wpp.REQUIRE_MOUNT_ENV, "0")
    src = tmp_path / "Knightfall.wav"
    _loud_then_quiet(src, loud_s=6, quiet_s=6)  # 12 s: tone on [0,6), silence on [6,12)
    return str(src)


@pytest.mark.skipif(not HAS_FFMPEG, reason="ffmpeg is not installed")
def test_real_ffmpeg_cuts_the_window_at_the_offset(two_part_file):
    p = wpp.PathPipeline()
    cleanup = []
    try:
        d0, wav0 = p.extract_clip(two_part_file, 4)  # untimed: the first 4 s
        d1, wav1 = p.extract_clip(two_part_file, 4, 7.0)  # 4 s starting at 7 s: silence
        d2, wav2 = p.extract_clip(two_part_file, 20, 9.0)  # 20 s asked, 3 s left
        d3, wav3 = p.extract_clip(two_part_file, 4, 4.0)  # [4,8): tone then silence
        cleanup += [d0, d1, d2, d3]
        peak0, n0 = _peak_and_frames(wav0)
        peak1, n1 = _peak_and_frames(wav1)
        _peak2, n2 = _peak_and_frames(wav2)
        peak3, n3 = _peak_and_frames(wav3)
    finally:
        for d in cleanup:
            shutil.rmtree(d, ignore_errors=True)
    assert peak0 > 8000 and abs(n0 - 4 * RATE) < RATE // 10
    assert peak1 < 200, "7 s in is the silent half: the window starts where it was told to"
    assert abs(n1 - 4 * RATE) < RATE // 10
    assert abs(n2 - 3 * RATE) < RATE // 10, "a window that runs off the end is just shorter"
    assert peak3 > 8000 and abs(n3 - 4 * RATE) < RATE // 10


@pytest.mark.skipif(not HAS_FFMPEG, reason="ffmpeg is not installed")
@pytest.mark.parametrize("offset", [12.0, 100.0, 999999.0])
def test_real_ffmpeg_a_window_past_the_end_is_the_callers_bad_request(two_part_file, offset):
    p = wpp.PathPipeline()
    with pytest.raises(wpp.PathJobError) as e:
        p.extract_clip(two_part_file, 5, offset)
    assert e.value.wire == "bad_request: offset_past_end"


def test_the_offset_is_an_input_seek_and_an_untimed_cut_keeps_its_arguments(
    two_part_file, monkeypatch
):
    seen = []

    class Done:
        returncode = 0
        stderr = b""

    def fake_run(argv, **kw):
        seen.append(list(argv))
        with wave.open(argv[-1], "wb") as w:  # a valid, non-empty WAV for validate_wav
            w.setnchannels(1)
            w.setsampwidth(2)
            w.setframerate(RATE)
            w.writeframes(b"\x01\x00" * RATE)
        return Done()

    monkeypatch.setattr(wpp.shutil, "which", lambda *a, **k: "/usr/bin/ffmpeg")
    monkeypatch.setattr(wpp.subprocess, "run", fake_run)
    p = wpp.PathPipeline()
    for fn in (
        lambda: p.extract_clip(two_part_file, 20),
        lambda: p.extract_clip(two_part_file, 20, 125.5),
    ):
        d, _ = fn()
        shutil.rmtree(d, ignore_errors=True)
    untimed, timed = seen
    assert untimed[untimed.index("-ss") + 1] == "0"
    assert timed[timed.index("-ss") + 1] == "125.500"
    for argv in seen:
        assert argv.index("-ss") < argv.index("-i"), "an input seek reads only the window"
        assert argv[argv.index("-t") + 1] == "20"

    # Everything else is identical, so the clip format (and the extract fingerprint) is.
    # (the last argument is the output path, a fresh temp directory each time)
    def strip(argv):
        return [a for i, a in enumerate(argv[:-1]) if i != argv.index("-ss") + 1]

    assert strip(untimed) == strip(timed)


def test_an_empty_clip_at_offset_zero_is_still_the_durable_ffmpeg_verdict(monkeypatch, tmp_path):
    src = tmp_path / "Empty.wav"
    src.write_bytes(b"x")

    class Done:
        returncode = 0
        stderr = b""

    def fake_run(argv, **kw):
        pathlib.Path(argv[-1]).write_bytes(b"RIFF" + b"\0" * 20)  # no frames
        return Done()

    monkeypatch.setattr(wpp.shutil, "which", lambda *a, **k: "/usr/bin/ffmpeg")
    monkeypatch.setattr(wpp.subprocess, "run", fake_run)
    p = wpp.PathPipeline()
    # Offset None and offset 0.0 both start at the start of the file: not "past the end".
    for offset in (None, 0.0):
        with pytest.raises(wpp.PathJobError) as e:
            p.extract_clip(str(src), 5, offset)
        assert e.value.wire == "ffmpeg_error: empty_clip"


# ── the decode child's pipe ──────────────────────────────────────────────────


def _wav(directory, name):
    path = pathlib.Path(directory) / name
    with wave.open(str(path), "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(RATE)
        w.writeframes(b"\x01\x00" * RATE)
    return str(path)


def test_the_decode_child_carries_segments_over_its_pipe_as_plain_data(tmp_path):
    child = wdc.DecodeChild("whisper_fake_backend:make", {}, ready_timeout_s=60.0)
    try:
        child.start()
        timed = child.run(_wav(tmp_path, "timed1.wav"), 20)
        plain = child.run(_wav(tmp_path, "a.wav"), 20)
    finally:
        child.shutdown()
    assert timed == "heard:timed1.wav"
    assert wpp.segments_of(timed) == [OWLS, YEAR_ONE]
    assert plain == "heard:a.wav" and wpp.segments_of(plain) is None
    assert type(plain) is str, "an answer with no segments is the plain str it always was"


# ── the faster-whisper backend ───────────────────────────────────────────────


class _FakeFasterWhisperModel:
    """Yields its segments from a generator, once, as faster-whisper does."""

    def transcribe(self, audio, **kw):
        segs = (
            types.SimpleNamespace(start=s["start"], end=s["end"], text=" " + s["text"], words=None)
            for s in (OWLS, YEAR_ONE)
        )
        return segs, types.SimpleNamespace(language="en")


def test_the_faster_whisper_backend_returns_the_same_text_and_its_segments():
    t = ws.FasterWhisperTranscriber.__new__(ws.FasterWhisperTranscriber)
    t._batched, t._model = None, _FakeFasterWhisperModel()
    out = t.transcribe("clip.wav")
    # The text is what " ".join(...).strip() always gave: segments never rebuild it.
    assert out == " Chapter One: The Court of Owls  Year One".strip()
    assert wpp.segments_of(out) == [OWLS, YEAR_ONE]


if __name__ == "__main__":  # pragma: no cover
    sys.exit(pytest.main([__file__, "-v"]))

# file: scripts/whisper_path_pipeline.py
# guid: c3e91a57-2d84-4f16-b7a9-0e5d8c4b6f13
#
# The path pipeline of a Whisper worker, shared by scripts/whisper_mlx_server.py
# (Mac, MLX) and scripts/whisper_server.py (everything else, faster-whisper).
# Neither server owns this code: it is the backend-independent half of the wire
# contract in internal/transcribe/path.go, and it must behave identically for
# both. What differs per server is only the model behind `transcribe(wav_path)`.
#
# The production server may not decode audio (standing rule), so it sends the
# PATH of a book's first audio file and the worker reads it through its own
# mount of the library, extracts the first N seconds with ffmpeg, and
# transcribes that. Everything here fails CLOSED: an unmapped, traversing or
# unreadable path is a per-job error, never a guess.
#
# What lives here:
#   * the stable per-job error codes (ERR_*), PathJobError, and wire_error: the ONE
#     place that decides what error text leaves the process (see "What leaves the
#     process" below)
#   * WHISPER_PATH_MAP parsing and the path-safety boundary (map_server_path)
#   * the root readability probe
#   * clip extraction (ffmpeg, format allow-list) and WAV validation
#   * request validation, the bounded extraction pool and batch handling
#   * the /health fields the Go gate reads, and the two path routes
#
# What does NOT live here: the model, the inference lock or process, the upload
# endpoints, the bind/port options. Those are the server's.
#
# One PathPipeline per server process. Its settings are instance attributes so a
# test (or a server) can change them; its pools are created lazily.

import asyncio
import concurrent.futures
import errno
import hashlib
import json
import logging
import math
import ntpath
import os
import posixpath
import re
import shutil
import subprocess
import tempfile
import threading
import time
import wave
from collections.abc import Callable
from typing import Annotated, Any

from fastapi import Body, HTTPException, Request
from starlette.responses import JSONResponse

log = logging.getLogger("whisper_path_pipeline")

PATH_MAP_ENV = "WHISPER_PATH_MAP"
DEFAULT_CLIP_SECONDS = 90
MAX_CLIP_SECONDS = 600
# The furthest into a file a job may start its clip: past any real book (about 11.5
# days), and it keeps the number handed to ffmpeg a sane one.
MAX_OFFSET_SECONDS = 1_000_000
# What a silence probe (a job's "silences") may ask for. Louder than -10 dB is not a
# threshold for silence, and 16-bit audio has nothing below -90 dB.
MIN_SILENCE_NOISE_DB = -90.0
MAX_SILENCE_NOISE_DB = -10.0
MIN_SILENCE_SECONDS = 0.1
MAX_SILENCE_SECONDS = 60.0
DEFAULT_EXTRACT_TIMEOUT_S = 120
DEFAULT_EXTRACT_WORKERS = 4
DEFAULT_HEALTH_PATH_TIMEOUT_S = 2.5

# Stable error CODES. internal/plugins/maintenance/intro_transcribe.go maps the
# prefix before the first ": " to a per-book status; free-form ffmpeg stderr
# is never parsed on the Go side. Keep the two lists in step.
#   path_unmapped   path refused, or its mapped root is not readable (lost mount)
#   not_found       mapped root readable but the file is not there
#   ffmpeg_error    ffmpeg failed or produced a WAV that does not parse: a DECODE
#                   verdict about the file (durable on the Go side)
#   ffmpeg_timeout  ffmpeg exceeded the timeout: NOT a verdict (NFS stall), retryable
#   bad_request     malformed job (bad seconds, missing path)
#   whisper_error   inference raised
#   container_rejected  ffmpeg refused the container (not on FORMAT_WHITELIST): a
#                   policy of this worker, not a verdict about the file; non-durable
#   transcribe_timeout  inference did not finish inside the per-clip limit and its
#                   decode process was killed. A verdict about the CLIP, not the
#                   worker. The Go side counts strikes per file and makes the
#                   result permanent at 2.
#   decoder_crashed  the decode process DIED while decoding this clip (a crash or
#                   OOM kill; the next clip gets a fresh one). A verdict about the
#                   CLIP, like transcribe_timeout: counted on the same strike counter.
#   decoder_killed  the decode process was killed from OUTSIDE while on this clip
#                   (SIGKILL or SIGTERM: macOS jetsam under memory pressure, an
#                   operator), or could not be reaped to tell. Not a verdict on its
#                   own: the Go side counts it as a timeout strike, and the file
#                   turns permanent only when a second, DIFFERENT machine (see
#                   machine_id in /health) also times out or is killed on it.
#   request_abandoned  the client's request timeout (X-Whisper-Request-Timeout-S)
#                   passed before this clip started, so it was never run. Not a
#                   verdict about the book: the client has already left, and the
#                   Go side treats it as no answer.
#   worker_misconfigured  this worker cannot do the job at all (ffmpeg not on
#                   PATH, or the inference process cannot START): a fault of the
#                   worker, never a verdict about a book; the Go side defers the
#                   book and writes nothing
ERR_PATH_UNMAPPED = "path_unmapped"
ERR_NOT_FOUND = "not_found"
ERR_FFMPEG = "ffmpeg_error"
ERR_FFMPEG_TIMEOUT = "ffmpeg_timeout"
ERR_BAD_REQUEST = "bad_request"
ERR_WHISPER = "whisper_error"
ERR_WORKER_MISCONFIGURED = "worker_misconfigured"
ERR_CONTAINER_REJECTED = "container_rejected"
ERR_TRANSCRIBE_TIMEOUT = "transcribe_timeout"
ERR_DECODER_CRASHED = "decoder_crashed"
ERR_DECODER_KILLED = "decoder_killed"
ERR_REQUEST_ABANDONED = "request_abandoned"
# This worker's filesystem cannot represent the path the server named (a Windows
# worker and a title with a colon, a trailing dot or a device name). Distinct from
# path_unmapped, which means "not under a mapped root / root lost": the file is
# fine and a POSIX worker can read it. Only a non-POSIX worker emits it.
ERR_PATH_UNREPRESENTABLE = "path_unrepresentable"

# Demuxers ffmpeg may use on a library file. An allow-list, not a deny-list: the
# share is writable by anyone who can drop a file in it, and a planted .m3u8 /
# .sdp / .concat "audio file" would otherwise make ffmpeg's playlist demuxers
# open arbitrary paths on this worker. Names are ffmpeg demuxer names, covering
# every container in intro_transcribe.go's transcribableExtSet (.wma is asf).
# There is no separate "opus" demuxer: Ogg Opus is read by "ogg".
FORMAT_WHITELIST = "mov,mp4,m4a,3gp,3g2,mj2,mp3,flac,ogg,wav,aac,matroska,webm,asf"

# Substrings of ffmpeg stderr that mean the READ failed (a dropped or stalling
# NFS mount), not that the file cannot be decoded. Matched case-insensitively.
IO_FAULT_MARKERS = (
    "input/output error",
    "operation timed out",
    "connection timed out",
    "stale file handle",
    "device not configured",
    "no such device",
    "transport endpoint",
)

# ffmpeg's text when -format_whitelist refuses the input's container.
WHITELIST_REJECTION_MARKER = "not on whitelist"

# WHISPER_PATH_REQUIRE_MOUNT=0 turns off the "mapped root must be a mount point"
# check in root_readable (tests, or a map that deliberately points at a plain
# directory). Read live, default on.
REQUIRE_MOUNT_ENV = "WHISPER_PATH_REQUIRE_MOUNT"

# Every argument that changes the extracted WAV. Hashed into /health's
# extract_fingerprint, which the Go client folds into path-job journal keys
# only (the decode fingerprint is untouched, so upload-path entries stay valid).
# Changing ANY of these orphans every journalled path transcript.
EXTRACT_SETTINGS = {
    "args": [
        "-format_whitelist",
        FORMAT_WHITELIST,
        "-ss",
        "0",
        "-vn",
        "-ac",
        "1",
        "-ar",
        "16000",
        "-f",
        "wav",
    ],
    "max_seconds": MAX_CLIP_SECONDS,
}
EXTRACT_FINGERPRINT = hashlib.sha256(
    json.dumps(EXTRACT_SETTINGS, sort_keys=True).encode()
).hexdigest()[:16]

# Bytes per second of the 16 kHz mono 16-bit PCM this worker extracts; only used
# to estimate the length of an upload whose header cannot be read.
_PCM_BYTES_PER_S = 32000

REQUEST_TIMEOUT_HEADER = "X-Whisper-Request-Timeout-S"
ABANDONED_DETAIL = "the client's request timeout passed before this clip started"
# Larger than any real ceiling; keeps time.monotonic() + n finite for a header
# of absurd length instead of raising OverflowError.
_MAX_REQUEST_TIMEOUT_S = 10**9


# ── What leaves the process ──────────────────────────────────────────────────
#
# Nothing here is authenticated: whoever can reach the port reads every response body
# and /health. The text of an exception, an ffmpeg stderr line, a file name or a
# mapped path can each name a directory under a user profile, a host and share, or a
# token, so none of it may be put in a body. The rule is enforced by construction,
# not by remembering at each site:
#
#   * an error that leaves in a body is ALWAYS wire_error(code, category): a stable
#     code (the ERR_* list above, which the Go client matches on) and then ONE word
#     from a closed set for that code (CODE_CATEGORIES: "path_unmapped: root_unreadable",
#     "ffmpeg_error: invalid_data") or, for a code with a single possible reason, ONE
#     fixed sentence. Nothing the failure itself said can reach it, because wire_error
#     takes no text and refuses a category its code does not list;
#   * the failure's own detail (PathJobError.detail, an exception's text, ffmpeg's
#     stderr line) goes to the worker log only. error_result logs it when a site passes
#     `where`; a refused job (prepare_path_job) is instead logged by log_refusals, ONE
#     line per request that keeps the first detail of each code/category group, so a
#     batch of 1000 refusals is not 1000 lines;
#   * test_whisper_wire_text_guard.py reads every scripts/whisper_*.py and fails on the
#     response shapes it knows how to read (its header lists exactly which); it is a
#     tripwire for the common ways to write a leak, not a proof. The guarantee that no
#     route leaks is the runtime tests, which plant a secret in every failure of every
#     route that exists and look for it in the body.
ERR_INTERNAL = "internal_error"  # a handler failed unexpectedly: the 500 body only

# Why a worker cannot do jobs, shown on /health as child_start_error and in a
# worker_misconfigured answer. A closed set: ChildFaultError and PathJobError refuse
# any other, so a library's message cannot become a category.
CAT_PROCESS_START_FAILED = "process_start_failed"
CAT_START_TIMEOUT = "start_timeout"
CAT_EXITED_DURING_START = "exited_during_start"
CAT_MODEL_LOAD_FAILED = "model_load_failed"
CAT_PROTOCOL_ERROR = "protocol_error"
CAT_PINNED_MODEL_MISMATCH = "pinned_model_mismatch"
CAT_FFMPEG_MISSING = "ffmpeg_missing"
START_CATEGORIES = frozenset(
    {
        CAT_PROCESS_START_FAILED,
        CAT_START_TIMEOUT,
        CAT_EXITED_DURING_START,
        CAT_MODEL_LOAD_FAILED,
        CAT_PROTOCOL_ERROR,
        CAT_PINNED_MODEL_MISMATCH,
        CAT_FFMPEG_MISSING,
    }
)
# A worker-side fault that is not about starting the decode process: the OS would not
# run ffmpeg, or the clip this worker just cut cannot be used (its own temp directory).
# Both are the worker's problem and never a verdict on the book, so they are sent as
# worker_misconfigured, which the Go client defers and retries on another worker.
CAT_SPAWN_FAILED = "spawn_failed"
CAT_TEMP_WAV_UNUSABLE = "temp_wav_unusable"
WORKER_CATEGORIES = START_CATEGORIES | frozenset({CAT_SPAWN_FAILED, CAT_TEMP_WAV_UNUSABLE})

# path_unmapped: the path is refused, or the root it maps to cannot be read. They need
# different operator actions (fix a mount, or fix the map), which is why the word is kept.
CAT_NOT_ABSOLUTE = "not_absolute"
CAT_DOT_DOT = "dot_dot"
CAT_NOT_UNDER_PREFIX = "not_under_prefix"
CAT_ROOT_UNREADABLE = "root_unreadable"
CAT_SYMLINK_ESCAPE = "symlink_escape"
CAT_PATH_MAP_UNSET = "path_map_unset"
CAT_PATH_MAP_INVALID = "path_map_invalid"
CAT_SOURCE_UNREADABLE = "source_unreadable"
CAT_MAPPING_FAILED = "mapping_failed"
# path_unrepresentable: what this worker's filesystem cannot name.
CAT_COMPONENT_TOO_LONG = "component_too_long"
CAT_BAD_CHARACTER = "bad_character"
CAT_TRAILING_DOT_OR_SPACE = "trailing_dot_or_space"
CAT_RESERVED_NAME = "reserved_name"
# bad_request: the shape of the job.
CAT_SECONDS_INVALID = "seconds_invalid"
CAT_PATH_INVALID = "path_invalid"
CAT_PATH_TOO_LONG = "path_too_long"
CAT_JOB_NOT_OBJECT = "job_not_object"
CAT_OFFSET_INVALID = "offset_invalid"
CAT_SEGMENTS_INVALID = "segments_invalid"
CAT_SILENCES_INVALID = "silences_invalid"
# The clip cut at a NON-ZERO offset came out empty: the offset is at or past the end of
# the audio (or the audio there cannot be decoded). It is the CALLER's window that is
# wrong, so it is a bad_request, never the durable ffmpeg_error verdict about the file
# that an empty clip at offset 0 still is.
CAT_OFFSET_PAST_END = "offset_past_end"
# ffmpeg_error: why the clip could not be cut, always about the FILE (a worker-side fault
# is worker_misconfigured). The first two come from checking the WAV ffmpeg wrote; the
# next five from a fixed table over ffmpeg's stderr (FFMPEG_STDERR_CATEGORIES); other is
# stderr the table does not know.
CAT_EMPTY_CLIP = "empty_clip"
CAT_INVALID_WAV = "invalid_wav"
CAT_INVALID_DATA = "invalid_data"
CAT_MOOV_MISSING = "moov_missing"
CAT_NO_AUDIO_STREAM = "no_audio_stream"
CAT_UNSUPPORTED_CODEC = "unsupported_codec"
CAT_TRUNCATED_FILE = "truncated_file"
CAT_PERMISSION_DENIED = "permission_denied"  # reading the SOURCE file
CAT_OTHER = "other"
# ffmpeg_timeout: a read that stalled or faulted, not a verdict on the file.
CAT_IO_FAULT = "io_fault"
CAT_EXTRACT_TIMEOUT = "extract_timeout"
CAT_OS_IO_ERROR = "os_io_error"
# decoder_crashed / decoder_killed: how the decode process went.
CAT_DIED_ON_CLIP = "died_on_clip"
CAT_WRONG_ANSWER = "wrong_answer"
CAT_KILLED_BY_SIGNAL = "killed_by_signal"
CAT_NOT_REAPED = "not_reaped"

# The closed set of words each code may carry after it. A code listed here is always
# sent as "<code>: <category>"; a code not listed has one possible reason and is sent as
# "<code>: <sentence>" (PUBLIC_SENTENCES). Written from the raise sites: add the word
# here when a new site needs one, and the operator learns the reason without the body
# ever carrying the failure's own text.
CODE_CATEGORIES = {
    ERR_PATH_UNMAPPED: frozenset(
        {
            CAT_NOT_ABSOLUTE,
            CAT_DOT_DOT,
            CAT_NOT_UNDER_PREFIX,
            CAT_ROOT_UNREADABLE,
            CAT_SYMLINK_ESCAPE,
            CAT_PATH_MAP_UNSET,
            CAT_PATH_MAP_INVALID,
            CAT_SOURCE_UNREADABLE,
            CAT_MAPPING_FAILED,
        }
    ),
    ERR_PATH_UNREPRESENTABLE: frozenset(
        {CAT_COMPONENT_TOO_LONG, CAT_BAD_CHARACTER, CAT_TRAILING_DOT_OR_SPACE, CAT_RESERVED_NAME}
    ),
    ERR_BAD_REQUEST: frozenset(
        {
            CAT_SECONDS_INVALID,
            CAT_PATH_INVALID,
            CAT_PATH_TOO_LONG,
            CAT_JOB_NOT_OBJECT,
            CAT_OFFSET_INVALID,
            CAT_SEGMENTS_INVALID,
            CAT_SILENCES_INVALID,
            CAT_OFFSET_PAST_END,
        }
    ),
    ERR_FFMPEG: frozenset(
        {
            CAT_EMPTY_CLIP,
            CAT_INVALID_WAV,
            CAT_INVALID_DATA,
            CAT_MOOV_MISSING,
            CAT_NO_AUDIO_STREAM,
            CAT_UNSUPPORTED_CODEC,
            CAT_TRUNCATED_FILE,
            CAT_PERMISSION_DENIED,
            CAT_OTHER,
        }
    ),
    ERR_FFMPEG_TIMEOUT: frozenset({CAT_IO_FAULT, CAT_EXTRACT_TIMEOUT, CAT_OS_IO_ERROR}),
    ERR_DECODER_CRASHED: frozenset({CAT_DIED_ON_CLIP, CAT_WRONG_ANSWER}),
    ERR_DECODER_KILLED: frozenset({CAT_KILLED_BY_SIGNAL, CAT_NOT_REAPED}),
    ERR_WORKER_MISCONFIGURED: WORKER_CATEGORIES,
}

# What ffmpeg's stderr says, as a category: the FIRST row whose text is in the
# lower-cased stderr wins, and stderr no row matches is CAT_OTHER. A fixed table over
# fixed phrases: the stderr itself (which carries the file's path) is never an output.
# The text is matched only AFTER the file's path is removed from it (ffmpeg_stderr_text),
# because a title's folder name ("... Truncated Edition") is not what ffmpeg said.
# Order matters: a specific row goes before a generic one, since a truncated file's
# stderr usually carries both "partial file" and "Invalid data found".
FFMPEG_STDERR_CATEGORIES = (
    ("moov atom not found", CAT_MOOV_MISSING),
    ("partial file", CAT_TRUNCATED_FILE),
    ("end of file", CAT_TRUNCATED_FILE),
    ("truncated", CAT_TRUNCATED_FILE),
    ("invalid data found", CAT_INVALID_DATA),
    ("does not contain any stream", CAT_NO_AUDIO_STREAM),
    ("matches no streams", CAT_NO_AUDIO_STREAM),
    ("unknown decoder", CAT_UNSUPPORTED_CODEC),
    ("decoder (codec", CAT_UNSUPPORTED_CODEC),
    ("unsupported codec", CAT_UNSUPPORTED_CODEC),
    ("permission denied", CAT_PERMISSION_DENIED),
)

# One sentence for each code that has no category: it has a single possible reason.
PUBLIC_SENTENCES = {
    ERR_NOT_FOUND: "the file was not found on this worker",
    ERR_WHISPER: "transcription failed on this worker",
    ERR_CONTAINER_REJECTED: "this worker does not accept the file's container",
    ERR_TRANSCRIBE_TIMEOUT: "transcription did not finish in time and was stopped",
    ERR_REQUEST_ABANDONED: ABANDONED_DETAIL,
    ERR_INTERNAL: "the worker failed while handling the request",
}


def all_public_sentences() -> frozenset:
    """Every text wire_error can put after a code (the sentences and every category)."""
    words = frozenset().union(*CODE_CATEGORIES.values())
    return frozenset(PUBLIC_SENTENCES.values()) | words


def ffmpeg_stderr_text(stderr: bytes, paths: tuple[str, ...] = ()) -> str:
    """ffmpeg's stderr, lower-cased, with every occurrence of each of `paths` removed.

    ffmpeg prints the path it was given, which is the book's folder and file name, so a
    phrase in a title ("Truncated Edition", "Permission Denied") would otherwise be read
    as something ffmpeg said. Each path is removed as written and with its separators
    flipped (a Windows build may print either), longest first, so a path that contains
    another is removed whole."""
    text = stderr.decode("utf-8", "replace").lower()
    spellings = set()
    for path in paths:
        if path:
            spellings |= {path, path.replace("/", "\\"), path.replace("\\", "/")}
    for spelling in sorted(spellings, key=len, reverse=True):
        text = text.replace(spelling.lower(), " ")
    return text


def ffmpeg_stderr_category(stderr: bytes, paths: tuple[str, ...] = ()) -> str:
    """The category of an ffmpeg failure, from its stderr by FFMPEG_STDERR_CATEGORIES,
    matched over the stderr with `paths` (the source file, the clip) removed."""
    text = ffmpeg_stderr_text(stderr, paths)
    for phrase, category in FFMPEG_STDERR_CATEGORIES:
        if phrase in text:
            return category
    return CAT_OTHER


def wire_error(code: str, category: str | None = None) -> str:
    """THE sanitizer: the one error text that may leave the process in an HTTP body.

    "<code>: <category>" for a code in CODE_CATEGORIES (the category is required and
    must be one that code lists), "<code>: <sentence>" for any other known code (which
    takes no category). It takes no free text, so there is nothing to scrub: a path, a
    stderr line or an exception message cannot get in. The Go side reads the code (the
    text before the first ": ") and nothing else (PathErrorCode), and stores the rest
    as the book's detail."""
    allowed = CODE_CATEGORIES.get(code)
    if allowed is not None:
        if category not in allowed:
            raise ValueError(f"{category!r} is not a category of {code!r}")
        return f"{code}: {category}"
    if code not in PUBLIC_SENTENCES:
        raise ValueError(f"unknown error code {code!r}")
    if category is not None:
        raise ValueError(f"{code!r} takes no category")
    return f"{code}: {PUBLIC_SENTENCES[code]}"


LOCAL_MODEL_PREFIX = "local:"

# The verdict for each model setting this process has been asked about, kept from the
# first answer. A worker asks at startup (both mains log the label), so the answer is the
# one the filesystem gave THEN: a directory that later disappears (a removable or network
# drive) or a working directory that changes cannot flip a label mid-process, which Go
# would read as an identity change and which would put the raw path on the wire.
_LOCAL_MODEL_VERDICTS: dict[str, bool] = {}
_LOCAL_MODEL_LOCK = threading.Lock()


def _names_a_local_path(value: str) -> bool:
    """Lexical: a rooted, drive, UNC, home or relative-dot path, on any platform. A
    hub id ("Systran/faster-whisper-small") starts with none of these. os.path.isabs is
    not used: on Windows since Python 3.13 it is false for "/opt/models/x", which is
    still a path on this machine."""
    return value.startswith(("/", "\\", "~", ".")) or bool(ntpath.splitdrive(value)[0])


def is_local_model(value: str) -> bool:
    """True when a model setting names something on THIS machine's disk: a path written
    as one (rooted with "/" or "\\", a drive or UNC path, "~..." or "./..."/"../..."),
    on any platform, or a name that is an existing directory (a bare "my-model" next to
    the worker). A hub repo id ("Systran/faster-whisper-small", "mlx-community/...")
    contains a "/" but is neither, and a short name ("base.en") names nothing local.

    Decided once per value, the first time it is asked about, and kept: the directory
    check is not repeated, so the answer does not change while the process runs."""
    with _LOCAL_MODEL_LOCK:
        verdict = _LOCAL_MODEL_VERDICTS.get(value)
        if verdict is None:
            verdict = _names_a_local_path(value) or os.path.isdir(value)
            _LOCAL_MODEL_VERDICTS[value] = verdict
        return verdict


def public_model_name(value: str) -> str:
    """The model name a body may carry: `value` itself when it is a hub repo id or a
    short name, and "local:<first 16 hex of sha256 of the raw value>" when it names a
    local path (a directory under a user profile, say), since every answer and /health
    would otherwise tell any caller where the worker keeps its files. A stable label: the
    same path is the same label, and a different path another one, so a journal row
    still says which model produced it. The decode fingerprint hashes the RAW value, so
    it is unchanged by this."""
    if not is_local_model(value):
        return value
    return LOCAL_MODEL_PREFIX + hashlib.sha256(value.encode("utf-8")).hexdigest()[:16]


class PathJobError(Exception):
    """A per-job failure carrying one of the stable ERR_* codes.

    `detail` is for the worker log only (str(e) is "code: detail", which is what the
    log lines print); what the caller is told is `wire`, built from the code and its
    category alone. A code with a closed category set (CODE_CATEGORIES) needs one."""

    def __init__(self, code: str, detail: str, *, category: str | None = None):
        wire_error(code, category)  # refuses an unknown code or category at construction
        super().__init__(f"{code}: {detail}")
        self.code = code
        self.detail = detail
        self.category = category

    @property
    def wire(self) -> str:
        return wire_error(self.code, self.category)


class ChildFaultError(RuntimeError):
    """The inference process could not START: a fault of THIS WORKER, never a
    statement about the clip being decoded (no clip was ever sent to it).
    `starting` is True for exactly that case, and it is the case where every later
    clip in the same request would hit the same wall, so callers stop sending it
    clips. A decode process that DIES while decoding a clip is not this: that is a
    verdict about the clip (PathJobError, decoder_crashed), because a clip that
    deterministically kills it must be able to settle. The flag stays so a
    handler can tell the two apart if a start-less fault is ever raised again."""

    def __init__(self, message: str, *, starting: bool, category: str):
        if category not in START_CATEGORIES:
            raise ValueError(f"unknown start category {category!r}")
        super().__init__(message)
        self.starting = starting
        # Required, one of START_CATEGORIES: the fixed word /health shows as
        # child_start_error and a job answer carries. The message, which can carry a
        # path or a library's exception text, goes to the log only.
        self.category = category


def misconfigured_error(e: "ChildFaultError") -> dict:
    """The job answer for a worker that cannot decode: worker_misconfigured and the
    fault's category word, NEVER the exception text (see wire_error). The caller has
    already logged the fault."""
    return error_result(PathJobError(ERR_WORKER_MISCONFIGURED, str(e), category=e.category))


# Limits on what a network request may ask for. The Go client never comes near
# them (it sends whisper_batch_size jobs, default 16, with book-ID keys and
# absolute library paths); they exist so a request that is not the Go client's
# cannot make this worker allocate or queue without bound.
MAX_PATH_CHARS = 4096  # PATH_MAX on the server that names these files
MAX_KEY_CHARS = 512
MAX_JOBS_PER_REQUEST = 1024
MAX_BODY_BYTES = 8 * 1024 * 1024

# Windows will not name a file with these as its base name, with or without an
# extension ("NUL.m4b" is the NUL device). The superscript digits count too.
_NT_RESERVED = frozenset(
    {"con", "prn", "aux", "nul", "conin$", "conout$"}
    | {f"{dev}{n}" for dev in ("com", "lpt") for n in "0123456789\u00b9\u00b2\u00b3"}
)
_NT_BAD_CHARS = frozenset('<>:"|?*\\')
# Beyond this a Windows path needs the \\?\ form for tools that are not
# long-path aware (ffmpeg's manifest is not known to be).
NT_EXTENDED_FROM = 240


def _is_nt(pathmod: Any) -> bool:
    return getattr(pathmod, "__name__", "") == "ntpath"


def component_problem(part: str, pathmod: Any = None) -> PathJobError | None:
    """Why `part` (one component of a SERVER path) cannot safely be appended to a
    local root on this worker's filesystem, as the path_unrepresentable error to raise,
    or None. Its category is the word the caller is told; its detail is for the worker
    log.

    On POSIX every component the server can have is addressable, so this is None.
    On Windows a component from the network is hostile input to an API that
    rewrites names: a backslash is a separator the server's own "/" split never
    saw, ":" is a drive or an alternate data stream, a trailing dot or space is
    stripped (so ".. " IS ".."), and a device name opens the device, not a file.
    A path refused here exists on the server, so the caller reports it as
    path_unrepresentable (retried, never a verdict on the book)."""
    pathmod = pathmod or os.path
    if not _is_nt(pathmod):
        return None
    if len(part) > 255:
        return PathJobError(
            ERR_PATH_UNREPRESENTABLE,
            "component is longer than 255 characters",
            category=CAT_COMPONENT_TOO_LONG,
        )
    if any(ord(c) < 32 or c in _NT_BAD_CHARS for c in part):
        return PathJobError(
            ERR_PATH_UNREPRESENTABLE,
            "component has a character Windows cannot use in a name",
            category=CAT_BAD_CHARACTER,
        )
    if part[-1] in ". ":
        return PathJobError(
            ERR_PATH_UNREPRESENTABLE,
            "component ends with a dot or a space, which Windows strips",
            category=CAT_TRAILING_DOT_OR_SPACE,
        )
    if part.split(".", 1)[0].rstrip(" ").lower() in _NT_RESERVED:
        return PathJobError(
            ERR_PATH_UNREPRESENTABLE,
            "component is a reserved Windows device name",
            category=CAT_RESERVED_NAME,
        )
    return None


def strip_extended_prefix(path: str) -> str:
    r"""Drop a Windows extended-length prefix: \\?\C:\x gives C:\x and
    \\?\UNC\h\s\x gives \\h\s\x (a no-op on any other string). realpath may
    hand back either spelling of the same file."""
    if path[:8].upper() == "\\\\?\\UNC\\":
        return "\\\\" + path[8:]
    if path.startswith(("\\\\?\\", "\\\\.\\")):
        return path[4:]
    return path


def to_extended(path: str) -> str:
    r"""The extended-length (\\?\) spelling of an absolute Windows path (a no-op
    if it already is one)."""
    if path.startswith("\\\\?\\"):
        return path
    if path.startswith("\\\\"):
        return "\\\\?\\UNC\\" + path[2:]
    return "\\\\?\\" + path


def is_within(root: str, path: str, pathmod: Any = None) -> bool:
    """True when `path` is `root` or lies under it, by whole components. Both
    must already be absolute and resolved. Case-insensitive on Windows (NTFS and
    SMB are), exact on POSIX."""
    pathmod = pathmod or os.path
    sep = pathmod.sep
    r, p = strip_extended_prefix(root), strip_extended_prefix(path)
    if _is_nt(pathmod):
        r, p = ntpath.normcase(r), ntpath.normcase(p)
    r, p = r.rstrip(sep), p.rstrip(sep)
    return p == r or p.startswith(r + sep)


def _parse_local_root(label: str, local: str, pathmod: Any) -> str:
    """Validate and normalise the LOCAL side of one map entry for `pathmod`'s flavor.

    `label` is "entry N". Error text never quotes the entry: it is what /health
    shows to any caller, and a local side can name a host and share."""
    if _is_nt(pathmod):
        drive, rest = ntpath.splitdrive(local)
        extended = local.startswith(("\\\\?\\", "\\\\.\\"))
        unc = drive.startswith("\\\\")
        if unc and "\\" not in drive[2:]:
            drive = ""  # \\host with no share is not a path
        # A bare drive ("X:") is drive-RELATIVE: it resolves against the process's
        # per-drive working directory. A UNC share root has an empty rest and is fine.
        if not drive or extended or (rest[:1] not in ("\\", "/") and not (unc and rest == "")):
            raise ValueError(
                f"{label}: the local side must be a drive path (X:\\dir, with the backslash) "
                "or a UNC share (\\\\host\\share\\dir), without a \\\\?\\ prefix"
            )
        if ".." in ntpath.normcase(local).replace("/", "\\").split("\\"):
            raise ValueError(f"{label}: the local side must be absolute with no '..'")
        return ntpath.normpath(local)
    if not local.startswith("/") or ".." in local.split("/"):
        raise ValueError(f"{label}: the local side must be absolute with no '..'")
    local = posixpath.normpath(local)
    if local == "/":
        raise ValueError(f"{label} maps the filesystem root")
    return local


def parse_path_map(raw: str, pathmod: Any = None) -> list[tuple[str, str]]:
    """Parse WHISPER_PATH_MAP into [(server_prefix, local_root), ...].

    Raises ValueError on ANY malformed entry: a half-understood map is a map
    that sends some jobs to the wrong place, so the whole thing is refused.
    The SERVER side is always a POSIX absolute path (the production server's),
    matched exactly. The LOCAL side is absolute in `pathmod`'s flavor (this
    worker's: POSIX, or a drive path or UNC share on Windows), no "..". Neither
    side may be the filesystem root "/". A Windows drive root (X:\\) or a UNC
    share root is allowed as a local root: the operator names it deliberately,
    and a network library is usually exactly that. Longest server prefix first.
    """
    pathmod = pathmod or os.path
    pairs: list[tuple[str, str]] = []
    # Errors name the entry by number, never by value: they reach /health.
    for number, entry in enumerate((e.strip() for e in raw.split(",") if e.strip()), 1):
        label = f"entry {number}"
        server, sep, local = entry.partition("=")
        server, local = server.strip(), local.strip()
        if not sep or not server or not local:
            raise ValueError(f"{label} is not server-path=local-path")
        if not server.startswith("/") or ".." in server.split("/"):
            raise ValueError(f"{label}: the server side must be absolute with no '..'")
        server = posixpath.normpath(server)
        if server == "/":
            raise ValueError(f"{label} maps the filesystem root")
        pairs.append((server, _parse_local_root(label, local, pathmod)))
    pairs.sort(key=lambda p: len(p[0]), reverse=True)
    return pairs


def check_seconds(value: Any) -> int:
    if isinstance(value, bool) or not isinstance(value, int) or not 1 <= value <= MAX_CLIP_SECONDS:
        raise PathJobError(
            ERR_BAD_REQUEST,
            f"seconds must be an integer in 1..{MAX_CLIP_SECONDS}",
            category=CAT_SECONDS_INVALID,
        )
    return value


def check_offset(value: Any) -> float:
    """A job's "offset": where in the file its clip starts, in seconds. A real number,
    finite (Python's JSON reader accepts NaN and Infinity, so this must say no) and in
    0..MAX_OFFSET_SECONDS; a bool is not a number here."""
    if (
        isinstance(value, bool)
        or not isinstance(value, (int, float))
        or not math.isfinite(value)
        or not 0 <= value <= MAX_OFFSET_SECONDS
    ):
        raise PathJobError(
            ERR_BAD_REQUEST,
            f"offset must be a number in 0..{MAX_OFFSET_SECONDS}",
            category=CAT_OFFSET_INVALID,
        )
    return float(value)


def check_segments_flag(value: Any) -> bool:
    """A job's "segments": a JSON boolean, nothing else (1 and "true" are mistakes)."""
    if not isinstance(value, bool):
        raise PathJobError(
            ERR_BAD_REQUEST, "segments must be a boolean", category=CAT_SEGMENTS_INVALID
        )
    return value


def check_silences(job: dict) -> tuple[float, float] | None:
    """A job's "silences", {"noise_db": n, "min_s": n}, as (noise_db, min_s), or None
    when the job has none.

    Such a job is a silence probe: its clip is listened to for silence and never
    transcribed, so it cannot also ask for segments, and it must name its offset, which
    is what the client checks to know that the times are the window's."""
    if "silences" not in job:
        return None
    spec = job["silences"]
    bounds = {
        "noise_db": (MIN_SILENCE_NOISE_DB, MAX_SILENCE_NOISE_DB),
        "min_s": (MIN_SILENCE_SECONDS, MAX_SILENCE_SECONDS),
    }
    ok = (
        isinstance(spec, dict)
        and set(spec) == set(bounds)
        and "offset" in job
        and not job.get("segments")
        and all(
            isinstance(spec[k], (int, float))
            and not isinstance(spec[k], bool)
            and math.isfinite(spec[k])
            and low <= spec[k] <= high
            for k, (low, high) in bounds.items()
        )
    )
    if not ok:
        raise PathJobError(
            ERR_BAD_REQUEST,
            "silences needs noise_db and min_s in range, an offset, and no segments",
            category=CAT_SILENCES_INVALID,
        )
    return float(spec["noise_db"]), float(spec["min_s"])


# silencedetect's log lines: "silence_start: 12.34" and "silence_end: 15.6 | ...".
_SILENCE_LINE = re.compile(r"\bsilence_(start|end): (-?[0-9.]+(?:e[-+]?[0-9]+)?)")


def parse_silences(stderr: str, clip_s: float) -> list[dict]:
    """silencedetect's log as [{"start","end"}] in seconds from the start of the clip,
    in time order. A silence that runs to the end of the clip may have no end line, and
    ends with the clip. Times are cut to the clip (a start can be logged a hair below 0)."""
    out: list[dict] = []
    start: float | None = None

    def close(end: float) -> None:
        lo, hi = round(max(0.0, start), 3), round(min(end, clip_s), 3)
        if hi > lo:
            out.append({"start": lo, "end": hi})

    for kind, value in _SILENCE_LINE.findall(stderr):
        if kind == "start":
            start = float(value)
        elif start is not None:
            close(float(value))
            start = None
    if start is not None:
        close(clip_s)
    return out


class Transcript(str):
    """The text of a clip that also carries the timestamped segments behind it.

    A str on purpose: `Transcript` is what a backend's transcribe() may return in
    place of a plain str, and everything that already handles the text (equality, len,
    json, the journal) keeps working untouched, because the value IS the text, computed
    exactly as before. `segments` is None when the backend gives none, else the list
    shape_segments() made. It is only ever READ through segments_of(), and it does not
    survive a str operation (strip, concatenation), which is right: those make new text.
    """

    segments: list[dict] | None

    def __new__(cls, text: str, segments: list[dict] | None = None):
        obj = super().__new__(cls, text)
        obj.segments = segments
        return obj


def segments_of(transcript: Any) -> list[dict] | None:
    """The segments a backend's answer carries, or None for a plain str (or a backend
    that gives none): the answer then has no "segments" key, which is "not reported",
    never an empty list ("no speech")."""
    return getattr(transcript, "segments", None)


def _segment_field(seg: Any, name: str) -> Any:
    return seg.get(name) if isinstance(seg, dict) else getattr(seg, name, None)


def shape_segments(raw: Any) -> list[dict] | None:
    """A backend's segments as the wire list [{"start","end","text"}], in seconds from
    the start of the clip, or None when the list cannot be trusted.

    Accepts dicts (mlx_whisper) and objects with .start/.end/.text (faster-whisper) and
    keeps ONLY those three fields, so tokens, logprobs and word timings never reach a
    pipe or a body. Times are rounded to milliseconds. A valid empty list is a clip
    with no speech.

    ANY segment whose times are not finite, are negative or run backwards, or whose
    text is not a string, makes the whole answer None, with one log line: "not
    reported", which leaves the "segments" key out of the response. It is never
    thinned. The Go client holds the same rule (decodeSegments) because a boundary
    check that silently lost the segment holding the announcement would read it as "no
    announcement here", and a list reduced to [] by dropping every segment would say
    "no speech" about a clip that has text. None in, None out: a backend that gave no
    segments at all is not one that heard nothing."""
    if raw is None:
        return None
    out: list[dict] = []
    for i, seg in enumerate(raw):
        start, end, text = (_segment_field(seg, k) for k in ("start", "end", "text"))
        usable = (
            all(isinstance(t, (int, float)) and not isinstance(t, bool) for t in (start, end))
            and math.isfinite(start)
            and math.isfinite(end)
            and 0 <= start <= end
            and isinstance(text, str)
        )
        if not usable:
            log.warning("segment %d is unusable; reporting no segments for this clip", i)
            return None
        out.append(
            {"start": round(float(start), 3), "end": round(float(end), 3), "text": text.strip()}
        )
    return out


def clamp_segments(segs: list[dict], clip_s: float) -> list[dict]:
    """`segs` restricted to the clip: ends are cut to the clip's length and a segment
    that starts at or after its end is dropped.

    Whisper decodes in 30 s windows and can place timestamps into the padding of the
    last partial one, past the audio that exists (mlx_whisper does not clamp). A
    segment wholly in the padding was recognised from silence; one that starts inside
    the audio and ends past it is clamped, so the client's check that every segment
    lies inside the clip it asked for cannot fail a whole run on one of them."""
    limit = round(clip_s, 3)
    out = []
    dropped = 0
    for seg in segs:
        if seg["start"] >= limit:
            dropped += 1
            continue
        out.append({**seg, "end": min(seg["end"], limit)})
    if dropped or any(a["end"] != b["end"] for a, b in zip(out, segs)):
        log.warning("clamped segments to the %.3f s clip (%d dropped)", limit, dropped)
    return out


def error_result(e: BaseException, where: str | None = None) -> dict:
    """The {"text","error"} answer for a failed job, and the only way one is made.

    A PathJobError answers with its own code; any other exception is the inference
    raising, whisper_error. Either way the body is wire_error's fixed text. `where`,
    when given, writes the full detail to the worker log, which is where the text the
    body withholds goes (an abandoned clip passes none: nothing failed)."""
    if where is not None:
        log.error("%s: %s", where, e)
    if isinstance(e, PathJobError):
        return {"text": "", "error": e.wire}
    return {"text": "", "error": wire_error(ERR_WHISPER)}


def log_refusals(refused: list, total: int) -> None:
    """ONE worker-log line for the jobs of a request that were refused before any
    extraction: how many of how many, how many for each code and category, and the full
    detail of the first of each (the text the bodies withhold). Once per request, not once
    per job: a lost mount refuses every job of a 1024-job batch for the same reason, and
    1024 identical lines say nothing the first did not."""
    if not refused:
        return
    groups: dict[str, list] = {}
    for key, e in refused:
        groups.setdefault(f"{e.code}: {e.category}" if e.category else e.code, []).append((key, e))
    summary = "; ".join(
        f"{name} x{len(group)} (first, job {group[0][0]}: {group[0][1].detail})"
        for name, group in groups.items()
    )
    log.warning("%d of %d path jobs refused: %s", len(refused), total, summary)


def abandoned_result() -> dict:
    return error_result(PathJobError(ERR_REQUEST_ABANDONED, ABANDONED_DETAIL))


def abandon_deadline(request: Request) -> float | None:
    """The monotonic time after which the client has given up on this request, from
    X-Whisper-Request-Timeout-S (whole seconds, counted from now: the handler's
    entry). A missing, empty, non-numeric or non-positive header is no deadline,
    which is today's behaviour: only ASCII digits are read, so "1.5", "-5" and
    "1_0" are ignored rather than half-understood."""
    raw = (request.headers.get(REQUEST_TIMEOUT_HEADER) or "").strip()
    if not (raw.isascii() and raw.isdigit()):
        return None
    # int() of a header past Python's 4300-digit limit raises ValueError (a 500);
    # anything over 12 digits is past the cap anyway.
    seconds = _MAX_REQUEST_TIMEOUT_S if len(raw) > 12 else min(int(raw), _MAX_REQUEST_TIMEOUT_S)
    if seconds <= 0:
        return None
    return time.monotonic() + seconds


def past(deadline: float | None) -> bool:
    return deadline is not None and time.monotonic() >= deadline


def audio_seconds(path: str) -> float:
    """Length of the clip in seconds, from the WAV header (frames / rate), not
    from the length the caller asked for: the clip can be shorter than asked
    (a file shorter than the clip length), capped by what the file's size can
    hold. Falls back to a size estimate for a file that is not a parseable WAV."""
    try:
        by_size = os.path.getsize(path) / _PCM_BYTES_PER_S
    except OSError:
        return 0.0
    try:
        with wave.open(path, "rb") as w:
            rate = w.getframerate()
            if rate > 0:
                # The header is the caller's claim, the size is the file's. A
                # header that claims more frames than the file can hold would
                # stretch the clip's deadline (a forged or truncated WAV), so the
                # deadline is never longer than the bytes on disk allow. The
                # clips this worker cuts are 16 kHz mono 16-bit, where the two
                # agree exactly.
                return min(w.getnframes() / rate, by_size)
    except (wave.Error, EOFError, OSError):
        pass
    return by_size


def _ffmpeg_tail(stderr: bytes) -> str:
    lines = [ln.strip() for ln in stderr.decode("utf-8", "replace").splitlines() if ln.strip()]
    return (lines[-1] if lines else "no output")[:200]


def _stderr_line_faults_on(stderr: bytes, path: str, phrase: str) -> bool:
    """True when a line of `stderr` names `path` (as written, or with its separators
    flipped) and says `phrase`: the failure is about that file."""
    spellings = {path.lower(), path.replace("/", "\\").lower(), path.replace("\\", "/").lower()}
    for line in stderr.decode("utf-8", "replace").lower().splitlines():
        if phrase in line and any(sp in line for sp in spellings):
            return True
    return False


def wav_has_no_frames(path: str) -> bool:
    """True when `path` is a WAV with a header and no samples (or too short to hold
    even a header). False for one that has samples, and for anything unreadable or that
    does not parse: those are validate_wav's to classify, not an answer about length."""
    try:
        if os.path.getsize(path) <= 44:
            return True
        with wave.open(path, "rb") as w:
            return w.getnframes() <= 0
    except (wave.Error, EOFError, OSError):
        return False


def validate_wav(path: str) -> None:
    """Non-empty and parses as the 16 kHz mono PCM we asked for."""
    try:
        if os.path.getsize(path) <= 44:
            raise PathJobError(ERR_FFMPEG, "ffmpeg produced an empty clip", category=CAT_EMPTY_CLIP)
        with wave.open(path, "rb") as w:
            if w.getnframes() <= 0 or w.getframerate() != 16000 or w.getnchannels() != 1:
                raise PathJobError(
                    ERR_FFMPEG, "ffmpeg produced an invalid WAV", category=CAT_INVALID_WAV
                )
    except (wave.Error, EOFError) as e:
        raise PathJobError(ERR_FFMPEG, f"invalid WAV: {e}", category=CAT_INVALID_WAV)
    except OSError as e:
        # The clip is this worker's own file in its own temp directory: not being able to
        # read it says nothing about the book.
        raise PathJobError(
            ERR_WORKER_MISCONFIGURED,
            f"cannot read the clip this worker cut: {e}",
            category=CAT_TEMP_WAV_UNUSABLE,
        )


def discard_extraction(fut: concurrent.futures.Future) -> None:
    """Abandon an extraction without waiting for it, and without leaking its clip.
    A queued one is cancelled and never runs; one already running cannot be, so
    its tmpdir is removed by a callback when it finishes (add_done_callback runs
    the callback at once if it already has)."""
    if fut.cancel():
        return

    def remove_clip(done: concurrent.futures.Future) -> None:
        if done.cancelled() or done.exception() is not None:
            return  # extract_clip cleans up after its own failure
        shutil.rmtree(done.result()[0], ignore_errors=True)

    fut.add_done_callback(remove_clip)


class PathPipeline:
    """The path pipeline of one worker process (see the module header)."""

    def __init__(self) -> None:
        self.extract_timeout_s: int = int(
            os.environ.get("WHISPER_EXTRACT_TIMEOUT", str(DEFAULT_EXTRACT_TIMEOUT_S))
        )
        self.extract_workers: int = max(
            1, int(os.environ.get("WHISPER_EXTRACT_WORKERS", str(DEFAULT_EXTRACT_WORKERS)))
        )
        # /health runs on the event loop, NOT in the anyio threadpool the sync
        # handlers share (40 threads by default): a long batch queues handlers
        # on the server's inference lock, each parked in a threadpool thread, and
        # a /health that needed a thread too would queue behind them -- the Go
        # liveness probe would then read a busy worker as a dead one. Only the
        # two calls that can block (the root listing and the ffmpeg lookup) go
        # to this dedicated pool, bounded by a deadline a little under the Go
        # probe's 3 s. A hung mount strands at most these two threads. /health
        # then still answers 200: the Go liveness poller and its stuck-detection
        # read busy_seconds / busy_limit_seconds from this body, and a 503 would
        # hide them while the worker may be wedged. The reply says the
        # filesystem could not be checked (path_health_error), reports every
        # mapped root as not readable so path jobs are refused, and omits
        # "ffmpeg", which is unknown.
        self.health_timeout_s: float = DEFAULT_HEALTH_PATH_TIMEOUT_S
        self._health_pool = concurrent.futures.ThreadPoolExecutor(
            max_workers=2, thread_name_prefix="health"
        )
        self._extract_pool: concurrent.futures.ThreadPoolExecutor | None = None
        self._extract_pool_lock = threading.Lock()
        # The path flavor of THIS worker's filesystem (ntpath on Windows). Only
        # the lexical checks consult it, so a test can run them for the other
        # flavor; everything that touches the disk uses the real os.path.
        self.pathmod: Any = os.path

    # ── the map and the safety boundary ──────────────────────────────────────

    def path_map(self) -> tuple[list[tuple[str, str]], str]:
        """The live (pairs, error) from the environment. Read per call, not cached:
        health must describe what a job would do right now."""
        raw = os.environ.get(PATH_MAP_ENV, "")
        try:
            return parse_path_map(raw, self.pathmod), ""
        except ValueError as e:
            return [], f"{PATH_MAP_ENV} invalid: {e}"

    def root_readable(self, root: str) -> bool:
        """True when `root` can be listed right now. A directory read, not isdir: a
        lost NFS mount leaves the mountpoint directory behind, so isdir stays true
        while every read fails. scandir stopping at the first entry, not listdir:
        the root holds the whole library, and building that list on every /health
        poll is wasted work on a mount that is already slow.

        The root must also still be a MOUNT POINT. A soft, read-only NFS mount that
        stays unresponsive past its deadtimeout is forcibly unmounted (man
        mount_nfs), which leaves the empty mountpoint directory behind: scandir on
        it succeeds, and every job would then report not_found. ismount is False
        there, so the root is correctly reported unreadable."""
        # Windows has no soft-unmount that leaves an empty mountpoint behind, and
        # ntpath.ismount is true only for a drive or share ROOT, so a root such as
        # X:\audiobooks would never pass: the check is POSIX-only by default.
        require_mount = os.environ.get(REQUIRE_MOUNT_ENV, "0" if _is_nt(self.pathmod) else "1")
        if require_mount != "0" and not os.path.ismount(root):
            return False
        try:
            with os.scandir(root) as entries:
                next(entries, None)
            return True
        except OSError:
            return False

    def mapped_root_of(self, local_path: str) -> str | None:
        """The mapped local root that `local_path` lives under, or None."""
        pairs, _ = self.path_map()
        for _server, local in pairs:
            # Both spellings: map_server_path hands ffmpeg the REALPATH, which
            # differs from the configured root when the mountpoint sits under a symlink.
            for base in (local, os.path.realpath(local)):
                if is_within(base, local_path, self.pathmod):
                    return local
        return None

    def split_server_path(
        self, path: Any, pairs: list[tuple[str, str]]
    ) -> tuple[str, str, list[str]]:
        """The lexical half of mapping: (server_prefix, local_root, remaining
        components) for the longest matching prefix, or PathJobError. Touches no
        filesystem, so it is testable for either path flavor.

        Matching is by path COMPONENT: /srv/mediaX/a must not match /srv/media.
        The server's path is always POSIX, so it is split on "/" only, then every
        component is checked against what THIS worker's filesystem can address
        (component_problem): on Windows a backslash, a drive colon, a device name
        or a trailing dot would otherwise change what the joined path means.
        """
        if not isinstance(path, str) or not path or "\x00" in path:
            raise PathJobError(
                ERR_BAD_REQUEST, "path must be a non-empty string", category=CAT_PATH_INVALID
            )
        if len(path) > MAX_PATH_CHARS:
            raise PathJobError(
                ERR_BAD_REQUEST,
                f"path is longer than {MAX_PATH_CHARS} characters",
                category=CAT_PATH_TOO_LONG,
            )
        if not path.startswith("/"):
            raise PathJobError(ERR_PATH_UNMAPPED, "path is not absolute", category=CAT_NOT_ABSOLUTE)
        parts = [p for p in path.split("/") if p not in ("", ".")]
        if ".." in parts:
            raise PathJobError(ERR_PATH_UNMAPPED, "path contains '..'", category=CAT_DOT_DOT)
        for server, local in pairs:
            sparts = server.strip("/").split("/")
            if parts[: len(sparts)] != sparts:
                continue
            rest = parts[len(sparts) :]
            for part in rest:
                problem = component_problem(part, self.pathmod)
                if problem:
                    raise problem
            return server, local, rest
        raise PathJobError(
            ERR_PATH_UNMAPPED, "path is not under a mapped prefix", category=CAT_NOT_UNDER_PREFIX
        )

    def map_server_path(self, path: Any, pairs: list[tuple[str, str]]) -> str:
        """Translate a server path to its local path, or raise PathJobError.

        See split_server_path for the lexical rules. On top of those, a mapped
        path whose realpath leaves its root (a symlink or junction out of the
        share) is refused. A mapped root that cannot be listed is a lost mount:
        path_unmapped, so the caller keeps the book retryable rather than burying it.
        """
        server, local, rest = self.split_server_path(path, pairs)
        if not self.root_readable(local):
            raise PathJobError(
                ERR_PATH_UNMAPPED,
                f"mapped root for {server} is not readable (mount lost?)",
                category=CAT_ROOT_UNREADABLE,
            )
        mapped = os.path.join(local, *rest)
        real_root = os.path.realpath(local)
        real = os.path.realpath(mapped)
        if not is_within(real_root, real, self.pathmod):
            raise PathJobError(
                ERR_PATH_UNMAPPED,
                "path resolves outside its mapped root",
                category=CAT_SYMLINK_ESCAPE,
            )
        if _is_nt(self.pathmod) and len(real) >= NT_EXTENDED_FROM:
            real = to_extended(real)  # past MAX_PATH the plain spelling is not openable
        # The resolved path, not `mapped`: the file itself is no longer a symlink.
        # This narrows the window, it does not close it: a DIRECTORY component of
        # the resolved path can still be swapped for a symlink between this check
        # and ffmpeg's open by someone who can write to the share. The impact is
        # bounded (a whitelisted media file elsewhere on this worker, transcript
        # only).
        return real

    def prepare_path_job(self, job: Any) -> tuple[str, int]:
        """Validate one job and return (local_path, seconds); raises PathJobError."""
        if not isinstance(job, dict):
            raise PathJobError(
                ERR_BAD_REQUEST, "job must be an object", category=CAT_JOB_NOT_OBJECT
            )
        seconds = check_seconds(job.get("seconds", DEFAULT_CLIP_SECONDS))
        pairs, perr = self.path_map()
        if not pairs:
            raise PathJobError(
                ERR_PATH_UNMAPPED,
                perr or f"{PATH_MAP_ENV} is not set on this worker",
                category=CAT_PATH_MAP_INVALID if perr else CAT_PATH_MAP_UNSET,
            )
        return self.map_server_path(job.get("path"), pairs), seconds

    def check_window(self, job: dict) -> tuple[float | None, bool]:
        """(offset, want_segments) of a validated job; raises PathJobError.

        offset is None when the job has no "offset" (the clip starts at the start of the
        file, as it always did); want_segments is False unless the job said "segments":
        true. Both are optional and independent, so a job from a client that predates
        them is exactly the job it always was."""
        offset = check_offset(job["offset"]) if "offset" in job else None
        want = check_segments_flag(job["segments"]) if "segments" in job else False
        return offset, want

    # ── extraction ───────────────────────────────────────────────────────────

    def _raise_ffmpeg_failure(self, src: str, stderr: bytes, wav: str | None = None) -> None:
        """Classify a nonzero ffmpeg exit. ffmpeg_error is a DURABLE verdict on the
        Go side (the book is hidden until its mtime changes), so it is reserved for
        a file that is still readable and still will not decode. A read fault
        mid-decode (the NFS mount dropped, the handle went stale) exits nonzero
        exactly like a corrupt file, so the evidence is re-checked after the fact:

          the mapped root is no longer listable, or the file is gone -> path_unmapped
          stderr names an I/O fault or timeout                       -> ffmpeg_timeout
          ffmpeg refused the container (format whitelist)            -> container_rejected
          ffmpeg could not write the clip this worker asked for      -> worker_misconfigured
          otherwise                                                  -> ffmpeg_error

        The caller is told the code and a category (ffmpeg_stderr_category for the last
        one); ffmpeg's own line goes to the worker log. Every marker is looked for in the
        stderr with `src` and `wav` removed (ffmpeg_stderr_text): ffmpeg prints those
        paths, and a folder named "Stale File Handle" must not read as a fault.
        """
        root = self.mapped_root_of(src)
        if (root is not None and not self.root_readable(root)) or not os.path.isfile(src):
            raise PathJobError(
                ERR_PATH_UNMAPPED,
                "source became unreadable while ffmpeg ran (mount lost?)",
                category=CAT_SOURCE_UNREADABLE,
            )
        paths = (src, wav) if wav else (src,)
        if wav and _stderr_line_faults_on(stderr, wav, "permission denied"):
            # ffmpeg could not write its own output: this worker's temp directory, not
            # the book. (A "permission denied" about the SOURCE is the file's: below.)
            raise PathJobError(
                ERR_WORKER_MISCONFIGURED,
                f"ffmpeg could not write the clip: {_ffmpeg_tail(stderr)}",
                category=CAT_TEMP_WAV_UNUSABLE,
            )
        text = ffmpeg_stderr_text(stderr, paths)
        if any(marker in text for marker in IO_FAULT_MARKERS):
            raise PathJobError(
                ERR_FFMPEG_TIMEOUT,
                f"read fault during decode: {_ffmpeg_tail(stderr)}",
                category=CAT_IO_FAULT,
            )
        if WHITELIST_REJECTION_MARKER in text:
            raise PathJobError(
                ERR_CONTAINER_REJECTED,
                "container is not on this worker's format whitelist (renamed or unusual file)",
            )
        raise PathJobError(
            ERR_FFMPEG, _ffmpeg_tail(stderr), category=ffmpeg_stderr_category(stderr, paths)
        )

    def extract_clip(self, src: str, seconds: int, offset: float | None = None) -> tuple[str, str]:
        """Extract `seconds` of `src` to a validated 16 kHz mono WAV: the first
        `seconds` of the file, or, when `offset` is given, the `seconds` that start
        `offset` seconds in.

        The seek is an INPUT seek (-ss before -i), so ffmpeg jumps to the offset and
        reads only the window from the library mount rather than decoding up to it. For
        the audiobook containers this worker accepts the cut lands on the requested time
        to within a codec frame (ffmpeg decodes from the keyframe before it and trims).
        A window that starts at or past the end of the audio comes out empty and is
        answered bad_request: offset_past_end, not ffmpeg_error: an empty clip at a
        non-zero offset says the window is wrong, not that the file will not decode.

        Returns (tmpdir, wav_path); the CALLER removes tmpdir. ffmpeg writes a name
        inside a fresh mkdtemp directory with -y, never a NamedTemporaryFile (which
        already exists, so ffmpeg without -y refuses to overwrite it).
        """
        if not os.path.isfile(src):
            raise PathJobError(ERR_NOT_FOUND, "file not found under the mapped root")
        ffmpeg = shutil.which("ffmpeg")
        if not ffmpeg:
            raise PathJobError(
                ERR_WORKER_MISCONFIGURED,
                "ffmpeg is not on PATH on this worker",
                category=CAT_FFMPEG_MISSING,
            )
        tmpdir = tempfile.mkdtemp(prefix="whisper-clip-")
        wav = os.path.join(tmpdir, "clip.wav")
        try:
            try:
                proc = subprocess.run(
                    [
                        ffmpeg,
                        "-nostdin",
                        "-y",
                        "-v",
                        "error",
                        "-format_whitelist",
                        FORMAT_WHITELIST,
                        "-ss",
                        "0" if offset is None else f"{offset:.3f}",
                        "-t",
                        str(seconds),
                        # Local files only: no network protocol can be reached through
                        # a container that references one. Not in EXTRACT_SETTINGS:
                        # it does not change the WAV, so the fingerprint stays.
                        "-protocol_whitelist",
                        "file",
                        "-i",
                        src,
                        "-vn",
                        "-ac",
                        "1",
                        "-ar",
                        "16000",
                        "-f",
                        "wav",
                        wav,
                    ],
                    stdin=subprocess.DEVNULL,
                    capture_output=True,
                    timeout=self.extract_timeout_s,
                )
            except subprocess.TimeoutExpired:
                raise PathJobError(
                    ERR_FFMPEG_TIMEOUT,
                    f"ffmpeg exceeded {self.extract_timeout_s}s",
                    category=CAT_EXTRACT_TIMEOUT,
                )
            except OSError as e:
                if e.errno in (errno.EIO, errno.ETIMEDOUT):
                    raise PathJobError(ERR_FFMPEG_TIMEOUT, str(e), category=CAT_OS_IO_ERROR)
                # The OS would not run ffmpeg (not executable, no memory, too many open
                # files): this worker's fault, never a verdict on the book.
                raise PathJobError(ERR_WORKER_MISCONFIGURED, str(e), category=CAT_SPAWN_FAILED)
            if proc.returncode != 0:
                self._raise_ffmpeg_failure(src, proc.stderr, wav)
            if offset and wav_has_no_frames(wav):
                # ffmpeg exits 0 and writes a WAV with a header and no samples when the
                # seek lands at or past the end of the audio.
                raise PathJobError(
                    ERR_BAD_REQUEST,
                    f"no audio at offset {offset:.3f}s",
                    category=CAT_OFFSET_PAST_END,
                )
            validate_wav(wav)
            return tmpdir, wav
        except BaseException:
            shutil.rmtree(tmpdir, ignore_errors=True)
            raise

    def detect_silences(self, wav: str, noise_db: float, min_s: float) -> dict:
        """The silent stretches of a clip extract_clip cut: every stretch of at least
        `min_s` seconds in which no sample is louder than `noise_db` dBFS.

        It listens to the WAV and not to the library file, so everything that can be
        wrong with the book was already found and classified by the extraction; a failure
        here is this worker's own."""
        clip_s = audio_seconds(wav)
        try:
            proc = subprocess.run(
                [
                    shutil.which("ffmpeg") or "ffmpeg",
                    "-nostdin",
                    "-hide_banner",
                    "-nostats",
                    "-v",
                    "info",
                    "-protocol_whitelist",
                    "file",
                    "-i",
                    wav,
                    "-af",
                    f"silencedetect=noise={noise_db:.3f}dB:duration={min_s:.3f}",
                    "-f",
                    "null",
                    "-",
                ],
                stdin=subprocess.DEVNULL,
                capture_output=True,
                timeout=self.extract_timeout_s,
            )
        except (subprocess.TimeoutExpired, OSError) as e:
            raise PathJobError(ERR_WORKER_MISCONFIGURED, str(e), category=CAT_SPAWN_FAILED)
        if proc.returncode != 0 or clip_s <= 0:
            raise PathJobError(
                ERR_WORKER_MISCONFIGURED,
                f"silence probe could not read the clip: {_ffmpeg_tail(proc.stderr)}",
                category=CAT_TEMP_WAV_UNUSABLE,
            )
        return {
            "clip_seconds": round(clip_s, 3),
            "silences": parse_silences(proc.stderr.decode("utf-8", "replace"), clip_s),
        }

    def get_extract_pool(self) -> concurrent.futures.ThreadPoolExecutor:
        """One bounded pool per process, so concurrent requests share the cap
        instead of each fanning out its own ffmpegs. Inference still serializes
        on the server's own lock; extraction of job N+1 overlaps inference of
        job N."""
        with self._extract_pool_lock:
            if self._extract_pool is None:
                self._extract_pool = concurrent.futures.ThreadPoolExecutor(
                    max_workers=self.extract_workers, thread_name_prefix="extract"
                )
            return self._extract_pool

    # ── batch handling ───────────────────────────────────────────────────────

    @staticmethod
    def success_result(
        text: str, offset: float | None, want_segments: bool, clip_seconds: float | None = None
    ) -> dict:
        """The answer for a job that transcribed. `text` may be a Transcript.

        An untimed job gets {"text","error"} and nothing else, byte for byte what it
        always got. A job with an offset also gets "offset", the one this worker
        applied (the client treats a timed job whose answer does not echo its offset as
        cut from the wrong place, an older worker, so the echo is what makes a
        mismatched deploy visible) and "clip_seconds", the measured length of the clip
        it cut: a window near the end of a file comes back shorter than asked, and
        without this the client could not tell that from a clip that ends in silence.
        A job that asked for segments gets "segments" when the backend gave a usable
        list, cut to the clip (clamp_segments); a backend that gave none, or a list
        that could not be trusted (shape_segments), leaves the key out (not reported),
        never [] (no speech)."""
        # A clip length of 0 is a clip that could not be measured (audio_seconds says 0.0
        # for a file it cannot stat), not a clip with no audio: nothing is clamped to it
        # and none is reported, rather than every segment being dropped.
        measured = clip_seconds if clip_seconds and clip_seconds > 0 else None
        out: dict = {"text": text, "error": None}
        if offset is not None:
            out["offset"] = offset
            if measured is not None:
                out["clip_seconds"] = round(measured, 3)
        if want_segments and (segs := segments_of(text)) is not None:
            out["segments"] = segs if measured is None else clamp_segments(segs, measured)
        return out

    def run_path_jobs(
        self,
        jobs: dict[str, Any],
        deadline: float | None,
        transcribe: Callable[[str], str],
    ) -> dict[str, dict]:
        """Run every job; never raises. One result per key, errors isolated.

        `transcribe(wav_path)` is the server's model (`transcribe(wav_path,
        want_segments=True)` for a job that asked for segments): it returns the text (a
        plain str, or a Transcript that also carries timestamped segments), or
        raises PathJobError (a coded verdict), ChildFaultError (it could not
        start), or any other exception (a whisper_error).

        Once the child is known not to start, or `deadline` (monotonic, see
        abandon_deadline) has passed, every remaining key is answered AT ONCE without
        waiting for its extraction, which can take up to extract_timeout_s on a slow
        mount: queued extractions are cancelled and running ones remove their own
        clip when they finish (discard_extraction).

        A job with "silences" is a silence probe (check_silences): the same clip, never
        transcribed. It does not need the model, so a child that cannot start does not
        stop it."""
        results: dict[str, dict] = {}
        pending: dict[str, concurrent.futures.Future] = {}
        windows: dict[str, tuple[float | None, bool]] = {}
        probes: dict[str, tuple[float, float]] = {}
        pool = self.get_extract_pool()
        refused: list[tuple[str, PathJobError]] = []
        for key, job in jobs.items():
            try:
                src, seconds = self.prepare_path_job(job)
                windows[key] = self.check_window(job)
                if (probe := check_silences(job)) is not None:
                    probes[key] = probe
            except PathJobError as e:
                results[key] = error_result(e)
                refused.append((key, e))
                continue
            except Exception as e:  # defensive: a mapping bug must not fail the batch
                refusal = PathJobError(
                    ERR_PATH_UNMAPPED, f"mapping failed: {e}", category=CAT_MAPPING_FAILED
                )
                results[key] = error_result(refusal)
                refused.append((key, refusal))
                continue
            offset = windows[key][0]
            # An untimed job is cut exactly as it always was (two arguments).
            pending[key] = (
                pool.submit(self.extract_clip, src, seconds)
                if offset is None
                else pool.submit(self.extract_clip, src, seconds, offset)
            )
        log_refusals(refused, len(jobs))
        start_fault: ChildFaultError | None = None
        try:
            for key, fut in pending.items():
                if past(deadline) or (start_fault is not None and key not in probes):
                    # The child never became ready (every further clip would wait out
                    # the same ready timeout), or the client gave up: answer
                    # without waiting for this clip's extraction.
                    results[key] = (
                        abandoned_result()
                        if start_fault is None
                        else misconfigured_error(start_fault)
                    )
                    discard_extraction(fut)
                    continue
                tmpdir = None
                try:
                    tmpdir, wav = fut.result()
                    if past(deadline):
                        # Extraction itself took past the deadline.
                        results[key] = abandoned_result()
                        continue
                    offset, want_segments = windows[key]
                    if key in probes:
                        found = self.detect_silences(wav, *probes[key])
                        log.info(f"probed path job {key}: {len(found['silences'])} silences")
                        results[key] = {"text": "", "error": None, "offset": offset, **found}
                        continue
                    # An untimed job is transcribed exactly as it always was
                    # (one argument); only a job that wants segments says so, which
                    # lets a backend pay for timestamps only when they are used.
                    text = transcribe(wav, want_segments=True) if want_segments else transcribe(wav)
                    log.info(f"transcribed path job {key}: {len(text)} chars")
                    results[key] = self.success_result(text, *windows[key], audio_seconds(wav))
                except PathJobError as e:
                    results[key] = error_result(e, f"path job {key} failed")
                except ChildFaultError as e:
                    # A child that cannot start is this worker's fault, not a verdict
                    # on the clip: the Go side defers worker_misconfigured and writes
                    # nothing, where whisper_error would be recorded as failed.
                    log.error(f"path job {key}: inference child fault: {e}")
                    results[key] = misconfigured_error(e)
                    if e.starting:
                        start_fault = e
                except Exception as e:
                    results[key] = error_result(e, f"path job {key} failed")
                finally:
                    if tmpdir:
                        shutil.rmtree(tmpdir, ignore_errors=True)
        finally:
            # A cancelled/aborted loop must not leak the clips still being cut.
            for key, fut in pending.items():
                if key not in results:
                    discard_extraction(fut)
        return results

    # ── /health ──────────────────────────────────────────────────────────────

    def path_health(self, probe: bool = True) -> dict:
        """The path pipeline's /health fields, computed live.

        path_pipeline means "a valid WHISPER_PATH_MAP is configured"; whether each
        mapped root is readable RIGHT NOW is path_roots. They are separate on
        purpose: configuration is the capability, a lost mount is a fault, and
        the Go client defers pages (writes nothing) while any root is unreadable
        instead of recording every book as failed.

        probe=False does not touch the filesystem: it is the answer when the listing
        did not return in time, and reports every mapped root as NOT readable (fail
        closed: nothing was seen to be readable), where probe=True lists each root.
        """
        pairs, err = self.path_map()
        out: dict = {
            "path_pipeline": bool(pairs),
            # This build honours a job's "offset" and returns "segments" for a job
            # that asks for them. An older worker omits the key; the Go client
            # refuses to send it a timed job, which it would cut from the start of
            # the file.
            "path_windows": True,
            # This build answers a job's "silences" (a silence probe). An older worker
            # would transcribe the clip instead, so the client never sends it one.
            "path_silences": True,
            "path_prefixes": [server for server, _ in pairs],
            "path_roots": [
                {"prefix": server, "readable": probe and self.root_readable(local)}
                for server, local in pairs
            ],
            "extract_fingerprint": EXTRACT_FINGERPRINT,
        }
        if err:
            out["path_map_error"] = err
        return out

    def blocking_health_fields(self) -> dict:
        # Whether ffmpeg was found, never where: /health is unauthenticated and the
        # path says which account and which install the worker runs from.
        return {"ffmpeg": shutil.which("ffmpeg") is not None, **self.path_health()}

    async def bounded_blocking_health_fields(self) -> dict:
        """blocking_health_fields on the health pool, or the fallback fields once
        health_timeout_s passes."""
        loop = asyncio.get_running_loop()
        try:
            return await asyncio.wait_for(
                loop.run_in_executor(self._health_pool, self.blocking_health_fields),
                self.health_timeout_s,
            )
        except asyncio.TimeoutError:
            return {
                **self.path_health(probe=False),
                "path_health_error": "filesystem checks did not answer in time",
            }

    async def health_payload(
        self,
        *,
        identity,
        model: str,
        backend: str,
        device: str,
        decode_fingerprint: str,
        busy: Callable[[], tuple[float, float | None]],
        start_error: Callable[[], str | None],
        clip_timeout_floor_s: float,
        clip_timeout_factor: float,
        child_ready_timeout_s: float,
        extra: dict | None = None,
    ) -> dict:
        """The /health body both workers share.

        The two waits run side by side, so the reply comes within the longer of
        them (health_timeout_s), not their sum, and inside the Go probe's 3 s.

        busy and start_error are read WITHOUT the server's inference lock (a
        wedged job holds it). busy_seconds is how long the current clip has been
        running (0 when idle); busy_limit_seconds is that clip's own limit. A
        busy_seconds past its limit means the deadline did not fire, and the Go
        client then refuses this endpoint. The clip_timeout_* fields let the
        client size its HTTP timeout to the worst case of a batch, and
        child_ready_timeout_s / extract_timeout_s are the two things a request
        can wait on BEFORE a clip's own clock starts, so the client's ceiling
        covers them too. child_start_error is present ONLY while the decoder's
        last start failed recently, absent (not null) otherwise.

        `extra` is merged last: the server's own additive fields.
        """
        blocking, machine = await asyncio.gather(
            self.bounded_blocking_health_fields(), identity.reported()
        )
        busy_seconds, busy_limit = busy()
        child_start_error = start_error()
        return {
            "status": "ok",
            "model": model,
            "batch_pipeline": True,
            "device": device,
            "backend": backend,
            "decode_fingerprint": decode_fingerprint,
            # Which machine this is, as an opaque hash. Absent while no stable
            # source has answered (see whisper_machine_id).
            **({"machine_id": machine} if machine else {}),
            "busy_seconds": round(busy_seconds, 1),
            "busy_limit_seconds": busy_limit,
            "clip_timeout_floor_s": clip_timeout_floor_s,
            "clip_timeout_factor": clip_timeout_factor,
            "child_ready_timeout_s": child_ready_timeout_s,
            "extract_timeout_s": self.extract_timeout_s,
            **({"child_start_error": child_start_error} if child_start_error else {}),
            **blocking,
            **(extra or {}),
        }


class _BodyTooLargeError(Exception):
    pass


class BodyLimitMiddleware:
    """Pure-ASGI cap on a request body for the given paths: 413 past `limit`
    bytes, whether the size is declared in Content-Length or only discovered by
    counting a chunked body. Not BaseHTTPMiddleware, which would buffer.

    FastAPI catches any exception raised while it reads the body and answers
    400 itself, so raising from `receive` is not enough: once the limit has been
    crossed the response is REPLACED, whatever the app tried to send, with a 413."""

    def __init__(self, app, paths: tuple[str, ...], limit: int) -> None:
        self.app, self.paths, self.limit = app, paths, limit

    async def __call__(self, scope, receive, send) -> None:
        if scope["type"] != "http" or scope["path"] not in self.paths:
            await self.app(scope, receive, send)
            return
        reply = JSONResponse({"detail": f"body is larger than {self.limit} bytes"}, 413)
        declared = dict(scope["headers"]).get(b"content-length", b"")
        if declared.isdigit() and int(declared) > self.limit:
            await reply(scope, receive, send)
            return
        seen = 0
        exceeded = False
        replied = False

        async def counting_receive():
            nonlocal seen, exceeded
            msg = await receive()
            if msg["type"] == "http.request":
                seen += len(msg.get("body", b""))
                if seen > self.limit:
                    exceeded = True
                    raise _BodyTooLargeError
            return msg

        async def replacing_send(msg):
            nonlocal replied
            if not exceeded:
                await send(msg)
            elif not replied:
                replied = True
                await reply(scope, receive, send)

        try:
            await self.app(scope, counting_receive, replacing_send)
        except _BodyTooLargeError:
            if not replied:
                await reply(scope, receive, send)


def install_error_handlers(app) -> None:
    """Answer an exception no handler caught with a fixed body, and log it.

    Starlette's own 500 body is already plain text with no detail; this makes it the
    same shape as every other error this worker sends (a code and a fixed sentence,
    wire_error) and puts the exception, with its traceback, in the worker log, where it
    is read. The exception is re-raised by Starlette after the response is sent, so
    the server's own error log still records it."""

    async def internal_error(request: Request, exc: Exception) -> JSONResponse:
        log.error(
            "unhandled error on %s %s: %s",
            request.method,
            request.url.path,
            exc,
            exc_info=(type(exc), exc, exc.__traceback__),
        )
        return JSONResponse({"detail": wire_error(ERR_INTERNAL)}, status_code=500)

    app.add_exception_handler(Exception, internal_error)


def install_path_routes(
    app,
    run_jobs: Callable[[dict[str, Any], float | None], dict[str, dict]],
    identity: Callable[[], dict] | None = None,
) -> tuple[Callable, Callable]:
    """Register /transcribe-path and /transcribe-path-batch on `app`.

    `identity`, when given, is called AFTER the jobs ran and its dict is returned as
    the response's "identity": the model, backend and fingerprints this worker
    decoded with, the same values /health reports. The Go client files each result
    under that, not under an earlier /health probe, so a worker process that came
    back with a different model between the probe and the request cannot have its
    text filed under the old one. Left out, the responses are exactly what they were.

    `run_jobs(jobs, deadline)` is the server's runner (PathPipeline.run_path_jobs
    bound to its model). Plain `def`, not `async def`: FastAPI runs these in its
    threadpool, so a long batch does not freeze the event loop and /health keeps
    answering. The Go pool probes /health with a 3 s timeout and refuses an
    endpoint it cannot read. Returns the two handlers.
    """

    app.add_middleware(
        BodyLimitMiddleware,
        paths=("/transcribe-path", "/transcribe-path-batch"),
        limit=MAX_BODY_BYTES,
    )
    install_error_handlers(app)

    @app.post("/transcribe-path")
    def transcribe_path(body: Annotated[dict, Body()]):
        """Single path job: {"path": ..., "seconds": 90} -> {"text","error"}."""
        result = run_jobs({"job": body}, None)["job"]
        return {**result, "identity": identity()} if identity else result

    @app.post("/transcribe-path-batch")
    def transcribe_path_batch(body: Annotated[dict, Body()], request: Request):
        """{"jobs": {key: {"path","seconds"[,"offset","segments"]}}} ->
        {"results": {key: {"text","error"[,"offset","segments"]}}}.

        "offset" (seconds into the file) starts the clip there; the answer echoes it.
        "segments": true adds [{"start","end","text"}] in seconds from the clip's start.

        Keys are echoed verbatim. Jobs are validated one by one, not through one
        request model, so a single malformed job cannot 422 the whole batch.

        X-Whisper-Request-Timeout-S, when sent, is the client's HTTP ceiling: jobs not
        yet started when it passes are answered as abandoned (see run_path_jobs).
        """
        jobs = body.get("jobs")
        if not isinstance(jobs, dict):
            raise HTTPException(status_code=422, detail='"jobs" must be an object')
        if len(jobs) > MAX_JOBS_PER_REQUEST:
            raise HTTPException(
                status_code=422, detail=f"at most {MAX_JOBS_PER_REQUEST} jobs per request"
            )
        if any(not isinstance(k, str) or len(k) > MAX_KEY_CHARS for k in jobs):
            raise HTTPException(
                status_code=422,
                detail=f"job keys must be strings of at most {MAX_KEY_CHARS} characters",
            )
        results = run_jobs(jobs, abandon_deadline(request))
        return {"results": results, "identity": identity()} if identity else {"results": results}

    return transcribe_path, transcribe_path_batch

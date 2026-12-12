// file: internal/books/store/duration_sanity.go
// version: 1.2.2
// guid: 8b1f4d2c-5e69-4a30-9c71-2f8a6b0d4e95
// last-edited: 2026-12-12

package store

import "log/slog"

// CONS-18 / CONS-16: BookFile.Duration is seconds by convention, but iTunes
// TotalTime is milliseconds. A caller that forgets the /1000 stores values 1000×
// too large, which then poison Book.Duration via RecomputeBookAggregates and the
// dedup pipeline. These helpers detect that mistake from the file's implied
// bitrate (no codec/bitrate metadata required) so the store can repair it at the
// write chokepoint regardless of which caller produced the row.

// Bitrate band (bits/sec) used to judge whether a duration is plausible when read
// as seconds. The ms/seconds confusion shifts the implied bitrate by ~1000×,
// while real audiobook bitrate spans only ~20× (4 kbps spoken-word … ~1.4 Mbps
// lossless), so a single 4 kbps floor separates the two without ever flagging a
// genuine low-bitrate file.
const (
	minPlausibleBitsPerSec = 4_000     // 4 kbps — below any real audio codec
	maxPlausibleBitsPerSec = 3_000_000 // 3 Mbps — above lossless; upper sanity bound
)

// DurationLooksLikeMillis reports whether durationSec (stored in the seconds
// field) is actually a milliseconds value, judged by the bitrate it would imply
// for a file of fileSize bytes.
//
//   - Implied bitrate within a plausible audio range → legitimate seconds.
//   - Implied bitrate impossibly low (< 4 kbps) → the duration is too large for
//     the file: milliseconds. Confirmed only if dividing by 1000 lands back inside
//     the plausible band (rejects the rare genuinely sub-4 kbps clip, whose /1000
//     would imply an absurd multi-Mbps bitrate).
func DurationLooksLikeMillis(fileSize int64, durationSec int) bool {
	if fileSize <= 0 || durationSec <= 0 {
		return false // cannot judge / nothing to fix
	}

	impliedBitsPerSec := fileSize * 8 / int64(durationSec)
	if impliedBitsPerSec >= minPlausibleBitsPerSec {
		return false // plausible as seconds
	}

	correctedSec := durationSec / 1000
	if correctedSec <= 0 {
		return false // would round to zero — refuse to corrupt
	}
	correctedBitsPerSec := fileSize * 8 / int64(correctedSec)
	return correctedBitsPerSec >= minPlausibleBitsPerSec &&
		correctedBitsPerSec <= maxPlausibleBitsPerSec
}

// durationOverBitrateSlack is how far a duration may run past what the file's
// own bitrate allows (size*8/bitrate) before it is called impossible. The
// estimate is generous already -- cover art and tags add bytes, never
// seconds -- so 2x only absorbs a VBR file whose stated bitrate is a nominal
// value above its real average.
const durationOverBitrateSlack = 2

// DurationTooLongForFile reports whether durationSec is more audio than a file
// of fileSize bytes can hold:
//
//   - its implied bitrate is below minPlausibleBitsPerSec (no real codec), or
//   - bitrateKbps is known (> 0) and durationSec exceeds
//     durationOverBitrateSlack times size*8/bitrate.
//
// A 5.1 MB file stored with 11,435 s implies 3.6 kbps: impossible, and at its
// stated 77 kbps it holds about 530 s. Such a value is not milliseconds
// (DurationLooksLikeMillis rejects the /1000 reading as multi-Mbps), it is a
// bad read -- typically a partial download whose header declares the full
// length. A caller that must decide how long a file is treats it as unknown.
//
// Pass bitrateKbps = 0 when the bitrate is a guess: mediainfo fills in 128 or
// 192 when it cannot read one, and against a 32 kbps file that default would
// call every real duration four times too long. Unknown size or duration
// (<= 0) is never judged too long.
func DurationTooLongForFile(fileSize int64, durationSec, bitrateKbps int) bool {
	if fileSize <= 0 || durationSec <= 0 {
		return false
	}
	if fileSize*8/int64(durationSec) < minPlausibleBitsPerSec {
		return true
	}
	if bitrateKbps > 0 {
		expectedSec := fileSize * 8 / (int64(bitrateKbps) * 1000)
		return int64(durationSec) > durationOverBitrateSlack*expectedSec
	}
	return false
}

// NormalizeDurationSec returns durationSec/1000 when DurationLooksLikeMillis
// reports the value is milliseconds, else durationSec unchanged. Inputs
// <= 0 (unknown) are returned unchanged. Pure read-time twin of
// normalizeBookFileDuration (which repairs at the write chokepoint); used by
// the dedup dataset builder to normalize historical pre-CONS-18 rows at
// read time.
func NormalizeDurationSec(fileSizeBytes int64, durationSec int) int {
	if DurationLooksLikeMillis(fileSizeBytes, durationSec) {
		return durationSec / 1000
	}
	return durationSec
}

// normalizeBookFileDuration repairs a millisecond-valued Duration in place at the
// storage chokepoint (CreateBookFile / UpsertBookFile / BatchUpsertBookFiles).
// It only ever rewrites a value that DurationLooksLikeMillis flags, so plausible
// durations and indeterminate cases (no FileSize) pass through untouched. Returns
// true if it changed the value. The fix is one factor of 1000 (the only known
// bug); it never loops.
// direct: this is the write chokepoint that repairs the raw stored value
// (it may legitimately rewrite a known duration), so it reads the field itself.
// A nil Duration is not measured and is left alone. A non-nil Duration <= 0
// is turned into nil, so that "stored means > 0" holds at write time, not only
// on decode. Without this, omitzero would persist a pointer to 0 as
// "duration":0, which is the misleading not-scanned-looks-like-zero state this
// type exists to remove.
func normalizeBookFileDuration(file *BookFile) bool {
	if file == nil || file.Duration == nil {
		return false
	}
	if *file.Duration <= 0 {
		file.Duration = nil
		return true
	}
	if !DurationLooksLikeMillis(file.FileSize, *file.Duration) {
		return false
	}
	old := *file.Duration
	// Assign a fresh pointer: the row may share its Duration with a Core copy.
	fixed := old / 1000
	file.Duration = &fixed
	slog.Warn("normalizeBookFileDuration: repaired millisecond duration at write chokepoint",
		"book_id", file.BookID,
		"file_id", file.ID,
		"old_duration", old,
		"new_duration_sec", fixed,
		"file_size", file.FileSize,
	)
	return true
}

// file: internal/fileops/audio_gap.go
// guid: e3fd2f31-53c0-46e1-866b-75e463d1e6de

package fileops

import (
	"errors"
	"fmt"
	"path/filepath"
)

// ErrAudioGap means part of a file's audio is blank: a download or a copy that has
// not finished, or stopped, in a file already given its full size, or an upload
// that was made from such a file.
var ErrAudioGap = errors.New("part of the audio is missing")

// minAudioGap is the smallest blank stretch CheckNoGap reports: 8 to 16 seconds
// of a typical book. Encoded sound is never a run of zeros this long, digital
// silence included. On prod (2026-12-22, 635,984 files) it finds 662 of the 665
// files known to have gaps; 1 MiB would miss 100. A gap smaller than one block of
// the file system (up to 1 MiB on ZFS) may not be reported as a hole at all.
const minAudioGap = 128 << 10

// CheckNoGap returns an error wrapping ErrAudioGap when the audio of path has a
// blank stretch of at least minAudioGap.
//
// A torrent client gives a file its full size at once and fills it in as pieces
// arrive, and a move to another disk that was cut off leaves the same. With the first and last piece there it opens, has its tags and shows
// its full length, so neither the size nor a duration probe tells it from a
// whole file. The parts not written yet are holes, which the file system can
// list without reading the audio.
//
// Zeros outside the audio (tag padding, MP4 free space) are normal and ignored,
// and so are all zeros in a WAV file, where they are plain silence. On a file
// system that does not report holes nothing is found.
func CheckNoGap(path string) error {
	f, err := openAudio(path)
	if err != nil {
		return err
	}
	defer f.Close()
	spans, err := gapSpans(f)
	if err != nil {
		return fmt.Errorf("fileops: look for missing audio in %s: %w", path, err)
	}
	for _, s := range spans {
		for off, end := s.off, s.off+s.size; end-off >= minAudioGap; {
			hole, size, err := nextHole(f.File, off, end)
			if err != nil {
				return fmt.Errorf("fileops: look for missing audio in %s: %w", path, err)
			}
			if size == 0 {
				break
			}
			if size >= minAudioGap {
				blank, err := isBlank(f, span{hole, size})
				if err != nil {
					return fmt.Errorf("fileops: look for missing audio in %s: %w", path, err)
				}
				if blank {
					return fmt.Errorf("%w: %s has nothing in %.1f MB from %.0f%% on", ErrAudioGap,
						filepath.Base(path), float64(size)/(1<<20), 100*float64(hole)/float64(f.size))
				}
			}
			off = hole + size
		}
	}
	return nil
}

// gapSpans is where a file of f's kind keeps its audio. A file whose kind cannot
// be told is taken whole: its first piece may be the one that is missing.
func gapSpans(f *audioFile) ([]span, error) {
	kind, err := sniffAudio(f)
	if err != nil {
		return nil, err
	}
	switch kind {
	case audioWAV:
		return nil, nil
	case audioMP4:
		atoms, err := mp4Atoms(f)
		if err != nil {
			return nil, err
		}
		var out []span
		index := false
		for _, at := range atoms {
			index = index || at.kind == "moov"
			// An empty name is where the atoms stop making sense, which is what
			// a missing header looks like. With both the index and the audio
			// already seen it is only padding at the end.
			if at.kind == "mdat" || at.kind == "" && (!index || len(out) == 0) {
				out = append(out, at.span)
			}
		}
		return out, nil
	case audioFLAC:
		if s, err := audioSpan(f, kind); err == nil {
			return []span{s}, nil
		}
	}
	off, err := skipID3v2(f, 0)
	if err != nil {
		return nil, err
	}
	if kind == audioMPEG {
		// From the end of the tag, not from the first frame: a blank stretch
		// before it is a missing start.
		if s, err := trimTrailingTags(f, off); err == nil {
			return []span{s}, nil
		}
	}
	return []span{{off, f.size - off}}, nil
}

// isBlank reads the start, middle and end of a hole, so that a file system that
// misreports one cannot condemn a good file.
func isBlank(f *audioFile, s span) (bool, error) {
	const sample = 4 << 10
	for _, off := range []int64{s.off, s.off + s.size/2, s.off + s.size - sample} {
		b, err := f.at(off, sample)
		if err != nil {
			return false, err
		}
		for _, c := range b {
			if c != 0 {
				return false, nil
			}
		}
	}
	return true, nil
}

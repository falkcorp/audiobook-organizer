// file: internal/audioutil/audiokept.go
// guid: 6299bd8d-08b3-4a6f-aedf-244b316f9862

package audioutil

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// ErrAudioLost means a file ffmpeg wrote does not hold all the audio of the
// file or files it was made from, so it must not take their place.
var ErrAudioLost = errors.New("the rewritten file lost audio")

// ErrAudioCutShort means a file holds less audio than its own index lists: its
// end is missing.
var ErrAudioCutShort = errors.New("the file is cut short")

// CheckNotCutShort returns an error wrapping ErrAudioCutShort for an MP4 file
// whose end is missing. ffmpeg reads such a file up to the cut and exits 0, so
// a rewrite of it looks whole. Other containers state no length to compare.
func CheckNotCutShort(ctx context.Context, path string) error {
	_, err := readWholePackets(ctx, path)
	return err
}

func readWholePackets(ctx context.Context, path string) (audioPackets, error) {
	a, err := readPackets(ctx, path)
	if err == nil && a.mp4 && a.read+2 < a.stated {
		err = fmt.Errorf("%w: %s holds %.1f s of its %.1f s", ErrAudioCutShort, path, a.read, a.stated)
	}
	return a, err
}

// CheckSameAudio returns an error wrapping ErrAudioLost unless output holds
// exactly the encoded audio of input, packet for packet. It is the check for a
// stream copy (-c copy): ffmpeg exits 0 for an input it could read only partly.
// Both files are read whole; nothing is decoded.
func CheckSameAudio(ctx context.Context, input, output string) error {
	want, err := audioHash(ctx, input)
	if err != nil {
		return err
	}
	got, err := audioHash(ctx, output)
	if err != nil {
		return err
	}
	if !bytes.Equal(want, got) {
		return fmt.Errorf("%w: the audio of %s is not that of %s", ErrAudioLost, output, input)
	}
	return nil
}

// md5OfNothing is the hash of a stream no packet could be read from.
const md5OfNothing = "d41d8cd98f00b204e9800998ecf8427e"

// AudioHash returns a hash of the encoded audio of path that does not depend on
// its tags or cover. The file is read whole; nothing is decoded. A file with no
// readable audio is an error, so that two of them never compare as equal.
func AudioHash(ctx context.Context, path string) (string, error) {
	out, err := audioHash(ctx, path)
	if err != nil {
		return "", err
	}
	sum := strings.ToLower(strings.TrimSpace(string(out)))
	if sum == "" || strings.Contains(sum, md5OfNothing) {
		return "", fmt.Errorf("hash the audio of %s: no audio found", path)
	}
	return sum, nil
}

// audioHash returns one hash line per audio stream of path.
func audioHash(ctx context.Context, path string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error",
		"-i", path, "-map", "0:a", "-c", "copy", "-f", "streamhash", "-hash", "md5", "-")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("hash the audio of %s: %w: %s", path, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// aacFrameSamples is the length of a frame from ffmpeg's AAC encoder.
const aacFrameSamples = 1024

// CheckNoAudioLost returns an error wrapping ErrAudioLost when output, an AAC
// file ffmpeg encoded from inputs joined in order, plays shorter than they do,
// and ErrAudioCutShort when an input is itself incomplete.
//
// ffmpeg skips audio it cannot decode and still exits 0. The output's duration
// does not show it, because the last frame before the gap is stretched over it.
// So the output's frames are counted, and the inputs' packets added up. The
// container's own length is not used for the inputs: for an MP3 without a
// header it is an estimate.
func CheckNoAudioLost(ctx context.Context, inputs []string, output string) error {
	var want float64
	for _, in := range inputs {
		a, err := readWholePackets(ctx, in)
		if err != nil {
			return err
		}
		want += a.seconds
	}
	out, err := readPackets(ctx, output)
	if err != nil {
		return err
	}
	got := float64(out.count*aacFrameSamples) / float64(out.sampleRate)
	// Encoder padding at the start and end of each input is dropped on decode.
	slack := 2 + 0.2*float64(len(inputs))
	if got+slack < want {
		return fmt.Errorf("%w: %.1f s of audio went in and %.1f s came out in %s", ErrAudioLost, want, got, output)
	}
	return nil
}

// audioPackets is what the first audio stream of a file holds.
type audioPackets struct {
	count      int
	seconds    float64 // played
	read       float64 // seconds, plus packets an edit list leaves out
	stated     float64 // length the container states
	mp4        bool    // stated comes from an index, not an estimate
	sampleRate int
}

func readPackets(ctx context.Context, path string) (audioPackets, error) {
	var a audioPackets
	cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "a:0",
		"-show_entries", "packet=duration_time,flags:stream=sample_rate,duration:format=format_name", "-of", "compact=nk=0", path)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return a, err
	}
	if err := cmd.Start(); err != nil {
		return a, fmt.Errorf("read the audio of %s: %w", path, err)
	}
	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		a.add(sc.Text())
	}
	serr := sc.Err()
	if err := errors.Join(serr, cmd.Wait()); err != nil {
		return a, fmt.Errorf("read the audio of %s: %w: %s", path, err, strings.TrimSpace(stderr.String()))
	}
	if a.count == 0 || a.sampleRate <= 0 {
		return a, fmt.Errorf("read the audio of %s: no audio found", path)
	}
	return a, nil
}

// add reads one ffprobe line: "packet|duration_time=0.023220|flags=K__",
// "stream|sample_rate=44100|duration=8.1" or "format|format_name=mp3". A packet flagged D is outside the edit list and
// is never played.
func (a *audioPackets) add(line string) {
	fields := strings.Split(line, "|")
	var seconds float64
	discard := false
	for _, f := range fields[1:] {
		k, v, _ := strings.Cut(f, "=")
		switch k {
		case "duration_time":
			seconds, _ = strconv.ParseFloat(v, 64) // N/A counts as nothing
		case "flags":
			discard = strings.Contains(v, "D")
		case "duration":
			a.stated, _ = strconv.ParseFloat(v, 64)
		case "format_name":
			a.mp4 = strings.Contains(v, "mp4")
		case "sample_rate":
			a.sampleRate, _ = strconv.Atoi(v)
		}
	}
	if fields[0] != "packet" {
		return
	}
	a.read += seconds
	if !discard {
		a.count++
		a.seconds += seconds
	}
}

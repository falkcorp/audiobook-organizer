// file: internal/bookfileaudio/audio_unreadable_test.go
// version: 1.0.0
// guid: 2f6b9d14-a083-4e57-9c1d-7b30e5a84c69
// last-edited: 2026-12-02

package bookfileaudio

import (
	"fmt"
	"io/fs"
	"os/exec"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
)

// AudioUnreadable answers true only for a failure that is the FILE's fault. The
// cases that say nothing about the file (no ffprobe, a dead mount, an absent
// file, an extension the library does not play) must answer false, or a missing
// ffprobe would make every file with unreadable tags look broken.
func TestAudioUnreadable_OnlyTheFilesFaultCounts(t *testing.T) {
	exitErr := func() error {
		err := exec.Command("sh", "-c", "exit 1").Run()
		if err == nil {
			t.Fatal("expected an exit error")
		}
		return err
	}()
	cases := []struct {
		name    string
		info    *mediainfo.MediaInfo
		err     error
		wantBad bool
		wantWhy bool
	}{
		{name: "probe exits non-zero", err: fmt.Errorf("ffprobe /x: %w", exitErr), wantBad: true, wantWhy: true},
		{name: "probe reads zero seconds", info: &mediainfo.MediaInfo{}, wantBad: true, wantWhy: true},
		{name: "probe times out", err: ErrProbeTimeout, wantBad: true, wantWhy: true},
		{name: "ffprobe not installed", err: fmt.Errorf("ffprobe /x: %w", exec.ErrNotFound)},
		{name: "file permission denied", err: fmt.Errorf("%w: %w", fs.ErrPermission, exitErr)},
		{name: "file absent", err: fmt.Errorf("open: %w", fs.ErrNotExist)},
		{name: "extension the library does not play", err: fmt.Errorf("%w: .txt: %w", mediainfo.ErrUnsupportedFormat, exitErr)},
		{name: "real duration", info: &mediainfo.MediaInfo{Duration: 90}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			restore := SetProbeForTesting(func(string) (*mediainfo.MediaInfo, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				return tc.info, nil
			})
			defer restore()

			bad, why := AudioUnreadable("/batcave/Hush.m4b")
			if bad != tc.wantBad {
				t.Fatalf("unreadable = %v, want %v (why %q)", bad, tc.wantBad, why)
			}
			if tc.wantWhy && why == "" {
				t.Fatal("an unreadable file must come with the probe's own words for why")
			}
			if !tc.wantWhy && why != "" {
				t.Fatalf("readable or unknown file returned a reason: %q", why)
			}
		})
	}
}

func TestAudioUnreadable_ProbeIsBounded(t *testing.T) {
	// A probe that never returns must not hang the scan: boundedProbe turns it
	// into ErrProbeTimeout, which is the file's fault (the scan retries later).
	release := make(chan struct{})
	defer close(release)
	restore := SetProbeForTesting(func(string) (*mediainfo.MediaInfo, error) {
		<-release
		return nil, nil
	})
	defer restore()
	prev := probeTimeout
	probeTimeout = 20 * time.Millisecond
	defer func() { probeTimeout = prev }()

	bad, why := AudioUnreadable("/batcave/Hush.m4b")
	if !bad || why == "" {
		t.Fatalf("a probe that never returns = (%v, %q), want unreadable with a reason", bad, why)
	}
}

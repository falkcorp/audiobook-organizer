// file: core/updater/checksum_test.go
// guid: 6f0d2c81-4b3e-4a57-9e1c-8d27b5a04f93

//go:build unix

package updater

// The published digest (Asset.SHA256, 05-updater 5U.4 step 2): when a source
// vouches for one, the download refuses a body whose SHA-256 differs and
// deletes it before the self-test could run it. Apply and FetchRelease share
// the download, so both are held to it. The legacy channel names load as
// bleeding-edge (ParseChannel).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/metrics"
)

// withDigest sets the platform asset of tag to carry digest.
func (f *fakeSource) withDigest(tag, digest string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rel := f.rels[tag]
	assets := append([]Asset(nil), rel.Assets...)
	assets[0].SHA256 = digest
	rel.Assets = assets
	f.rels[tag] = rel
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestDownload_MatchingChecksumApplies(t *testing.T) {
	body := fakeBinary(testApp, "v0.224.0")
	src := newFakeSource()
	src.add("v0.224.0", body, true)
	src.withDigest("v0.224.0", digestOf(body))
	r := newRig(t, "v0.223.0", src)

	if _, err := r.u.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.u.Apply(r.rc(KindApply), ""); err != nil {
		t.Fatalf("an apply whose digest matches = %v", err)
	}
	if got := readFile(t, r.exe); got != string(body) {
		t.Errorf("installed binary = %q, want the release", got)
	}
}

func TestDownload_ChecksumMismatchDeletesFile(t *testing.T) {
	ctx := context.Background()
	p, err := metrics.New(ctx, metrics.Options{AppID: "gotham", Prometheus: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	sc, err := p.Core("updater", ScopeAttributes()...)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewMetrics(sc)
	if err != nil {
		t.Fatal(err)
	}

	body := fakeBinary(testApp, "v0.224.0")
	src := newFakeSource()
	src.add("v0.224.0", body, true)
	src.withDigest("v0.224.0", digestOf([]byte("the published binary, which this body is not")))
	r := newRig(t, "v0.223.0", src, withMetrics(m))

	if _, err := r.u.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	err = r.u.Apply(r.rc(KindApply), "")
	if !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("an apply whose digest differs = %v, want ErrChecksumMismatch", err)
	}
	assertAbsent(t, r.exe+".new")
	r.assertUntouched()
	if len(r.rst.calls()) != 0 {
		t.Errorf("a refused apply restarted: %v", r.rst.calls())
	}
	if v, ok := seriesValue(t, p, "mediacore_updater_apply_total", map[string]string{"outcome": "checksum_failed"}); !ok || v != 1 {
		t.Errorf("apply_total{checksum_failed} = %v, %v; want 1", v, ok)
	}

	// The fetch behind make rollback-restore downloads the same way.
	dest := filepath.Join(t.TempDir(), "fetched")
	if err := r.u.FetchRelease(t.Context(), "v0.224.0", dest); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("a fetch whose digest differs = %v, want ErrChecksumMismatch", err)
	}
	assertAbsent(t, dest)
	assertAbsent(t, dest+".part")
}

// The self-test never runs a body whose digest differs: the body here would
// fail the test loudly if it were executed, and the error must be the digest's.
func TestDownload_ChecksumCheckedBeforeSelfTest(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	body := scriptBinary("touch '" + marker + "'; exit 1")
	src := newFakeSource()
	src.add("v0.224.0", body, true)
	src.withDigest("v0.224.0", digestOf(fakeBinary(testApp, "v0.224.0")))
	r := newRig(t, "v0.223.0", src)

	dest := filepath.Join(t.TempDir(), "fetched")
	if err := r.u.FetchRelease(t.Context(), "v0.224.0", dest); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("fetch = %v, want ErrChecksumMismatch", err)
	}
	assertAbsent(t, marker)
}

func TestDownload_MalformedChecksumRefused(t *testing.T) {
	for name, digest := range map[string]string{
		"short":    "abc123",
		"not hex":  strings.Repeat("zz", sha256.Size),
		"too long": digestOf(nil) + "00",
	} {
		t.Run(name, func(t *testing.T) {
			src := newFakeSource()
			src.add("v0.224.0", fakeBinary(testApp, "v0.224.0"), true)
			src.withDigest("v0.224.0", digest)
			r := newRig(t, "v0.223.0", src)
			dest := filepath.Join(t.TempDir(), "fetched")
			if err := r.u.FetchRelease(t.Context(), "v0.224.0", dest); !errors.Is(err, ErrChecksumMismatch) {
				t.Fatalf("fetch = %v, want ErrChecksumMismatch", err)
			}
			if got := src.openedNames(); len(got) != 0 {
				t.Errorf("a malformed digest still downloaded %v", got)
			}
			assertAbsent(t, dest+".part")
		})
	}
}

func TestParseChannel_LegacyNames(t *testing.T) {
	for _, tc := range []struct {
		in     string
		want   Channel
		legacy bool
		ok     bool
	}{
		{"bleeding-edge", ChannelBleedingEdge, false, true},
		{"nightly", ChannelNightly, false, true},
		{"stable", ChannelStable, false, true},
		{"prerelease", ChannelBleedingEdge, true, true},
		{"develop", ChannelBleedingEdge, true, true},
		{"", "", false, false},
		{"beta", "", false, false},
		{"Stable", "", false, false},
	} {
		got, legacy, ok := ParseChannel(tc.in)
		if got != tc.want || legacy != tc.legacy || ok != tc.ok {
			t.Errorf("ParseChannel(%q) = %q, %v, %v; want %q, %v, %v", tc.in, got, legacy, ok, tc.want, tc.legacy, tc.ok)
		}
	}
}

// A check on a legacy channel asks the source for bleeding-edge and reports
// that channel.
func TestCheck_LegacyChannelReadsBleedingEdge(t *testing.T) {
	src := newFakeSource()
	src.add("v0.224.0", fakeBinary(testApp, "v0.224.0"), false)
	src.latest[ChannelBleedingEdge] = "v0.224.0"
	for _, legacy := range []Channel{ChannelPrerelease, "develop"} {
		r := newRig(t, "v0.223.0", src, withSettings(func() Settings {
			return Settings{Mode: ModeCheck, Channel: legacy}
		}))
		st, err := r.u.Check(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if st.Channel != ChannelBleedingEdge || !st.Available || st.Latest != "0.224.0" {
			t.Errorf("channel %q: status %+v, want bleeding-edge offering 0.224.0", legacy, st)
		}
	}
}

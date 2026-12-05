// file: internal/deluge/integration_config_race_test.go
// version: 1.0.0
// guid: 7b3e9c52-4d18-4f6a-a0c7-2e91d5b8f364
// last-edited: 2026-12-03

package deluge

import (
	"log/slog"
	"sync"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// TestGetClientReadsConfigSynchronisedWithPublishes pins the race that failed
// CI shard 2/4 on a PR that never touched this package. The scanner fetches the
// torrent list on a goroutine it abandons at its deadline (fetchBounded), and
// that goroutine reached GetClient, which read the config.AppConfig mirror
// field by field with no lock while a test's cleanup published the config back
// (config.ReplaceForTest). Under -race, with GetClient's reads unsynchronised,
// this fails on the first interleaving; it holds the read and the publish
// against each other for a few hundred iterations so it does not depend on
// scheduler luck the way the original did.
func TestGetClientReadsConfigSynchronisedWithPublishes(t *testing.T) {
	// NotifyDelugeMoveStorageToDir logs once per call; 300 calls are noise.
	prevLog := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { slog.SetDefault(prevLog) })

	ResetGlobalClientForTest()
	t.Cleanup(ResetGlobalClientForTest)
	orig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(orig) })

	// The Deluge URL stays empty, so GetClient reads the config and returns nil
	// without caching a client or dialling anything.
	config.SetForTest(func(c *config.Config) {
		c.DelugeWebURL = ""
		c.DownloadClient.Torrent.Deluge.Host = ""
	})

	const iterations = 300
	dir := t.TempDir()
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			if c := GetClient(); c != nil {
				t.Error("GetClient returned a client with no Deluge configured")
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			NotifyDelugeMoveStorageToDir("0123456789abcdef0123456789abcdef01234567", dir)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			config.SetForTest(func(c *config.Config) {
				c.DelugeWebPassword = "robin"
				c.DelugeMoveEnabled = i%2 == 0
			})
		}
	}()
	wg.Wait()
}

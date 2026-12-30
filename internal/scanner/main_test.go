// file: internal/scanner/main_test.go
// guid: 2297cf02-60ad-4b52-967b-a3b7a50e17c1

package scanner

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/quickprobe"
)

// TestMain takes out the two waits that were most of this package's run time:
// the real ffprobe starting up once per placeholder file, and the fixed pauses
// between AI batches. The pauses stay above zero, because the abort tests count
// the batches that slip through before the phase stops.
func TestMain(m *testing.M) {
	delayBetweenBatches = 50 * time.Millisecond
	failedBatchBackoff = 100 * time.Millisecond
	restore, err := quickprobe.Install()
	if err != nil {
		fmt.Fprintln(os.Stderr, "quickprobe:", err)
		os.Exit(1)
	}
	code := m.Run()
	restore()
	os.Exit(code)
}

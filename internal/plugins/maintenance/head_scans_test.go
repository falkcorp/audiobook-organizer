// file: internal/plugins/maintenance/head_scans_test.go
// guid: 0fb369cb-8259-4e82-b67d-748be5d0a426

package maintenance

import "context"

// scans is the scan stand-down gate a test's deps carry, for the run shells; deps
// without one get a gate that always grants. The native kinds take the kernel's
// own hold (t6g1NativeStandDown and its siblings).
func (p *Plugin) scans() ScanController {
	if c, ok := p.deps.(ScanController); ok {
		return c
	}
	return openScans{}
}

type openScans struct{}

func (openScans) AcquireScanStandDown(context.Context, string, string) (func(), error) {
	return func() {}, nil
}

func (openScans) RenewScanStandDown(string) bool { return true }

func (openScans) ScanStandDownValid(string) bool { return true }

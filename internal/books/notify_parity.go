// file: internal/books/notify_parity.go
// version: 0.1.0
// guid: 7e3a1c58-2b94-4f06-9d17-c5a8e0b4f263
// last-edited: 2026-12-07

package books

import "github.com/falkcorp/mediacore/tasks"

// withHEADNotify returns defs with every kind that leaves its Notify zero set
// to tasks.NotifyAlert, so books' runs ring the bell as HEAD's operations did
// (owner, 2026-12-07: "the bell must match today").
//
// HEAD's notify level was per operation, not per start: every def rang the
// bell (registry.NotifyAlert, the zero value) whoever started it, a person, a
// schedule, the boot or the maintenance window, except dedup.check-book, which
// declared NotifyActivity. Core's zero value instead rings only for a manual
// start, so left alone it would quiet every scheduled, boot and other
// system-started books run. A kind that declares its own level (check-book) is
// left as it is.
func withHEADNotify(defs []tasks.Definition) []tasks.Definition {
	out := make([]tasks.Definition, len(defs))
	for i, d := range defs {
		out[i] = d
		if tasks.CommonOf(d).Notify == 0 {
			out[i] = tasks.WithNotify(d, tasks.NotifyAlert)
		}
	}
	return out
}

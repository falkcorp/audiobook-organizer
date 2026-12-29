// file: internal/books/store/retired_run_keys.go
// guid: 5b0f7c1e-2d84-4a39-9e67-c3a1d80f5b24

package store

import (
	"errors"
	"fmt"
	"strings"
)

// errRetiredRunKey marks a raw write refused by rejectRetiredRunKey.
var errRetiredRunKey = errors.New("retired job store: raw write refused")

// retiredRunFamilies are the key families of the job stores core's run store
// replaced. The tasks cutover (books.tasks-cutover) moved their rows into core
// and no code reads or writes them; books' upgrade floor refuses a store on
// which that cutover is not done.
var retiredRunFamilies = []string{"opv2:", "opv3:"}

// rejectRetiredRunKey refuses a key of a retired job store: the raw entry
// points (SetRaw, DeleteRaw, DeleteRawBatch, ApplyRawBatch, the dirty set) take
// a key built anywhere, and a row written there would be read by nothing.
func rejectRetiredRunKey(key string) error {
	for _, prefix := range retiredRunFamilies {
		if strings.HasPrefix(key, prefix) {
			return fmt.Errorf("%w: %q is in the %s family", errRetiredRunKey, key, prefix)
		}
	}
	return nil
}

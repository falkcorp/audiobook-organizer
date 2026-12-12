// file: internal/fingerprint/workerclient/probe_other.go
// guid: 4c4ae371-a21a-49e8-ac82-44cf54547892

//go:build !unix

package workerclient

import (
	"errors"
	"runtime"
)

func writeProbe(string) error {
	return errors.New("fp-worker: the write probe is not supported on " + runtime.GOOS)
}

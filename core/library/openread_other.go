// file: core/library/openread_other.go
// guid: 101df606-ec0d-419b-b36a-2b453bbeab70

//go:build !unix

package library

// openNonblock: there are no FIFOs to wait on.
const openNonblock = 0

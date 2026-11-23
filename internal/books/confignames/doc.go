// file: internal/books/confignames/doc.go
// version: 0.1.0
// guid: b30a8cb8-12a1-4af1-bb09-ed29379c6052
// last-edited: 2026-11-22

// Package confignames holds the names the live config layer shares with HEAD's
// vocabulary: the rename table from HEAD's config names (field paths and
// environment names) to core's keys, the retired-name list the app enforces, the
// passthrough paths, the credential secret names, and the frozen copy of HEAD's
// config types the table is generated against. It is the part of the old
// internal/books/cutover package that live code still imports; R3 deleted the
// rest, and no build runs a cutover step any more. It migrates nothing.
package confignames

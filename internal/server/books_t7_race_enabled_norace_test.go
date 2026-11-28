// file: internal/server/books_t7_race_enabled_norace_test.go
// version: 1.0.0
// guid: f3b655b9-2b2f-440b-8982-4b8d853f13bf
// last-edited: 2026-11-28

//go:build !race

package server

// booksT7RaceEnabled is false in a normal test build; see
// books_t7_race_enabled_race_test.go.
const booksT7RaceEnabled = false

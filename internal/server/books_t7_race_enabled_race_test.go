// file: internal/server/books_t7_race_enabled_race_test.go
// version: 1.0.0
// guid: 33c932df-da29-49a5-a6f9-45fc28d6c060
// last-edited: 2026-11-28

//go:build race

package server

// booksT7RaceEnabled is true when the test binary is built with -race. The SSA
// walk of TestBooksT7Reaches_MatchTheCores is not worth its cost under the
// race detector (it analyses the package; it runs no concurrent code), so it
// skips there and runs in every other build, -short included.
const booksT7RaceEnabled = true

// file: internal/books/store/pebble_store_ops_v2_timeline_norace_test.go
// guid: b3b7809a-e09a-4ab3-bc43-004c799c7c2c

//go:build !race

package store

// opsV2TimelineRaceBuild is false in a build without -race (see the race twin).
const opsV2TimelineRaceBuild = false

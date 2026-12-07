// file: scripts/r2corpus/shapedr2/main.go
// version: 0.2.0
// guid: 8c3f6d12-a9e5-4b70-86d4-0e2b71c5a39f
// last-edited: 2026-12-07

//go:build r2corpus_shaped_r2

// Command shapedr2 grows a copy of the frozen R2 fixture (internal/books/
// testdata/r2store) to the production counts and sizes the owner recorded as P1
// (docs/specs/platform-core/09-abo-on-core.md section 9.3 item 1 "production-shaped
// store", section 9.7 P1).
//
// It replaces the R0 generator (scripts/r2corpus/shaped), which grew R0's stage-1
// corpus. This one starts from the store an R2 build leaves, so the rows it adds
// are rows an R2 store holds: it clones whole entity groups (an activity entry with
// its index rows) under fresh ids and a shifted clock, so every index, reference
// and owner is as consistent as the fixture's own. HEAD's operations are core runs
// in an R2 store (M4 imported them into c/tasks/), and its tasks stage (tasks.go)
// grows those through core's own importer; nothing else under c/, and no
// sidecar, is written (the API keys are the identity stage's, in internal/books).
// Families the fixture holds no row of are pinned in families.go and reported,
// never invented.
//
// scripts/r2corpus/gen_r2_shaped_store.py drives it: it copies and verifies the
// fixture, runs this program, and hashes the result into store_manifest.json.
//
// Usage:
//
//	shapedr2 -mode generate -store <pebble dir> -counts p1_counts.json [-scale 0.01] [-report out.json]
//	shapedr2 -mode scan -store <pebble dir>
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"runtime"
)

func main() {
	mode := flag.String("mode", "", "generate | scan")
	storePath := flag.String("store", "", "Pebble directory (generate: modified in place)")
	countsPath := flag.String("counts", "", "p1_counts.json")
	scale := flag.Float64("scale", 1, "fraction of the P1 counts to generate (local runs; CI uses 1)")
	reportPath := flag.String("report", "", "write the JSON report here as well as to stdout")
	workers := flag.Int("workers", runtime.NumCPU(), "concurrent batch writers")
	settle := flag.Bool("settle", true, "finish with one full-range compaction (false leaves the bulk load's compaction debt: the known-finding reproduction)")
	flag.Parse()
	if err := run(*mode, *storePath, *countsPath, *scale, *reportPath, *workers, *settle); err != nil {
		fmt.Fprintln(os.Stderr, "shapedr2:", err)
		os.Exit(1)
	}
}

func run(mode, storePath, countsPath string, scale float64, reportPath string, workers int, settle bool) error {
	if storePath == "" {
		return fmt.Errorf("-store is required")
	}
	var (
		out any
		err error
	)
	switch mode {
	case "scan":
		out, err = scanStore(storePath)
	case "generate":
		if countsPath == "" {
			return fmt.Errorf("-counts is required")
		}
		out, err = generate(storePath, countsPath, scale, workers, settle)
	default:
		return fmt.Errorf("-mode %q: want generate or scan", mode)
	}
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if reportPath != "" {
		if err := os.WriteFile(reportPath, raw, 0o644); err != nil {
			return err
		}
	}
	_, err = os.Stdout.Write(raw)
	return err
}

// file: scripts/r2corpus/shapedr2/scan.go
// version: 0.2.0
// guid: 52e9b0a7-3f14-4d68-b7c2-91a8d5e60f3c
// last-edited: 2026-12-07

//go:build r2corpus_shaped_r2

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/cockroachdb/pebble/v2"
)

type scanFamily struct {
	Prefix        string `json:"prefix"`
	Keys          int64  `json:"keys"`
	RawKeyBytes   int64  `json:"raw_key_bytes"`
	RawValueBytes int64  `json:"raw_value_bytes"`
	// InvalidJSON counts values that open like a JSON object or array and do not parse.
	InvalidJSON int64 `json:"invalid_json"`
}

type scanReport struct {
	Families []scanFamily `json:"families"`
	// Tasks is core's c/tasks/ keyspace per family (taskFamily), which the
	// tasks stage grows; Prefix names the family. Its keys are not in OtherKeys.
	Tasks     []scanFamily `json:"tasks"`
	OtherKeys int64        `json:"other_keys"`
}

// tornJSON reports a value that opens like a JSON object or array and does not
// parse: a torn row. The scan counts these per family, and buildSeed refuses a
// template that holds one, so the generator never multiplies one (the tasks
// stage does the same for core's rows with tornCore).
func tornJSON(v []byte) bool {
	return len(v) > 0 && (v[0] == '{' || v[0] == '[') && !json.Valid(v)
}

// scanStore is -mode scan: what a store holds, per counted family. It is a
// separate code path from generate on purpose: the generator's tests check what
// generate wrote with it.
func scanStore(path string) (rep *scanReport, err error) {
	cl := newClassifier()
	db, err := pebble.Open(path, &pebble.Options{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	it, err := db.NewIter(nil)
	if err != nil {
		return nil, err
	}
	rep = &scanReport{Families: make([]scanFamily, len(famTable))}
	for i, f := range famTable {
		rep.Families[i].Prefix = f.prefix
	}
	tasks := map[string]*scanFamily{}
	for ok := it.First(); ok; ok = it.Next() {
		if tf := taskFamily(it.Key()); tf != "" {
			sf := tasks[tf]
			if sf == nil {
				sf = &scanFamily{Prefix: tf}
				tasks[tf] = sf
			}
			sf.Keys++
			sf.RawKeyBytes += int64(len(it.Key()))
			sf.RawValueBytes += int64(len(it.Value()))
			if tornCore(it.Value()) {
				sf.InvalidJSON++
			}
			continue
		}
		fam := cl.of(it.Key())
		if fam < 0 {
			rep.OtherKeys++
			continue
		}
		sf := &rep.Families[fam]
		sf.Keys++
		sf.RawKeyBytes += int64(len(it.Key()))
		sf.RawValueBytes += int64(len(it.Value()))
		if tornJSON(it.Value()) {
			sf.InvalidJSON++
		}
	}
	if err := it.Error(); err != nil {
		_ = it.Close()
		return nil, err
	}
	rep.Tasks = []scanFamily{}
	for _, sf := range tasks {
		rep.Tasks = append(rep.Tasks, *sf)
	}
	sort.Slice(rep.Tasks, func(i, j int) bool { return rep.Tasks[i].Prefix < rep.Tasks[j].Prefix })
	return rep, it.Close()
}

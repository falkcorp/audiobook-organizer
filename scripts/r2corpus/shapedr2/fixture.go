// file: scripts/r2corpus/shapedr2/fixture.go
// version: 0.1.0
// guid: 6e2a9d45-18b7-4c03-b5f1-d94a73c80e26
// last-edited: 2026-11-22

//go:build r2corpus_shaped_r2

package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/cockroachdb/pebble/v2"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

type fxRow struct{ key, val []byte }

// fixture is the seed: every row of the counted families of the R2 fixture,
// read once (the fixture holds a few thousand), with the census of what it holds.
type fixture struct {
	rows [][]fxRow // by famTable index
	// idxAPIKey holds the idx:apikey: rows: a registered family of its own,
	// outside every P1 count, that the API-key clones must keep consistent.
	idxAPIKey []fxRow

	keys, keyBytes, valBytes []int64 // per famTable index
	other                    int64   // keys outside every counted family
}

// loadFixture reads the store at path (read-only) with the classifier.
func loadFixture(path string, cl *classifier) (*fixture, error) {
	db, err := pebble.Open(path, &pebble.Options{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer db.Close()
	it, err := db.NewIter(nil)
	if err != nil {
		return nil, err
	}
	n := len(famTable)
	fx := &fixture{rows: make([][]fxRow, n), keys: make([]int64, n), keyBytes: make([]int64, n), valBytes: make([]int64, n)}
	for ok := it.First(); ok; ok = it.Next() {
		k, v := it.Key(), it.Value()
		fam := cl.of(k)
		if fam < 0 {
			fx.other++
			if strings.HasPrefix(string(k), "idx:apikey:") {
				fx.idxAPIKey = append(fx.idxAPIKey, fxRow{append([]byte(nil), k...), append([]byte(nil), v...)})
			}
			continue
		}
		fx.keys[fam]++
		fx.keyBytes[fam] += int64(len(k))
		fx.valBytes[fam] += int64(len(v))
		fx.rows[fam] = append(fx.rows[fam], fxRow{append([]byte(nil), k...), append([]byte(nil), v...)})
	}
	if err := it.Error(); err != nil {
		_ = it.Close()
		return nil, err
	}
	return fx, it.Close()
}

// checkAbsent enforces the pinned absent set: a family in it holds no fixture row
// (else the mapping is stale and the family should be grown), and no other family
// that is grown is empty (it would have no template).
func (fx *fixture) checkAbsent() error {
	var bad []string
	for i, f := range famTable {
		switch {
		case f.disp == dispAbsent && fx.keys[i] != 0:
			bad = append(bad, fmt.Sprintf("%s is pinned absent but the fixture holds %d rows: give it a disposition", f.prefix, fx.keys[i]))
		case f.disp == dispGrow && fx.keys[i] == 0:
			bad = append(bad, fmt.Sprintf("%s is grown but the fixture holds no row to clone: it is not in the pinned absent set", f.prefix))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("the fixture does not match the family table:\n  %s", strings.Join(bad, "\n  "))
	}
	return nil
}

func openForWrite(path string) (*pebble.DB, error) {
	return pebble.Open(path, &pebble.Options{
		FormatMajorVersion:         database.PebbleFormatMajorVersion,
		MemTableSize:               64 << 20,
		L0CompactionThreshold:      8,
		L0StopWritesThreshold:      64,
		CompactionConcurrencyRange: func() (int, int) { return 1, 4 },
	})
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

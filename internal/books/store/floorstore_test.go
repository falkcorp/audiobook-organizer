// file: internal/books/store/floorstore_test.go
// guid: 0b6e4d2a-7c91-4f35-8a1e-5d9c3f7b2e64

package store

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
)

// Stores rewound to books' upgrade floor, for the tests of books' Migrations
// after LegacyCap.

// getCurrentVersion reads books' db_version row (HEAD's schema version); 0
// when it is absent, an error when it does not decode.
func getCurrentVersion(store *PebbleStore) (int, error) {
	pref, err := store.GetUserPreference(dbVersionPreferenceKey)
	if err != nil || pref == nil || pref.Value == nil {
		return 0, err
	}
	var version DatabaseVersion
	if err := json.Unmarshal([]byte(*pref.Value), &version); err != nil {
		return 0, fmt.Errorf("parse version: %w", err)
	}
	return version.Version, nil
}

// rewindToFloor turns the closed store at path back into the oldest store
// books' upgrade floor still opens: books' applied-migration records above
// LegacyCap deleted and db_version set to LegacyCap, keeping its row ID. Core's
// own rows (the install marker, the cutover steps' done records, the level
// stamps) stay, so the next open runs every books Migration after LegacyCap.
func rewindToFloor(t *testing.T, path string) {
	t.Helper()
	db := rawOpen(t, path, nil)
	defer func() { require.NoError(t, db.Close()) }()

	b := db.NewBatch()
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: []byte(migrationRecordPrefix), UpperBound: []byte("preference:migration`")})
	require.NoError(t, err)
	for ok := it.First(); ok; ok = it.Next() {
		n, err := strconv.Atoi(strings.TrimPrefix(string(it.Key()), migrationRecordPrefix))
		require.NoError(t, err, "record key %q", it.Key())
		if n > LegacyCap {
			require.NoError(t, b.Delete(append([]byte(nil), it.Key()...), nil))
		}
	}
	require.NoError(t, it.Close())

	key := []byte("preference:" + dbVersionPreferenceKey)
	raw, closer, err := db.Get(key)
	require.NoError(t, err, "a store a core build opened has a db_version row")
	var pref UserPreference
	require.NoError(t, json.Unmarshal(raw, &pref))
	require.NoError(t, closer.Close())
	payload, err := databaseVersionPayload(LegacyCap)
	require.NoError(t, err)
	pref.Value = &payload
	row, err := json.Marshal(pref)
	require.NoError(t, err)
	require.NoError(t, b.Set(key, row, nil))
	require.NoError(t, b.Commit(pebble.Sync))
}

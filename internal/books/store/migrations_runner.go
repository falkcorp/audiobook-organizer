// file: internal/books/store/migrations_runner.go
// guid: 6c1acba7-c650-40dc-abf4-87f9cc8d5b35

package store

import "time"

// Books' migrations run on core storage (05-storage §5S.3.5): books'
// Migrations (booksMigrations, booksspec.go) are numbered from LegacyCap+1,
// each one batch with its bookkeeping. HEAD's migrations 1..LegacyCap were
// deleted at R3: the upgrade floor (floor.go) refuses any store that has not
// applied them. Core reads the applied version through books' VersionSource,
// which keeps HEAD's db_version and migration_<n> rows.

// MigrationRecord tracks applied migrations
type MigrationRecord struct {
	Version     int       `json:"version"`
	Description string    `json:"description"`
	AppliedAt   time.Time `json:"applied_at"`
}

// DatabaseVersion stores the current schema version
type DatabaseVersion struct {
	Version   int       `json:"version"`
	UpdatedAt time.Time `json:"updated_at"`
}

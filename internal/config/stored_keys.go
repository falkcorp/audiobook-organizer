// file: internal/config/stored_keys.go
// guid: 4667f15c-b55c-4484-aeab-72a125681f74

package config

import (
	"reflect"
	"strings"
	"sync"
)

// StoredBlobKey is the settings row an old install kept its whole Config in.
const StoredBlobKey = "config_blob"

// storedRootDirKey held the library root before core.library.roots did, so it
// is no Config field any more; the factory reset still reads it.
const storedRootDirKey = "root_dir"

// storedKeys is every settings row that held configuration: the blob, and one
// row per Config field under its JSON name.
var storedKeys = sync.OnceValue(func() map[string]bool {
	keys := map[string]bool{StoredBlobKey: true, storedRootDirKey: true}
	for f := range reflect.TypeFor[Config]().Fields() {
		if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); name != "" && name != "-" {
			keys[name] = true
		}
	}
	return keys
})

// IsStoredKey reports whether key names a settings row that holds, or on an
// old install held, configuration. The factory reset still reads the library
// root and the Open Library dump directory from those rows, so only the config
// writers may touch them. Case and surrounding space are ignored.
func IsStoredKey(key string) bool {
	return storedKeys()[strings.ToLower(strings.TrimSpace(key))]
}

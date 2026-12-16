// file: internal/books/store/settings.go
// guid: 8a7b6c5d-4e3f-2a1b-0c9d-8e7f6a5b4c3d

package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/cockroachdb/pebble/v2"
)

// ErrSettingNotFound is returned (wrapped) by GetSetting when the requested key
// does not exist. Callers that must distinguish "missing key" from a real
// backend error should use errors.Is(err, ErrSettingNotFound) rather than the
// error string. Pen-test finding HIGH-4a: a missing key previously surfaced as a
// generic error, causing the bootstrap exchange to return 500 instead of 401
// once the one-time token had been consumed.
var ErrSettingNotFound = errors.New("setting not found")

// Setting represents a stored configuration setting
type Setting struct {
	Key      string `json:"key"`
	Value    string `json:"value"`
	Type     string `json:"type"`      // "string", "int", "bool", "json"
	IsSecret bool   `json:"is_secret"` // HEAD's sealed rows; none is written since R3
}

// encryptionKeyFileName is HEAD's settings encryption key file. Nothing reads
// it since R3: the secrets it sealed moved to core's keyring (05-config §2.4,
// M6), no code decrypts a settings row, and books' legacy-file-cleanup start
// hook deletes the file once the keyring is exported (R3-03). EncryptionKeyPath
// names it for that hook and for the fixtures that plant it.
const encryptionKeyFileName = ".encryption_key"

// EncryptionKeyPath returns HEAD's key file path inside dir.
func EncryptionKeyPath(dir string) string {
	return filepath.Join(dir, encryptionKeyFileName)
}

// ErrSecretSettingsRetired is what SetSetting returns for isSecret: a settings
// row can no longer be sealed. HEAD's settings key is retired (R3-03); a
// secret belongs in core's keyring (module.Deps.Secrets).
var ErrSecretSettingsRetired = errors.New("secret settings rows are retired: store the secret in core's keyring (module.Deps.Secrets)")

// PebbleDB implementation
func (s *PebbleStore) GetSetting(key string) (*Setting, error) {
	data, closer, err := s.db.Get([]byte("setting:" + key))
	if err != nil {
		if err == pebble.ErrNotFound {
			return nil, fmt.Errorf("setting not found: %s: %w", key, ErrSettingNotFound)
		}
		return nil, err
	}
	defer closer.Close()

	var setting Setting
	if err := json.Unmarshal(data, &setting); err != nil {
		return nil, err
	}

	return &setting, nil
}

func (s *PebbleStore) SetSetting(key, value, typ string, isSecret bool) error {
	if isSecret {
		return fmt.Errorf("setting %s: %w", key, ErrSecretSettingsRetired)
	}
	setting := Setting{
		Key:      key,
		Value:    value,
		Type:     typ,
		IsSecret: isSecret,
	}

	data, err := json.Marshal(setting)
	if err != nil {
		return err
	}

	return s.db.Set([]byte("setting:"+key), data, nil)
}

// GetAllSettings returns every row under the "setting:" prefix.
//
// It fails rather than returning a partial list, because its caller acts on
// what is ABSENT from the result: books' guardAgainstKeyRegeneration uses the
// list to decide whether any encrypted secret exists before generating a new
// key, so a dropped secret row there means a new key and the loss of every
// stored secret.
//
// Every writer under the prefix (SetSetting, EmbeddingStore's index flag)
// stores the JSON Setting envelope, so a row that does
// not unmarshal is corruption, not another format. All such keys are reported
// together as an *UnreadableSettingsError; the error names keys only, never
// stored values (a value may be a secret). An iterator or close error is
// returned wrapped, not as that type.
func (s *PebbleStore) GetAllSettings() ([]Setting, error) {
	iter, err := s.db.NewIter(&pebble.IterOptions{
		LowerBound: []byte(settingKeyPrefix),
		UpperBound: []byte(settingKeyPrefix + "\xff"),
	})
	if err != nil {
		return nil, err
	}
	return collectSettings(iter)
}

// settingKeyPrefix is the Pebble key prefix of every settings row.
const settingKeyPrefix = "setting:"

// settingsIter is the subset of *GatedIter collectSettings uses; it is
// an interface so a test can inject an iterator error, which a real Pebble
// store does not produce on demand.
type settingsIter interface {
	First() bool
	Valid() bool
	Next() bool
	Key() []byte
	Value() []byte
	Error() error
	Close() error
}

// collectSettings drains iter and closes it. It returns an error if any row
// fails to unmarshal (naming every such key), if the iterator reports an
// error, or if Close does.
func collectSettings(iter settingsIter) (settings []Setting, err error) {
	defer func() {
		if cerr := iter.Close(); cerr != nil && err == nil {
			settings, err = nil, fmt.Errorf("close settings iterator: %w", cerr)
		}
	}()

	var unreadable UnreadableSettingsError
	for iter.First(); iter.Valid(); iter.Next() {
		var setting Setting
		if uerr := json.Unmarshal(iter.Value(), &setting); uerr != nil {
			unreadable.Keys = append(unreadable.Keys, strings.TrimPrefix(string(iter.Key()), settingKeyPrefix))
			// %T, not uerr: a json.SyntaxError's text can quote the stored
			// bytes, and the stored bytes may be an encrypted secret.
			unreadable.causes = append(unreadable.causes, fmt.Sprintf("%T", uerr))
			continue
		}
		settings = append(settings, setting)
	}
	// Checked before the unreadable rows: an iterator error means the list of
	// unreadable keys may itself be incomplete, so it is not reported as one.
	if ierr := iter.Error(); ierr != nil {
		return nil, fmt.Errorf("iterate settings: %w", ierr)
	}
	if len(unreadable.Keys) > 0 {
		return nil, &unreadable
	}
	return settings, nil
}

// UnreadableSettingsError is GetAllSettings' error when one or more rows under
// the settings prefix hold bytes that are not a Setting record. It is distinct
// from an iterator or close error (which wraps the Pebble error instead)
// because the remedy is different: the store itself is readable, and the named
// rows have to be repaired or removed. No startup override helps, because every
// startup path that reads settings (books' key-regeneration guard) fails on
// the same rows. Use errors.As.
//
// Keys are the setting names without the "setting:" prefix, in key order. The
// error never carries stored bytes; a value may be an encrypted secret.
type UnreadableSettingsError struct {
	Keys   []string
	causes []string // per-key decode error type (%T), parallel to Keys
}

func (e *UnreadableSettingsError) Error() string {
	parts := make([]string, len(e.Keys))
	for i, k := range e.Keys {
		cause := "unknown"
		if i < len(e.causes) {
			cause = e.causes[i]
		}
		parts[i] = fmt.Sprintf("setting %q: stored row is not a valid setting record (%s)", k, cause)
	}
	return fmt.Sprintf("%d unreadable settings row(s): %s", len(e.Keys), strings.Join(parts, "; "))
}

// QuotedKeys renders Keys for an operator message: each name quoted, comma
// separated.
func (e *UnreadableSettingsError) QuotedKeys() string {
	quoted := make([]string, len(e.Keys))
	for i, k := range e.Keys {
		quoted[i] = strconv.Quote(k)
	}
	return strings.Join(quoted, ", ")
}

// Remedy is the operator instruction shared by every startup path that
// surfaces this error, so the key-regeneration guard and the config loader
// cannot drift into giving different advice for the same rows.
func (e *UnreadableSettingsError) Remedy() string {
	return "startup stops until each named row (Pebble key \"" + settingKeyPrefix +
		"<name>\") is repaired or removed"
}

func (s *PebbleStore) DeleteSetting(key string) error {
	return s.db.Delete([]byte("setting:"+key), nil)
}
